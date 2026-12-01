package pgop

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 0.7.1 回归：三处缺陷的**反向断言**。回退修复后本文件必须变红，否则断言就是空转。
//
//  1. createIndex/dropIndex 返回 `(*OpError)(nil)` 装进 error 接口（类型化 nil）时，
//     旧实现用 `err != nil` 判失败 → classify 判 nil → 返回 (nil, nil) → 空帧。
//  2. indexes 的 primary 必须取 pg_index.indisprimary，不能从 indexdef 文本猜。
//  3. 表操作面的 instance 缺省必须回落 default（与 backup/restore 同口径）。

// typedNilIndexExec 让 CreateIndex/DropIndex 返回真实的类型化 nil 形态：
// 接口值非 nil、底层 *OpError 为 nil。这正是 Client 成功时的返回值。
type typedNilIndexExec struct {
	*fakeExec
	createIndexErr error
	dropIndexErr   error
}

func (e *typedNilIndexExec) CreateIndex(instance InstanceConfig, database, schema, table, name string, columns []string, unique bool, method string) error {
	e.createIndexCalls++
	e.createIndexDB = database
	return e.createIndexErr
}

func (e *typedNilIndexExec) DropIndex(instance InstanceConfig, database, schema, name string) error {
	e.dropIndexCalls++
	e.dropIndexDB = database
	return e.dropIndexErr
}

// TestIndexDDLTypedNilReturnsResult 类型化 nil（成功）必须返回 {operation, executed}，不能是空帧。
//
// 真机证据（r195）：修前原始响应 {"type":"response","id":"i2","req_id":"r2"} ——无 result 无 error。
// 回退 indexddl.go 的 !isNilError 为 err != nil，本用例立即失败。
func TestIndexDDLTypedNilReturnsResult(t *testing.T) {
	var nilOp *OpError // 类型化 nil：装进 error 接口后 != nil
	exec := &typedNilIndexExec{fakeExec: &fakeExec{}, createIndexErr: nilOp, dropIndexErr: nilOp}

	create := `{"instance":"default","database":"myapp","schema":"public","table":"t","name":"idx_t_id",` +
		`"columns":["id"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"typed nil"}`
	raw, perr := Call("db-postgres.createIndex", json.RawMessage(create), testConfig(), exec)
	if perr != nil {
		t.Fatalf("createIndex 把类型化 nil 当失败: %s: %s", perr.Code, perr.Message)
	}
	if len(raw) == 0 {
		t.Fatalf("createIndex 返回空帧（无 result）：这正是 r195 的缺陷")
	}
	var created IndexChangeResult
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析 createIndex 结果: %v（%s）", err, raw)
	}
	if created.Operation != "create_index" || !created.Executed {
		t.Fatalf("createIndex 结果 operation=%q executed=%v，期望 create_index/true（%s）",
			created.Operation, created.Executed, raw)
	}

	drop := `{"instance":"default","database":"myapp","schema":"public","name":"idx_t_id",` +
		`"confirm":true,"confirm_text":"DROP INDEX","audit_note":"typed nil"}`
	raw, perr = Call("db-postgres.dropIndex", json.RawMessage(drop), testConfig(), exec)
	if perr != nil {
		t.Fatalf("dropIndex 把类型化 nil 当失败: %s: %s", perr.Code, perr.Message)
	}
	if len(raw) == 0 {
		t.Fatalf("dropIndex 返回空帧（无 result）：这正是 r195 的缺陷")
	}
	var dropped IndexChangeResult
	if err := json.Unmarshal(raw, &dropped); err != nil {
		t.Fatalf("解析 dropIndex 结果: %v（%s）", err, raw)
	}
	if dropped.Operation != "drop_index" || !dropped.Executed {
		t.Fatalf("dropIndex 结果 operation=%q executed=%v，期望 drop_index/true（%s）",
			dropped.Operation, dropped.Executed, raw)
	}
}

// TestIndexDDLRealErrorStillFails 真实非 nil *OpError 仍必须映射为协议错误（不能因修类型化 nil 被吞）。
func TestIndexDDLRealErrorStillFails(t *testing.T) {
	exec := &typedNilIndexExec{fakeExec: &fakeExec{},
		createIndexErr: opErrorf(pluginapi.E_UPSTREAM, "建索引失败: 权限不足"),
		dropIndexErr:   opErrorf(pluginapi.E_UPSTREAM, "删索引失败: 权限不足")}
	create := `{"instance":"default","database":"myapp","schema":"public","table":"t","name":"idx",` +
		`"columns":["id"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"x"}`
	if _, perr := Call("db-postgres.createIndex", json.RawMessage(create), testConfig(), exec); perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("createIndex 真实错误=%v，期望 E_UPSTREAM", perr)
	}
	drop := `{"instance":"default","database":"myapp","schema":"public","name":"idx",` +
		`"confirm":true,"confirm_text":"DROP INDEX","audit_note":"x"}`
	if _, perr := Call("db-postgres.dropIndex", json.RawMessage(drop), testConfig(), exec); perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("dropIndex 真实错误=%v，期望 E_UPSTREAM", perr)
	}
}

// TestIndexesPrimaryFromCatalog indexes 的 unique/primary 必须来自 pg_index 目录列，
// 且 t/f 两种真值都要能正确解析（主键索引 true、普通索引 false）。
//
// 真机证据（r195）：`SELECT indisprimary FROM pg_index ... orders_pkey` → t，插件却返回 false。
// 回退 tables.go 到 strings.Contains(indexdef, "PRIMARY KEY")，本用例立即失败。
func TestIndexesPrimaryFromCatalog(t *testing.T) {
	exec := &fakeExec{query: QueryResult{Rows: []json.RawMessage{
		json.RawMessage(`{"schema":"public","table":"orders","name":"orders_pkey","is_unique":"t","is_primary":"t","definition":"CREATE UNIQUE INDEX orders_pkey ON public.orders USING btree (id)"}`),
		json.RawMessage(`{"schema":"public","table":"orders","name":"idx_orders_name","is_unique":"f","is_primary":"f","definition":"CREATE INDEX idx_orders_name ON public.orders USING btree (name)"}`),
	}}}
	raw, perr := Call("db-postgres.indexes",
		json.RawMessage(`{"instance":"default","database":"myapp","schema":"public","table":"orders"}`),
		testConfig(), exec)
	if perr != nil {
		t.Fatalf("indexes 失败: %v", perr)
	}
	var parsed IndexesResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("解析 indexes: %v（%s）", err, raw)
	}
	if len(parsed.Indexes) != 2 {
		t.Fatalf("索引数=%d，期望 2: %s", len(parsed.Indexes), raw)
	}
	byName := map[string]IndexInfo{}
	for _, item := range parsed.Indexes {
		byName[item.Name] = item
	}
	if pkey, ok := byName["orders_pkey"]; !ok || !pkey.Primary || !pkey.Unique {
		t.Fatalf("orders_pkey primary/unique=%v/%v，期望 true/true（主键索引）: %s",
			pkey.Primary, pkey.Unique, raw)
	}
	if plain, ok := byName["idx_orders_name"]; !ok || plain.Primary || plain.Unique {
		t.Fatalf("idx_orders_name primary/unique=%v/%v，期望 false/false（普通索引）: %s",
			plain.Primary, plain.Unique, raw)
	}

	// SQL 必须以目录列为准；不得再出现从文本推断主键的写法。
	sql := exec.gotSQL
	if !strings.Contains(sql, "i.indisprimary") || !strings.Contains(sql, "i.indisunique") {
		t.Fatalf("indexes SQL 未取 pg_index 目录真值: %s", sql)
	}
	if strings.Contains(strings.ToUpper(sql), "PRIMARY KEY") {
		t.Fatalf("indexes SQL 仍在用 PRIMARY KEY 文本推断: %s", sql)
	}
}

// TestIndexesBadBoolSurfacesError 目录列出现无法解析的布尔值时必须报错，不得静默当 false。
func TestIndexesBadBoolSurfacesError(t *testing.T) {
	exec := &fakeExec{query: QueryResult{Rows: []json.RawMessage{
		json.RawMessage(`{"schema":"public","table":"orders","name":"orders_pkey","is_unique":"t","is_primary":"maybe","definition":"CREATE UNIQUE INDEX orders_pkey ON public.orders USING btree (id)"}`),
	}}}
	_, perr := Call("db-postgres.indexes", json.RawMessage(`{"instance":"default","table":"orders"}`), testConfig(), exec)
	if perr == nil || perr.Code != pluginapi.E_INTERNAL {
		t.Fatalf("非法布尔值错误=%v，期望 E_INTERNAL", perr)
	}
}

// TestTableOpsInstanceDefaultsToDefault 表操作面 instance 缺省必须回落 default，
// 与 backup/restore 的 resolveInstance 同口径（r195：同插件两套语义）。
func TestTableOpsInstanceDefaultsToDefault(t *testing.T) {
	// 只配 default：省略 instance 应成功，且执行面收到的是 default。
	single := Config{Admin: true, Instances: []InstanceConfig{
		{Name: DefaultInstanceName, Host: "127.0.0.1", Port: 5432, User: "postgres"},
	}}
	for _, method := range []string{
		"db-postgres.tables", "db-postgres.tableRows", "db-postgres.describeTable",
		"db-postgres.indexes", "db-postgres.explain", "db-postgres.slowlogEntries",
	} {
		params := `{"database":"myapp","table":"orders","sql":"SELECT 1"}`
		exec := &fakeExec{}
		_, perr := Call(method, json.RawMessage(params), single, exec)
		if perr != nil {
			t.Fatalf("%s 省略 instance 应回落 default，实际错误: %s: %s", method, perr.Code, perr.Message)
		}
	}

	// 写方法同样回落 default。
	for method, params := range map[string]string{
		"db-postgres.insertRow":   `{"database":"myapp","schema":"public","table":"t","values":[{"column":"id","value":"1"}],"confirm":true,"audit_note":"x"}`,
		"db-postgres.createIndex": `{"database":"myapp","schema":"public","table":"t","name":"idx","columns":["id"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"x"}`,
		"db-postgres.dropIndex":   `{"database":"myapp","schema":"public","name":"idx","confirm":true,"confirm_text":"DROP INDEX","audit_note":"x"}`,
		"db-postgres.exec":        `{"database":"myapp","sql":"UPDATE t SET x=1","confirm":true}`,
	} {
		exec := &fakeExec{}
		if _, perr := Call(method, json.RawMessage(params), single, exec); perr != nil {
			t.Fatalf("%s 省略 instance 应回落 default，实际错误: %s: %s", method, perr.Code, perr.Message)
		}
	}

	// 多实例且无 default：仍必须要求显式指定（语义不放松）。
	multi := Config{Admin: true, Instances: []InstanceConfig{
		{Name: "a", Host: "127.0.0.1", Port: 5432, User: "postgres"},
		{Name: "b", Host: "127.0.0.1", Port: 5433, User: "postgres"},
	}}
	if _, perr := Call("db-postgres.tables", json.RawMessage(`{}`), multi, &fakeExec{}); perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("多实例省略 instance 错误=%v，期望 E_INVALID", perr)
	}
	// 未知实例名仍是 E_NOTFOUND，不会因为「可缺省」而变成放行。
	if _, perr := Call("db-postgres.tables", json.RawMessage(`{"instance":"ghost"}`), single, &fakeExec{}); perr == nil || perr.Code != pluginapi.E_NOTFOUND {
		t.Fatalf("未知实例错误=%v，期望 E_NOTFOUND", perr)
	}
}
