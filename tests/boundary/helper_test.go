package boundary

// 本包是 kore-plugin-db-postgres 的边界用例集：只经由 pgop 的导出面
// （Call / ValidateReadOnlySQL / ValidateWriteSQL / ValidateDatabaseName / ValidateRoleName …）
// 断言输入边界处的**精确**行为：错误码、副作用是否触达执行面、上限的「刚好放行 / 刚好拒绝」。
//
// 三条硬约束（与 kore G-20 判据①同口径）：
//  1. 不触达真实 PostgreSQL：执行面全部用 fakeExecutor 替身，不联网、不读写宿主；
//  2. 真断言：每个用例都给精确的通过 / 拒绝期望，不用「不崩」当结论；
//  3. 不依赖 root、宿主路径或运行中的数据库，可在任意干净容器里直接跑。

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/pengtang1024/kore-plugin-db-postgres/internal/pgop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	fakeInstance = "main"
	fakeDB       = "app"
	fakeUser     = "appuser"
)

// fakeExecutor 是替身执行面：只记录调用计数与关键入参，返回固定数据。
// 全部方法共用一把锁：并发用例会用多个 goroutine 同时打同一个 Call。
type fakeExecutor struct {
	mu sync.Mutex

	queryCalls  int
	queryLimits []int
	execCalls   int
	execLimits  []int

	createDBCalls  int
	dropDBCalls    int
	createUserCall int
	dropUserCalls  int
	grantCalls     int
	passwordCalls  int
	privileges     [][]string
}

func (f *fakeExecutor) Instances(instances []pgop.InstanceConfig) ([]pgop.InstanceStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, nil
}

func (f *fakeExecutor) Databases(instance pgop.InstanceConfig, includeSystem bool) ([]pgop.Database, error) {
	return nil, nil
}

func (f *fakeExecutor) Query(instance pgop.InstanceConfig, sql, database string, limit int) (pgop.QueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls++
	f.queryLimits = append(f.queryLimits, limit)
	return pgop.QueryResult{
		Columns: []string{"id"},
		Rows:    []json.RawMessage{json.RawMessage(`{"id":1}`)},
	}, nil
}

func (f *fakeExecutor) Exec(instance pgop.InstanceConfig, sql, database string, limit int) (pgop.QueryResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execCalls++
	f.execLimits = append(f.execLimits, limit)
	return pgop.QueryResult{
		Columns: []string{"id"},
		Rows:    []json.RawMessage{json.RawMessage(`{"id":1}`)},
	}, nil
}

func (f *fakeExecutor) Status(instance pgop.InstanceConfig) (pgop.StatusResult, error) {
	return pgop.StatusResult{}, nil
}

func (f *fakeExecutor) CreateDatabase(instance pgop.InstanceConfig, name, owner string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createDBCalls++
	return true, nil
}

func (f *fakeExecutor) DropDatabase(instance pgop.InstanceConfig, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropDBCalls++
	return true, nil
}

func (f *fakeExecutor) CreateRole(instance pgop.InstanceConfig, user, password string, canCreateDB, canCreateRole bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createUserCall++
	return true, nil
}

func (f *fakeExecutor) DropRole(instance pgop.InstanceConfig, user string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropUserCalls++
	return true, nil
}

func (f *fakeExecutor) Grant(instance pgop.InstanceConfig, user, database string, privileges []string, withGrantOption bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grantCalls++
	f.privileges = append(f.privileges, append([]string(nil), privileges...))
	return nil
}

func (f *fakeExecutor) ChangePassword(instance pgop.InstanceConfig, user, password string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.passwordCalls++
	return nil
}

func (f *fakeExecutor) Backup(instance pgop.InstanceConfig, spec pgop.BackupSpec) (pgop.BackupData, error) {
	return pgop.BackupData{}, nil
}

func (f *fakeExecutor) Restore(instance pgop.InstanceConfig, spec pgop.RestoreSpec) error {
	return nil
}

func (f *fakeExecutor) Explain(instance pgop.InstanceConfig, sql, database string, analyze bool, limit int) (pgop.ExplainResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queryCalls++
	f.queryLimits = append(f.queryLimits, limit)
	return pgop.ExplainResult{Plan: []string{"QUERY PLAN"}, Analyze: analyze, Count: 1}, nil
}

func (f *fakeExecutor) CreateIndex(instance pgop.InstanceConfig, database, schema, table, name string, columns []string, unique bool, method string) error {
	return nil
}

func (f *fakeExecutor) DropIndex(instance pgop.InstanceConfig, database, schema, name string) error {
	return nil
}

func (f *fakeExecutor) SetSlowlogConfig(instance pgop.InstanceConfig, database string, minDurationMS int64) error {
	return nil
}

// snapshot 是加锁读取的计数快照，避免用例里分散加锁。
func (f *fakeExecutor) snapshot() (query, exec int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queryCalls, f.execCalls
}

func (f *fakeExecutor) grantCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.grantCalls
}

// lastLimit 是加锁读取的最后一次 limit；没有记录时返回 -999（哨兵值，便于断言「未触达」）。
func (f *fakeExecutor) lastLimit(list []int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(list) == 0 {
		return -999
	}
	return list[len(list)-1]
}

func (f *fakeExecutor) lastQueryLimit() int { return f.lastLimit(f.queryLimits) }

func (f *fakeExecutor) lastExecLimit() int { return f.lastLimit(f.execLimits) }

// privilegesList 是加锁读取的授权记录（资源/异常用例断言归一化结果）。
func (f *fakeExecutor) privilegesList() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, len(f.privileges))
	for i, p := range f.privileges {
		out[i] = append([]string(nil), p...)
	}
	return out
}

// newConfig 构造一个声明 system:admin 且带单个实例的配置。
func newConfig(admin bool) pgop.Config {
	return pgop.Config{
		Admin: admin,
		Instances: []pgop.InstanceConfig{{
			Name:        fakeInstance,
			Host:        "127.0.0.1",
			Port:        5432,
			User:        "postgres",
			PasswordEnv: "PGPASS",
		}},
		ExportDir: "/tmp/exports",
	}
}

// newRuntime 返回 (config, fakeExecutor)：绝大多数用例都要同时断言两边。
func newRuntime(admin bool) (pgop.Config, *fakeExecutor) {
	return newConfig(admin), &fakeExecutor{}
}

// call 直接以字符串参数调用 pgop.Call（手写 JSON 才能覆盖「不是对象」的畸形输入）。
func call(cfg pgop.Config, exec *fakeExecutor, method, params string) (json.RawMessage, *pluginapi.Error) {
	return pgop.Call(method, json.RawMessage(params), cfg, exec)
}

// callErr 断言调用失败且错误码精确等于 wantCode。
func callErr(t *testing.T, cfg pgop.Config, exec *fakeExecutor, method, params, wantCode string) *pluginapi.Error {
	t.Helper()
	_, perr := call(cfg, exec, method, params)
	if perr == nil {
		t.Fatalf("%s(%s) 期望失败并返回 %s，实际成功", method, params, wantCode)
	}
	if perr.Code != wantCode {
		t.Fatalf("%s(%s) 期望错误码 %s，实际 %s（%s）", method, params, wantCode, perr.Code, perr.Message)
	}
	return perr
}

// callOK 断言调用成功并返回原始 JSON。
func callOK(t *testing.T, cfg pgop.Config, exec *fakeExecutor, method, params string) json.RawMessage {
	t.Helper()
	data, perr := call(cfg, exec, method, params)
	if perr != nil {
		t.Fatalf("%s(%s) 期望成功，实际失败 %s（%s）", method, params, perr.Code, perr.Message)
	}
	return data
}

// mustJSON 让用例里拼参数更短；失败直接终止用例（参数是常量，不该失败）。
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("构造参数失败: %v", err)
	}
	return string(data)
}
