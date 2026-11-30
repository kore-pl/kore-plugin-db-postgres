package boundary

// 异常输入边界（invalid input / malformed params / 非法参数）——本文件覆盖 db-postgres 的
// 「畸形方法名、非对象 params、只读/写入 SQL 白名单、标识符白名单、行数上限、确认短语」。
//
// 判据要求：每条都给精确错误码，并用 fakeExecutor 计数证明
// 「拒绝发生在触达数据库之前」（拒绝不是靠执行面返回错误实现的）。

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestInvalidInputMethodAndParams 覆盖方法名域前缀与 params 形状的畸形输入。
func TestInvalidInputMethodAndParams(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	badMethods := []struct {
		name   string
		method string
	}{
		{"缺少域前缀", "query"},
		{"别的插件域", "db-mysql.query"},
		{"域前缀大小写不符", "DB-Postgres.query"},
		{"未知动词", "db-postgres.query2"},
		{"空方法名", ""},
	}
	for _, tc := range badMethods {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, tc.method, `{"sql":"SELECT 1","instance":"main"}`, pluginapi.E_NOTFOUND)
		})
	}

	// params 不是 JSON 对象：数组 / 字符串 / 数字 / 布尔 / 截断对象 / 空 / null 都必须拒绝。
	for _, params := range []string{`[]`, `"text"`, `42`, `true`, `{"sql":`, ``, `null`} {
		params := params
		t.Run("params="+params, func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, "db-postgres.query", params, pluginapi.E_INVALID)
		})
	}

	if q, e := exec.snapshot(); q != 0 || e != 0 {
		t.Fatalf("畸形输入不应触达执行面：query=%d exec=%d", q, e)
	}
}

// TestInvalidInputReadOnlySQL 覆盖 db-postgres.query 的只读白名单拒绝面。
func TestInvalidInputReadOnlySQL(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	rejected := []struct{ name, sql string }{
		{"空语句", "   "},
		{"超长语句", "SELECT 1" + strings.Repeat(" ", 64*1024)},
		{"含 NUL", "SELECT 1\x00"},
		{"多语句", "SELECT 1; SELECT 2"},
		{"非白名单首关键字", "DELETE FROM t"},
		{"WITH 里藏数据修改", "WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x"},
		{"SELECT INTO 建表", "SELECT * INTO newtable FROM t"},
		{"加锁读 FOR UPDATE", "SELECT * FROM t FOR UPDATE"},
		{"加锁读 FOR SHARE", "SELECT * FROM t FOR SHARE"},
		{"阻塞函数 pg_sleep", "SELECT pg_sleep(1)"},
		{"文件读写函数 pg_read_file", "SELECT pg_read_file('/etc/passwd')"},
		{"序列副作用 nextval", "SELECT nextval('s')"},
		{"EXPLAIN ANALYZE 写语句", "EXPLAIN ANALYZE DELETE FROM t"},
		{"psql 反斜杠元命令", `\d`},
		{"COPY PROGRAM", "COPY t TO PROGRAM 'id'"},
	}
	for _, tc := range rejected {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, "db-postgres.query",
				`{"instance":"main","sql":`+mustJSON(t, tc.sql)+`}`, pluginapi.E_INVALID)
		})
	}

	// 结尾单个分号是允许的（只是语句分隔符）。
	callOK(t, cfg, exec, "db-postgres.query", `{"instance":"main","sql":"SELECT 1;"}`)
	// 字符串字面量里的关键字不算写语句。
	callOK(t, cfg, exec, "db-postgres.query", `{"instance":"main","sql":"SELECT 'DELETE FROM t'"}`)

	if q, _ := exec.snapshot(); q != 2 {
		t.Fatalf("期望 2 条合法只读语句触达执行面，实际 %d 条", q)
	}
}

// TestInvalidInputQueryLimits 覆盖 query 的 limit 0..1000 边界与 database 白名单。
func TestInvalidInputQueryLimits(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	for _, limit := range []int{-1, 1001} {
		limit := limit
		t.Run("limit="+mustJSON(t, limit), func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, "db-postgres.query",
				`{"instance":"main","sql":"SELECT 1","limit":`+mustJSON(t, limit)+`}`, pluginapi.E_INVALID)
		})
	}
	if exec.lastQueryLimit() != -999 {
		t.Fatalf("limit 越界不应触达执行面")
	}

	// 0 表示缺省 100；1 与 1000 原样下传。
	callOK(t, cfg, exec, "db-postgres.query", `{"instance":"main","sql":"SELECT 1"}`)
	if got := exec.lastQueryLimit(); got != 100 {
		t.Fatalf("缺省 limit 应为 100，实际 %d", got)
	}
	callOK(t, cfg, exec, "db-postgres.query", `{"instance":"main","sql":"SELECT 1","limit":1000}`)
	if got := exec.lastQueryLimit(); got != 1000 {
		t.Fatalf("limit=1000 应原样下传，实际 %d", got)
	}

	// database 参数：空回落维护库；非法字符/长度拒绝。
	callOK(t, cfg, exec, "db-postgres.query", `{"instance":"main","sql":"SELECT 1","database":""}`)
	for _, db := range []string{"a;b", "-x", "db name", strings.Repeat("a", 64)} {
		db := db
		t.Run("database="+db, func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, "db-postgres.query",
				`{"instance":"main","sql":"SELECT 1","database":`+mustJSON(t, db)+`}`, pluginapi.E_INVALID)
		})
	}
}

// TestInvalidInputInstance 覆盖 instance 必填、形状与未知实例。
func TestInvalidInputInstance(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	callErr(t, cfg, exec, "db-postgres.query", `{"sql":"SELECT 1"}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.query", `{"instance":"bad/name","sql":"SELECT 1"}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.query", `{"instance":"UPPER","sql":"SELECT 1"}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.query", `{"instance":"nope","sql":"SELECT 1"}`, pluginapi.E_NOTFOUND)
}

// TestInvalidInputWriteGuard 覆盖 exec 的两级确认与写入白名单。
func TestInvalidInputWriteGuard(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	// 只读语句不得从 exec 走（否则绕过 query 的只读面）。
	callErr(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"SELECT 1","confirm":true}`, pluginapi.E_INVALID)

	// 数据修改：缺 confirm 拒绝；给 confirm 后放行且分级 data。
	callErr(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"UPDATE t SET x=1"}`, pluginapi.E_INVALID)
	data := callOK(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"UPDATE t SET x=1","confirm":true}`)
	var dataRes struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(data, &dataRes); err != nil {
		t.Fatalf("解析 exec 结果失败: %v", err)
	}
	if dataRes.Kind != "data" {
		t.Fatalf("UPDATE 应分级 data，实际 %q", dataRes.Kind)
	}

	// DDL：缺 confirm / 缺 confirm_text / confirm_text 不匹配都被拒绝。
	callErr(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"DROP TABLE t"}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"DROP TABLE t","confirm":true}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"DROP TABLE t","confirm":true,"confirm_text":"DROP"}`, pluginapi.E_INVALID)
	ddl := callOK(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"DROP TABLE t","confirm":true,"confirm_text":"DROP TABLE"}`)
	var ddlRes struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(ddl, &ddlRes); err != nil {
		t.Fatalf("解析 exec 结果失败: %v", err)
	}
	if ddlRes.Kind != "ddl" {
		t.Fatalf("DROP TABLE 应分级 ddl，实际 %q", ddlRes.Kind)
	}

	// 白名单外首关键字 / COPY PROGRAM / 副作用函数：写入路径同样拒绝。
	for _, sql := range []string{
		"COPY t TO PROGRAM 'id'",
		"INSERT INTO t SELECT pg_read_file('/etc/passwd')",
		"REPLACE INTO t VALUES (1)",
	} {
		sql := sql
		t.Run(sql, func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, "db-postgres.exec",
				`{"instance":"main","sql":`+mustJSON(t, sql)+`,"confirm":true,"confirm_text":"INSERT"}`, pluginapi.E_INVALID)
		})
	}
	// 双关键字 DDL：确认短语必须完整（VACUUM 不足以确认 VACUUM FULL）。
	callErr(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"VACUUM FULL t","confirm":true,"confirm_text":"VACUUM"}`, pluginapi.E_INVALID)
}

// TestInvalidInputIdentifiers 覆盖数据库名/用户名/权限白名单的边界（1..63、字母数字下划线）。
func TestInvalidInputIdentifiers(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	// 建库：63 字节放行，64 字节与非法字符拒绝。
	callOK(t, cfg, exec, "db-postgres.createDatabase",
		`{"instance":"main","name":`+mustJSON(t, strings.Repeat("a", 63))+`}`)
	for _, name := range []string{strings.Repeat("a", 64), "a-b", "a;b", "", "db name"} {
		name := name
		t.Run("name="+name, func(t *testing.T) {
			t.Parallel()
			callErr(t, cfg, exec, "db-postgres.createDatabase",
				`{"instance":"main","name":`+mustJSON(t, name)+`}`, pluginapi.E_INVALID)
		})
	}

	// 建用户：保留前缀与默认管理账号是权限拒绝（不是参数错误）。
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"pg_reader"}`, pluginapi.E_UNAUTHORIZED)
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"postgres"}`, pluginapi.E_UNAUTHORIZED)
	// 用户名 64 字节 / 非法字符是参数错误。
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":`+mustJSON(t, strings.Repeat("u", 64))+`}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"u;drop"}`, pluginapi.E_INVALID)

	// 授权：权限白名单外 / 超过 8 项都拒绝。
	callErr(t, cfg, exec, "db-postgres.grant",
		`{"instance":"main","user":"appuser","database":"app","privileges":["SUPERUSER"]}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.grant",
		`{"instance":"main","user":"appuser","database":"app","privileges":[]}`, pluginapi.E_INVALID)
	nine := `["CONNECT","CREATE","TEMP","TEMPORARY","ALL","CONNECT","CREATE","TEMP","TEMPORARY"]`
	callErr(t, cfg, exec, "db-postgres.grant",
		`{"instance":"main","user":"appuser","database":"app","privileges":`+nine+`}`, pluginapi.E_INVALID)
	if exec.grantCount() != 0 {
		t.Fatalf("非法授权不应触达执行面，实际 %d 次", exec.grantCount())
	}

	// 合法授权：白名单归一化（TEMP → TEMPORARY）后下传。
	callOK(t, cfg, exec, "db-postgres.grant",
		`{"instance":"main","user":"appuser","database":"app","privileges":["connect","TEMP","temp"]}`)
	if got := exec.privilegesList()[0]; len(got) != 2 || got[0] != "CONNECT" || got[1] != "TEMPORARY" {
		t.Fatalf("权限归一化结果不符：%v", got)
	}
}
