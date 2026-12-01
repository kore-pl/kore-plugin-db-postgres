package pgop

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 0.7.0 表操作的「方法层防线 + SQL 构造」单测：不连数据库，用 fakeExec 记录 SQL 与调用。

var tableWriteMethods = map[string]string{
	"db-postgres.insertRow":     `{"instance":"default","schema":"public","table":"t","values":[{"column":"id","value":"1"}],"confirm":true,"audit_note":"test"}`,
	"db-postgres.updateRow":     `{"instance":"default","schema":"public","table":"t","values":[{"column":"name","value":"x"}],"primary_key":"id","key_value":"1","confirm":true,"audit_note":"test"}`,
	"db-postgres.deleteRow":     `{"instance":"default","schema":"public","table":"t","primary_key":"id","key_value":"1","confirm":true,"audit_note":"test"}`,
	"db-postgres.createIndex":   `{"instance":"default","schema":"public","table":"t","name":"idx_t_id","columns":["id"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"test"}`,
	"db-postgres.dropIndex":     `{"instance":"default","schema":"public","name":"idx_t_id","confirm":true,"confirm_text":"DROP INDEX","audit_note":"test"}`,
	"db-postgres.slowlogConfig": `{"instance":"default","min_duration_ms":100,"confirm":true,"confirm_text":"ALTER DATABASE","audit_note":"test"}`,
}

// TestTableOpsRegistered 12 个新方法都已注册：业务动词可解析，且调用不会落到 E_NOTFOUND。
//
// 断言方式在 0.7.1 调整：instance 统一为「缺省回落 default」后，`{}` 对 tables/indexes 这类
// 只带可选参数的方法已是**合法调用**，不能再用「空参数必报错」当注册判据（既有 e2e 对新断言
// 的要求也在于此）。改为直接校验注册表 businessVerb，并在允许成功时不把成功当失败——
// 判据不放松：未注册必须是 E_NOTFOUND，这里对每条都要求**非 E_NOTFOUND**且动词解析成功。
func TestTableOpsRegistered(t *testing.T) {
	for _, method := range []string{
		"db-postgres.tables", "db-postgres.tableRows", "db-postgres.insertRow",
		"db-postgres.updateRow", "db-postgres.deleteRow", "db-postgres.describeTable",
		"db-postgres.indexes", "db-postgres.createIndex", "db-postgres.dropIndex",
		"db-postgres.explain", "db-postgres.slowlogConfig", "db-postgres.slowlogEntries",
	} {
		if _, ok := businessVerb(method); !ok {
			t.Fatalf("%s 未在 businessVerb 注册", method)
		}
		_, perr := Call(method, json.RawMessage(`{}`), testConfig(), &fakeExec{})
		if perr != nil && perr.Code == pluginapi.E_NOTFOUND {
			t.Fatalf("%s 未注册（E_NOTFOUND）", method)
		}
	}
}

// TestTableWritesRequireAdmin 写方法未声明 system:admin 时一律 E_UNAUTHORIZED 且不触达执行面。
func TestTableWritesRequireAdmin(t *testing.T) {
	cfg := testConfig()
	cfg.Admin = false
	for method, params := range tableWriteMethods {
		exec := &fakeExec{}
		_, perr := Call(method, json.RawMessage(params), cfg, exec)
		if perr == nil || perr.Code != pluginapi.E_UNAUTHORIZED {
			t.Fatalf("%s 无 system:admin 时错误=%v，期望 E_UNAUTHORIZED", method, perr)
		}
		if exec.gotSQL != "" || len(exec.gotAdmin) != 0 {
			t.Fatalf("%s 越权时仍触达执行面: sql=%q admin=%v", method, exec.gotSQL, exec.gotAdmin)
		}
	}
}

// TestSystemSchemaWriteRejected pg_catalog / information_schema / pg_* 一律拒绝写，含 confirm 也不放行。
func TestSystemSchemaWriteRejected(t *testing.T) {
	for _, schema := range []string{"pg_catalog", "information_schema", "pg_toast", "PG_TEMP_1", "pg_custom"} {
		for method, params := range tableWriteMethods {
			if method == "db-postgres.slowlogConfig" {
				continue // 配置方法无 schema 参数
			}
			payload := strings.Replace(params, `"schema":"public"`, `"schema":"`+schema+`"`, 1)
			exec := &fakeExec{}
			_, perr := Call(method, json.RawMessage(payload), testConfig(), exec)
			if perr == nil || (perr.Code != pluginapi.E_INVALID && perr.Code != pluginapi.E_UNAUTHORIZED) {
				t.Fatalf("%s schema=%q 错误=%v，期望拒绝", method, schema, perr)
			}
			if exec.gotSQL != "" || len(exec.gotAdmin) != 0 {
				t.Fatalf("%s schema=%q 仍触达执行面", method, schema)
			}
		}
	}
}

// TestTableRowsParameterizedSQL where/order 走白名单 + $n 参数，带 count 窗口与分页。
func TestTableRowsParameterizedSQL(t *testing.T) {
	exec := &fakeExec{query: QueryResult{Columns: []string{"id", "name", "__kore_count"}}}
	params := `{"instance":"default","database":"myapp","schema":"shop","table":"orders",` +
		`"where":[{"column":"status","op":"=","value":"paid"},{"column":"amount","op":">=","value":"10"}],` +
		`"order":[{"column":"id","direction":"DESC"}],"page":2,"page_size":25}`
	if _, perr := Call("db-postgres.tableRows", json.RawMessage(params), testConfig(), exec); perr != nil {
		t.Fatalf("tableRows 失败: %v", perr)
	}
	sql := exec.gotSQL
	for _, want := range []string{
		"PREPARE kore_stmt AS SELECT * FROM (SELECT *, count(*) OVER() AS __kore_count FROM \"shop\".\"orders\"",
		`"status" = $1`, `"amount" >= $2`,
		`ORDER BY "id" DESC`,
		"EXECUTE kore_stmt('paid', '10', '25', '25')",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("参数化 SQL 缺 %q: %s", want, sql)
		}
	}
	if exec.gotDB != "myapp" {
		t.Fatalf("database=%q，期望 myapp", exec.gotDB)
	}
	if !strings.Contains(sql, "LIMIT $3") || !strings.Contains(sql, "OFFSET $4") {
		t.Fatalf("分页未参数化: %s", sql)
	}
}

// TestTableRowsInjectionRejected where/order 的注入载荷在触达执行面前被拒。
func TestTableRowsInjectionRejected(t *testing.T) {
	cases := []string{
		`{"instance":"default","schema":"public","table":"t","where":[{"column":"id; DROP TABLE t","op":"=","value":"1"}]}`,
		`{"instance":"default","schema":"public","table":"t","where":[{"column":"id","op":"= 1; DROP TABLE t","value":"1"}]}`,
		`{"instance":"default","schema":"public","table":"t","order":[{"column":"id ASC; DROP TABLE t","direction":"ASC"}]}`,
		`{"instance":"default","schema":"public","table":"t","order":[{"column":"id","direction":"ASC; DROP TABLE t"}]}`,
		`{"instance":"default","schema":"public","table":"t; DROP TABLE x"}`,
	}
	for _, params := range cases {
		exec := &fakeExec{}
		_, perr := Call("db-postgres.tableRows", json.RawMessage(params), testConfig(), exec)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("注入参数 %s 错误=%v，期望 E_INVALID", params, perr)
		}
		if exec.gotSQL != "" {
			t.Fatalf("注入参数仍触达执行面: %s", exec.gotSQL)
		}
	}
}

// TestTableRowsPagingLimit page=0 / page_size=0 表示省略（走默认值），真正越界才拒绝。
func TestTableRowsPagingLimit(t *testing.T) {
	// 缺省分页：page=0→1，page_size=0→20，且这些默认值必须真的进 SQL（不是空转）。
	exec := &fakeExec{query: QueryResult{Columns: []string{"id"}}}
	if _, perr := Call("db-postgres.tableRows",
		json.RawMessage(`{"instance":"default","schema":"public","table":"t"}`), testConfig(), exec); perr != nil {
		t.Fatalf("缺省分页失败: %v", perr)
	}
	for _, want := range []string{"LIMIT $1", "OFFSET $2", "EXECUTE kore_stmt('20', '0')"} {
		if !strings.Contains(exec.gotSQL, want) {
			t.Fatalf("缺省分页 SQL 缺 %q: %s", want, exec.gotSQL)
		}
	}
	// 越界拒绝且不触达执行面。
	for _, params := range []string{
		`{"instance":"default","schema":"public","table":"t","page":-1}`,
		`{"instance":"default","schema":"public","table":"t","page":100001}`,
		`{"instance":"default","schema":"public","table":"t","page_size":101}`,
		`{"instance":"default","schema":"public","table":"t","page_size":-5}`,
	} {
		exec := &fakeExec{}
		_, perr := Call("db-postgres.tableRows", json.RawMessage(params), testConfig(), exec)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("%s 错误=%v，期望 E_INVALID", params, perr)
		}
		if exec.gotSQL != "" {
			t.Fatalf("越界分页仍触达执行面: %s", exec.gotSQL)
		}
	}
}

// TestDMLParameterized DML 值全部走 $n；confirm/audit_note 缺失在触达执行面前拒绝。
func TestDMLParameterized(t *testing.T) {
	cases := []struct {
		method string
		params string
		want   []string
	}{
		{"db-postgres.insertRow",
			`{"instance":"default","schema":"public","table":"t","values":[{"column":"id","value":"1"},{"column":"name","value":"o'brien"},{"column":"note","is_null":true}],"confirm":true,"audit_note":"add"}`,
			[]string{`INSERT INTO "public"."t" ("id", "name", "note")`, "VALUES ($1, $2, NULL)", `EXECUTE kore_stmt('1', 'o''brien')`}},
		{"db-postgres.updateRow",
			`{"instance":"default","schema":"public","table":"t","values":[{"column":"name","value":"new"}],"primary_key":"id","key_value":"7","confirm":true,"audit_note":"edit"}`,
			[]string{`UPDATE "public"."t" SET "name" = $1 WHERE "id" = $2`, `EXECUTE kore_stmt('new', '7')`}},
		{"db-postgres.deleteRow",
			`{"instance":"default","schema":"public","table":"t","primary_key":"id","key_value":"7","confirm":true,"audit_note":"remove"}`,
			[]string{`DELETE FROM "public"."t" WHERE "id" = $1`, `EXECUTE kore_stmt('7')`}},
	}
	for _, c := range cases {
		exec := &fakeExec{query: QueryResult{Rows: []json.RawMessage{json.RawMessage(`{"affected":1}`)}}}
		result, perr := Call(c.method, json.RawMessage(c.params), testConfig(), exec)
		if perr != nil {
			t.Fatalf("%s 失败: %v", c.method, perr)
		}
		if !strings.Contains(string(result), `"committed":true`) {
			t.Fatalf("%s 结果异常: %s", c.method, result)
		}
		for _, want := range c.want {
			if !strings.Contains(exec.gotSQL, want) {
				t.Fatalf("%s SQL 缺 %q: %s", c.method, want, exec.gotSQL)
			}
		}
	}
}

// TestDMLRequiresConfirmAndAudit 缺 confirm / audit_note 一律 E_INVALID 且不触达执行面。
func TestDMLRequiresConfirmAndAudit(t *testing.T) {
	cases := []string{
		`{"instance":"default","schema":"public","table":"t","primary_key":"id","key_value":"1"}`,
		`{"instance":"default","schema":"public","table":"t","primary_key":"id","key_value":"1","confirm":true}`,
		`{"instance":"default","schema":"public","table":"t","primary_key":"id","key_value":"1","confirm":true,"audit_note":"   "}`,
	}
	for _, params := range cases {
		exec := &fakeExec{}
		_, perr := Call("db-postgres.deleteRow", json.RawMessage(params), testConfig(), exec)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("%s 错误=%v，期望 E_INVALID", params, perr)
		}
		if exec.gotSQL != "" {
			t.Fatalf("缺确认仍触达执行面: %s", exec.gotSQL)
		}
	}
}

// TestExplainPrefixGuard explain 只接受只读前缀，注入/写语句在触达执行面前被拒。
func TestExplainPrefixGuard(t *testing.T) {
	for _, sql := range []string{
		"DELETE FROM t", "UPDATE t SET a=1", "SELECT 1; DELETE FROM t",
		"WITH x AS (DELETE FROM t RETURNING *) SELECT * FROM x",
		"SELECT pg_sleep(10)", "SELECT * INTO newtab FROM t",
	} {
		exec := &fakeExec{}
		params, _ := json.Marshal(map[string]string{"instance": "default", "sql": sql})
		_, perr := Call("db-postgres.explain", json.RawMessage(params), testConfig(), exec)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("explain %q 错误=%v，期望 E_INVALID", sql, perr)
		}
		if exec.gotSQL != "" {
			t.Fatalf("explain %q 仍触达执行面: %s", sql, exec.gotSQL)
		}
	}
	// 合法只读 SELECT 放行，且 ANALYZE 开关透传（结果由 fakeExec 预设）。
	exec := &fakeExec{}
	raw, perr := Call("db-postgres.explain",
		json.RawMessage(`{"instance":"default","sql":"SELECT * FROM t","analyze":true}`), testConfig(), exec)
	if perr != nil {
		t.Fatalf("合法 explain 失败: %v", perr)
	}
	if !strings.Contains(string(raw), `"analyze":true`) || !strings.Contains(exec.gotSQL, "SELECT * FROM t") {
		t.Fatalf("explain 结果/SQL 异常: result=%s sql=%s", raw, exec.gotSQL)
	}
}

// TestIndexDDLConfirm createIndex/dropIndex DDL 需 confirm_text 短语。
func TestIndexDDLConfirm(t *testing.T) {
	cases := []struct {
		method string
		params string
	}{
		{"db-postgres.createIndex", `{"instance":"default","schema":"public","table":"t","name":"idx","columns":["id"],"confirm":true,"audit_note":"x"}`},
		{"db-postgres.createIndex", `{"instance":"default","schema":"public","table":"t","name":"idx","columns":["id"],"confirm":true,"confirm_text":"DROP INDEX","audit_note":"x"}`},
		{"db-postgres.dropIndex", `{"instance":"default","schema":"public","name":"idx","confirm":true,"audit_note":"x"}`},
	}
	for _, c := range cases {
		exec := &fakeExec{}
		_, perr := Call(c.method, json.RawMessage(c.params), testConfig(), exec)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("%s %s 错误=%v，期望 E_INVALID", c.method, c.params, perr)
		}
		if exec.dropIndexCalls != 0 || exec.createIndexCalls != 0 {
			t.Fatalf("%s 缺确认短语仍触达执行面", c.method)
		}
	}
}

// TestSlowlogResultContract slowlogConfig 给可用状态与 ms 单位；slowlogEntries 扩展不可用时返回空态。
func TestSlowlogResultContract(t *testing.T) {
	cfg := testConfig()
	configExec := &fakeExec{query: QueryResult{Rows: []json.RawMessage{json.RawMessage(`{"setting":"250ms"}`)}}}
	raw, perr := Call("db-postgres.slowlogConfig", json.RawMessage(`{"instance":"default"}`), cfg, configExec)
	if perr != nil {
		t.Fatalf("slowlogConfig 失败: %v", perr)
	}
	var config SlowLogConfigResult
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatalf("解析 config 结果: %v", err)
	}
	if !config.Available || config.Unit != "ms" || config.CurrentMS != 250 || config.Setting != "250ms" {
		t.Fatalf("config 结果异常: %+v", config)
	}

	unavailable := &fakeExec{err: opErrorf(pluginapi.E_INTERNAL, `relation "pg_stat_statements" does not exist`)}
	raw, perr = Call("db-postgres.slowlogEntries", json.RawMessage(`{"instance":"default"}`), cfg, unavailable)
	if perr != nil {
		t.Fatalf("slowlogEntries 空态不应报错: %v", perr)
	}
	var entries SlowLogEntriesResult
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("解析 entries 结果: %v", err)
	}
	if entries.Available || entries.Unit != "ms" || entries.Count != 0 || len(entries.Entries) != 0 || !strings.Contains(entries.Hint, "CREATE EXTENSION") {
		t.Fatalf("entries 空态异常: %+v", entries)
	}
}

// TestTablesMultiSchema tables 显式 schema 透传到 SQL，不带 schema 时不过滤（多 schema）。
func TestTablesMultiSchema(t *testing.T) {
	exec := &fakeExec{}
	if _, perr := Call("db-postgres.tables", json.RawMessage(`{"instance":"default","schema":"shop"}`), testConfig(), exec); perr != nil {
		t.Fatalf("tables 失败: %v", perr)
	}
	if !strings.Contains(exec.gotSQL, "n.nspname = 'shop'") {
		t.Fatalf("显式 schema 未透传: %s", exec.gotSQL)
	}
	exec = &fakeExec{}
	if _, perr := Call("db-postgres.tables", json.RawMessage(`{"instance":"default"}`), testConfig(), exec); perr != nil {
		t.Fatalf("tables 失败: %v", perr)
	}
	if strings.Contains(exec.gotSQL, "n.nspname =") {
		t.Fatalf("省略 schema 不应过滤: %s", exec.gotSQL)
	}
}

// ── r194 收口回归：以下用例逐条钉住真机抓到的缺陷，防止回退 ──

// TestDMLAffectedFromCTE affected 必须来自 CTE 精确计数，不能是恒 0 的 RowCount。
// 真机证据：psql --csv 对无 RETURNING 的 DML 不产生输出行，RowCount 恒为 0。
func TestDMLAffectedFromCTE(t *testing.T) {
	cases := []struct{ method, params string }{
		{"db-postgres.insertRow",
			`{"instance":"default","schema":"public","table":"t","values":[{"column":"id","value":"1"}],"confirm":true,"audit_note":"x"}`},
		{"db-postgres.updateRow",
			`{"instance":"default","schema":"public","table":"t","values":[{"column":"name","value":"n"}],"primary_key":"id","key_value":"1","confirm":true,"audit_note":"x"}`},
		{"db-postgres.deleteRow",
			`{"instance":"default","schema":"public","table":"t","primary_key":"id","key_value":"1","confirm":true,"audit_note":"x"}`},
	}
	for _, c := range cases {
		// 执行面回 CTE 计数行；RowCount 故意为 0，确保实现不是在读 RowCount。
		exec := &fakeExec{query: QueryResult{
			Columns: []string{"affected"},
			Rows:    []json.RawMessage{json.RawMessage(`{"affected":3}`)},
		}}
		raw, perr := Call(c.method, json.RawMessage(c.params), testConfig(), exec)
		if perr != nil {
			t.Fatalf("%s 失败: %v", c.method, perr)
		}
		var out RowChangeResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s 解析结果: %v", c.method, err)
		}
		if out.Affected != 3 {
			t.Fatalf("%s affected=%d，期望 3（必须取自 CTE count，不是 RowCount）", c.method, out.Affected)
		}
		if !strings.Contains(exec.gotSQL, "SELECT count(*)::bigint AS affected FROM __kore_dml") {
			t.Fatalf("%s 未走 CTE 计数: %s", c.method, exec.gotSQL)
		}
	}
}

// TestZeroParamExecuteSyntax 全 is_null 的 INSERT 不能生成 `EXECUTE kore_stmt()`。
// 真机证据：EXECUTE 空括号是 syntax error at or near ")"。
func TestZeroParamExecuteSyntax(t *testing.T) {
	exec := &fakeExec{query: QueryResult{Rows: []json.RawMessage{json.RawMessage(`{"affected":1}`)}}}
	params := `{"instance":"default","schema":"public","table":"t",` +
		`"values":[{"column":"id","is_null":true},{"column":"note","is_null":true}],` +
		`"confirm":true,"audit_note":"nulls"}`
	if _, perr := Call("db-postgres.insertRow", json.RawMessage(params), testConfig(), exec); perr != nil {
		t.Fatalf("insertRow 失败: %v", perr)
	}
	if strings.Contains(exec.gotSQL, "EXECUTE kore_stmt()") || strings.Contains(exec.gotSQL, "EXECUTE kore_stmt);") {
		t.Fatalf("零参数生成了非法 EXECUTE: %s", exec.gotSQL)
	}
	if !strings.Contains(exec.gotSQL, "EXECUTE kore_stmt;") {
		t.Fatalf("零参数应为 `EXECUTE kore_stmt;`: %s", exec.gotSQL)
	}
	if !strings.Contains(exec.gotSQL, "VALUES (NULL, NULL)") {
		t.Fatalf("全 NULL 列未正确渲染: %s", exec.gotSQL)
	}
}

// TestIndexDDLUsesTargetDatabase 索引 DDL 必须连到调用方指定的库。
// 真机证据：连 postgres 库对 myapp 的表建索引报 relation ... does not exist。
func TestIndexDDLUsesTargetDatabase(t *testing.T) {
	create := `{"instance":"default","database":"myapp","schema":"public","table":"t","name":"idx_t_id",` +
		`"columns":["id"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"x"}`
	exec := &fakeExec{}
	if _, perr := Call("db-postgres.createIndex", json.RawMessage(create), testConfig(), exec); perr != nil {
		t.Fatalf("createIndex 失败: %v", perr)
	}
	if exec.createIndexDB != "myapp" {
		t.Fatalf("createIndex 库=%q，期望 myapp（跨库 DDL 会打到错的库）", exec.createIndexDB)
	}

	drop := `{"instance":"default","database":"myapp","schema":"public","name":"idx_t_id",` +
		`"confirm":true,"confirm_text":"DROP INDEX","audit_note":"x"}`
	exec = &fakeExec{}
	if _, perr := Call("db-postgres.dropIndex", json.RawMessage(drop), testConfig(), exec); perr != nil {
		t.Fatalf("dropIndex 失败: %v", perr)
	}
	if exec.dropIndexDB != "myapp" {
		t.Fatalf("dropIndex 库=%q，期望 myapp", exec.dropIndexDB)
	}
}

// TestIndexDDLRequiresExplicitSchema 索引 DDL 不接受空 schema（不能用 search_path 猜）。
func TestIndexDDLRequiresExplicitSchema(t *testing.T) {
	create := `{"instance":"default","database":"myapp","table":"t","name":"idx",` +
		`"columns":["id"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"x"}`
	exec := &fakeExec{}
	_, perr := Call("db-postgres.createIndex", json.RawMessage(create), testConfig(), exec)
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("空 schema 建索引错误=%v，期望 E_INVALID", perr)
	}
	if exec.createIndexCalls != 0 {
		t.Fatalf("空 schema 仍触达执行面")
	}
}

// TestParseDurationSettingUnits 单位换算必须按 PG 语义，不能被 Sscanf 吞掉单位。
// 真机证据：current_setting 回显 '2min' / '1h'，旧实现解析成 2 / 1。
func TestParseDurationSettingUnits(t *testing.T) {
	cases := map[string]struct {
		want int64
		ok   bool
	}{
		"-1": {-1, true}, "off": {-1, true}, "0": {0, true}, "250": {250, true},
		"250ms": {250, true}, "2s": {2000, true}, "2sec": {2000, true},
		"2min": {120000, true}, "1h": {3600000, true}, "1hour": {3600000, true},
		"1d": {86400000, true}, "": {0, false}, "abc": {0, false}, "5gb": {0, false},
	}
	for setting, want := range cases {
		got, ok := parseDurationSetting(setting)
		if ok != want.ok || (ok && got != want.want) {
			t.Fatalf("parseDurationSetting(%q)=(%d,%v)，期望 (%d,%v)", setting, got, ok, want.want, want.ok)
		}
	}
}

// TestDescribeTableForeignKeyTarget describeTable 的外键目标必须是**被引用表**，不是本表。
// 真机证据：ord2_cid_fkey 的 foreign_table 旧实现返回 ord2（本表），应为 customers。
func TestDescribeTableForeignKeyTarget(t *testing.T) {
	exec := &fakeExec{}
	if _, perr := Call("db-postgres.describeTable",
		json.RawMessage(`{"instance":"default","schema":"public","table":"ord2"}`), testConfig(), exec); perr != nil {
		t.Fatalf("describeTable 失败: %v", perr)
	}
	sql := exec.gotSQL
	for _, want := range []string{
		"COALESCE(fns.nspname, '')::text AS foreign_schema",
		"COALESCE(fcl.relname, '')::text AS foreign_table",
	} {
		if !strings.Contains(sql, want) {
			t.Fatalf("constraints SQL 缺 %q（会把本表当外键目标）: %s", want, sql)
		}
	}
	if strings.Contains(sql, "COALESCE(cl.relname, '')::text AS foreign_table") {
		t.Fatalf("仍在用本表别名 cl 当外键目标: %s", sql)
	}
}

// TestDecodeColumnInfoBoolean describeTable 的 nullable 必须能解析 psql 的 t/f 文本。
// 真机证据：psql --csv 把 boolean 渲染成 t/f，旧实现 json.Unmarshal 进 bool 字段失败后
// continue 掉整行，用户拿到 columns:[] 且毫无提示（E2E STEP2 抓到）。
func TestDecodeColumnInfoBoolean(t *testing.T) {
	cases := []struct {
		nullable string
		want     bool
	}{
		{"t", true}, {"f", false}, {"true", true}, {"false", false}, {"", false},
	}
	for _, c := range cases {
		raw := json.RawMessage(`{"name":"amount","data_type":"numeric","udt_name":"numeric",` +
			`"nullable":"` + c.nullable + `","default":"","ordinal_position":3}`)
		item, err := decodeColumnInfo(raw)
		if err != nil {
			t.Fatalf("nullable=%q 解析失败: %v", c.nullable, err)
		}
		if item.Nullable != c.want || item.Name != "amount" || item.OrdinalPosition != 3 {
			t.Fatalf("nullable=%q 解析结果=%+v，期望 nullable=%v", c.nullable, item, c.want)
		}
	}
	// 不可识别的布尔值必须报错，不能静默当成 false。
	if _, err := decodeColumnInfo(json.RawMessage(`{"name":"x","nullable":"maybe"}`)); err == nil {
		t.Fatal("非法布尔值应报错，不能静默当成 false")
	}
}

// TestDescribeTableColumnsNeverSilentlyEmpty 列解析失败必须报错，不能静默返回空数组。
func TestDescribeTableColumnsNeverSilentlyEmpty(t *testing.T) {
	// 执行面回一行无法解析的列（nullable 给非法值）。
	exec := &fakeExec{query: QueryResult{
		Columns: []string{"name", "nullable"},
		Rows:    []json.RawMessage{json.RawMessage(`{"name":"x","nullable":"maybe"}`)},
	}}
	_, perr := Call("db-postgres.describeTable",
		json.RawMessage(`{"instance":"default","schema":"public","table":"t"}`), testConfig(), exec)
	if perr == nil {
		t.Fatal("列解析失败必须返回错误，不能静默返回空 columns")
	}
}
