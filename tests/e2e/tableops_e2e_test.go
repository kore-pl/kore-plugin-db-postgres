// Package e2e 的表操作真机用例：真实 PostgreSQL 16，覆盖建临时库 → 建表 →
// insertRow → tableRows → updateRow → createIndex → explain → 导出，不 mock 任何一层。
//
// 默认跳过；需要先启动容器（本机没有 psql 时插件会自动回退 docker exec）：
//
//	docker run -d --name kore-pg-tableops -p 15999:5432 -e POSTGRES_PASSWORD=*** postgres:16
//	KORE_PG_E2E=1 KORE_PG_DOCKER_CONTAINER=kore-pg-tableops KORE_PG_E2E_PORT=15999 \
//	  go test -timeout 300s -v ./tests/e2e -run TestRealTableOps
//
// 与 postgres_e2e_test.go 的只读用例隔离：本套件自建表、自删库，不碰 postgres 库对象。
package e2e_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

// tableOpsDB 是本套件专用的临时库。
const tableOpsDB = "kore_tableops_e2e"

// tableOpsEnv 返回本次用的容器与端口：允许用独立的容器/端口，不干扰只读套件。
func tableOpsEnv() (container string, port int) {
	container = strings.TrimSpace(os.Getenv("KORE_PG_DOCKER_CONTAINER"))
	if container == "" {
		container = e2eContainer
	}
	port = e2ePort
	if raw := strings.TrimSpace(os.Getenv("KORE_PG_E2E_PORT")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			port = parsed
		}
	}
	return container, port
}

// TestRealTableOps 是 0.7.0 表操作能力的真机闭环，每一步都把真实响应留作证据。
//
// 断言重点不是「调用没报错」，而是**落到真实数据库上的效果**：
//   - insertRow 的 affected 真实为 1（不是恒 0）；
//   - tableRows 的 count 是全表命中数、分页 correctly 切片；
//   - updateRow 改的是目标行，库里真读得到新值；
//   - createIndex 建在**目标库**（跨库会直接报 relation does not exist）；
//   - explain 返回真实计划行；
//   - 导出（query 全表）读到的行数与前面写入一致。
func TestRealTableOps(t *testing.T) {
	if os.Getenv("KORE_PG_E2E") != "1" {
		t.Skip("设置 KORE_PG_E2E=1 并启动 postgres:16 容器后运行")
	}
	container, port := tableOpsEnv()
	requireContainer(t, container)
	seedTableOpsDatabase(t, container)

	binary := buildPlugin(t)
	stateDir := t.TempDir()
	conn := startPlugin(t, binary, container, stateDir)
	defer func() { _ = conn.Close() }()

	setParams := fmt.Sprintf(`{"values":{"host":"127.0.0.1","port":%d,"user":"postgres","password":"%s"}}`, port, e2ePassword)
	result, perr := call(t, conn, "db-postgres.config.set", setParams)
	mustOK(t, "STEP0 config.set", result, perr)

	// ── 1. tables：临时库里能看到刚建的表 ──
	result, perr = call(t, conn, "db-postgres.tables",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public"}`)
	mustOK(t, "STEP1 db-postgres.tables", result, perr)
	var tables struct {
		Tables []struct {
			Schema string `json:"schema"`
			Name   string `json:"name"`
			Type   string `json:"type"`
		} `json:"tables"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal(result, &tables); err != nil {
		t.Fatalf("解析 tables: %v（%s）", err, result)
	}
	if !hasTable(tables.Tables, "public", "orders") {
		t.Fatalf("tables 未列出 public.orders: %s", result)
	}

	// ── 2. describeTable：列与外键目标都真实 ──
	result, perr = call(t, conn, "db-postgres.describeTable",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders"}`)
	mustOK(t, "STEP2 db-postgres.describeTable", result, perr)
	var describe struct {
		Columns []struct {
			Name string `json:"name"`
		} `json:"columns"`
	}
	if err := json.Unmarshal(result, &describe); err != nil {
		t.Fatalf("解析 describeTable: %v（%s）", err, result)
	}
	if len(describe.Columns) < 3 {
		t.Fatalf("describeTable 列数=%d，期望 ≥3: %s", len(describe.Columns), result)
	}

	// ── 3. insertRow：affected 必须是真实 1 ──
	result, perr = call(t, conn, "db-postgres.insertRow",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"values":[{"column":"id","value":"1"},{"column":"name","value":"o'brien"},{"column":"amount","value":"10.5"},{"column":"note","is_null":true}],`+
			`"confirm":true,"audit_note":"r194 e2e 插入首行"}`)
	mustOK(t, "STEP3 db-postgres.insertRow", result, perr)
	var inserted struct {
		Affected  int64 `json:"affected"`
		Committed bool  `json:"committed"`
	}
	if err := json.Unmarshal(result, &inserted); err != nil {
		t.Fatalf("解析 insertRow: %v（%s）", err, result)
	}
	if inserted.Affected != 1 || !inserted.Committed {
		t.Fatalf("insertRow affected=%d committed=%v，期望 1/true（affected 恒 0 是 r194 缺陷）: %s",
			inserted.Affected, inserted.Committed, result)
	}

	// 再插两行，供分页与 count 验证。
	for _, row := range []struct{ id, name, amount string }{
		{"2", "alice", "20"}, {"3", "bob", "30"},
	} {
		params := fmt.Sprintf(`{"instance":"default","database":"%s","schema":"public","table":"orders",`+
			`"values":[{"column":"id","value":"%s"},{"column":"name","value":"%s"},{"column":"amount","value":"%s"}],`+
			`"confirm":true,"audit_note":"r194 e2e seed"}`, tableOpsDB, row.id, row.name, row.amount)
		result, perr = call(t, conn, "db-postgres.insertRow", params)
		mustOK(t, "STEP3b insertRow "+row.id, result, perr)
	}

	// ── 4. tableRows：count 是全表 3，分页 size=2 ──
	result, perr = call(t, conn, "db-postgres.tableRows",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"order":[{"column":"id","direction":"ASC"}],"page":1,"page_size":2}`)
	mustOK(t, "STEP4 db-postgres.tableRows", result, perr)
	var rows struct {
		Count    int64             `json:"count"`
		RowCount int               `json:"row_count"`
		Page     int               `json:"page"`
		PageSize int               `json:"page_size"`
		Rows     []json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(result, &rows); err != nil {
		t.Fatalf("解析 tableRows: %v（%s）", err, result)
	}
	if rows.Count != 3 {
		t.Fatalf("tableRows count=%d，期望 3（必须是全表命中数，不是当页行数）: %s", rows.Count, result)
	}
	if rows.RowCount != 2 || len(rows.Rows) != 2 {
		t.Fatalf("tableRows 当页行数=%d，期望 2: %s", rows.RowCount, result)
	}
	// 引号值经参数化写入后应原样读回（o'brien 不被截断/转义错）。
	if !strings.Contains(string(rows.Rows[0]), "o'brien") {
		t.Fatalf("首行未原样读回 o'brien（参数化绑定出错）: %s", rows.Rows[0])
	}

	// 第 2 页拿到剩余 1 行。
	result, perr = call(t, conn, "db-postgres.tableRows",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"order":[{"column":"id","direction":"ASC"}],"page":2,"page_size":2}`)
	mustOK(t, "STEP4b tableRows page=2", result, perr)
	var page2 struct {
		Count    int64             `json:"count"`
		RowCount int               `json:"row_count"`
		Rows     []json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(result, &page2); err != nil {
		t.Fatalf("解析 page2: %v（%s）", err, result)
	}
	if page2.RowCount != 1 || page2.Count != 3 {
		t.Fatalf("第 2 页 row_count=%d count=%d，期望 1/3: %s", page2.RowCount, page2.Count, result)
	}

	// 结构化 where 过滤。
	result, perr = call(t, conn, "db-postgres.tableRows",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"where":[{"column":"name","op":"=","value":"alice"}]}`)
	mustOK(t, "STEP4c tableRows where", result, perr)
	var filtered struct {
		Count int64 `json:"count"`
	}
	if err := json.Unmarshal(result, &filtered); err != nil {
		t.Fatalf("解析 filtered: %v（%s）", err, result)
	}
	if filtered.Count != 1 {
		t.Fatalf("where name=alice 命中=%d，期望 1: %s", filtered.Count, result)
	}

	// ── 5. updateRow：affected=1，且库里真读到新值 ──
	result, perr = call(t, conn, "db-postgres.updateRow",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"values":[{"column":"name","value":"renamed"}],"primary_key":"id","key_value":"2",`+
			`"confirm":true,"audit_note":"r194 e2e 改名"}`)
	mustOK(t, "STEP5 db-postgres.updateRow", result, perr)
	var updated struct {
		Affected int64 `json:"affected"`
	}
	if err := json.Unmarshal(result, &updated); err != nil {
		t.Fatalf("解析 updateRow: %v（%s）", err, result)
	}
	if updated.Affected != 1 {
		t.Fatalf("updateRow affected=%d，期望 1: %s", updated.Affected, result)
	}
	result, perr = call(t, conn, "db-postgres.tableRows",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"where":[{"column":"id","op":"=","value":"2"}]}`)
	mustOK(t, "STEP5b 回读改名结果", result, perr)
	if !strings.Contains(string(result), "renamed") {
		t.Fatalf("updateRow 后回读不到 renamed（写没落库）: %s", result)
	}

	// ── 6. createIndex：建在目标库（跨库会 relation does not exist）──
	// 断言 result 内容而不只是「没报错」：r195 的缺陷正是 mustOK 全过、result 却是空帧。
	result, perr = call(t, conn, "db-postgres.createIndex",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders","name":"idx_orders_name",`+
			`"columns":["name"],"confirm":true,"confirm_text":"CREATE INDEX","audit_note":"r194 e2e 建索引"}`)
	mustOK(t, "STEP6 db-postgres.createIndex", result, perr)
	assertIndexChange(t, "STEP6 createIndex result", result, "create_index")

	// indexes 必须能看到它。
	result, perr = call(t, conn, "db-postgres.indexes",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders"}`)
	mustOK(t, "STEP6b db-postgres.indexes", result, perr)
	if !strings.Contains(string(result), "idx_orders_name") {
		t.Fatalf("indexes 未列出新建的 idx_orders_name（DDL 可能打到了别的库）: %s", result)
	}
	// 真值断言：主键索引 primary=true，新建的普通索引 primary=false。
	// 旧实现用 indexdef 文本找 "PRIMARY KEY"（该串从不出现），恒为 false。
	indexList := decodeIndexes(t, "STEP6b indexes", result)
	assertIndexFlags(t, "STEP6b", indexList, "orders_pkey", true, true)
	assertIndexFlags(t, "STEP6b", indexList, "idx_orders_name", false, false)

	// ── 7. explain：返回真实计划行 ──
	result, perr = call(t, conn, "db-postgres.explain",
		`{"instance":"default","database":"`+tableOpsDB+`","sql":"SELECT id, name FROM orders WHERE name = 'alice'","analyze":true}`)
	mustOK(t, "STEP7 db-postgres.explain", result, perr)
	var plan struct {
		Plan    []string `json:"plan"`
		Analyze bool     `json:"analyze"`
		Count   int      `json:"count"`
	}
	if err := json.Unmarshal(result, &plan); err != nil {
		t.Fatalf("解析 explain: %v（%s）", err, result)
	}
	if plan.Count == 0 || len(plan.Plan) == 0 {
		t.Fatalf("explain 未返回计划行: %s", result)
	}
	if !strings.Contains(strings.Join(plan.Plan, "\n"), "Scan") {
		t.Fatalf("explain 计划里没有 Scan（可能不是真实计划）: %s", result)
	}

	// ── 8. dropIndex：删完 indexes 里就没了 ──
	// 同样断言 result 内容：dropIndex 在 r195 也是空帧。
	result, perr = call(t, conn, "db-postgres.dropIndex",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","name":"idx_orders_name",`+
			`"confirm":true,"confirm_text":"DROP INDEX","audit_note":"r194 e2e 删索引"}`)
	mustOK(t, "STEP8 db-postgres.dropIndex", result, perr)
	assertIndexChange(t, "STEP8 dropIndex result", result, "drop_index")
	result, perr = call(t, conn, "db-postgres.indexes",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders"}`)
	mustOK(t, "STEP8b 回读索引", result, perr)
	if strings.Contains(string(result), "idx_orders_name") {
		t.Fatalf("dropIndex 后索引仍在: %s", result)
	}
	// 删除后主键索引仍在且 primary 仍为 true（不会被误判成普通索引）。
	assertIndexFlags(t, "STEP8b", decodeIndexes(t, "STEP8b indexes", result), "orders_pkey", true, true)

	// ── 9. deleteRow：删一行后 count 变 2 ──
	result, perr = call(t, conn, "db-postgres.deleteRow",
		`{"instance":"default","database":"`+tableOpsDB+`","schema":"public","table":"orders",`+
			`"primary_key":"id","key_value":"3","confirm":true,"audit_note":"r194 e2e 删行"}`)
	mustOK(t, "STEP9 db-postgres.deleteRow", result, perr)
	var deleted struct {
		Affected int64 `json:"affected"`
	}
	if err := json.Unmarshal(result, &deleted); err != nil {
		t.Fatalf("解析 deleteRow: %v（%s）", err, result)
	}
	if deleted.Affected != 1 {
		t.Fatalf("deleteRow affected=%d，期望 1: %s", deleted.Affected, result)
	}

	// ── 10. 导出：query 全表读出，行数与写入一致 ──
	result, perr = call(t, conn, "db-postgres.query",
		`{"instance":"default","database":"`+tableOpsDB+`","sql":"SELECT id, name, amount, note FROM orders ORDER BY id"}`)
	mustOK(t, "STEP10 db-postgres.query（导出）", result, perr)
	var exported struct {
		RowCount int               `json:"row_count"`
		Rows     []json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(result, &exported); err != nil {
		t.Fatalf("解析导出: %v（%s）", err, result)
	}
	if exported.RowCount != 2 {
		t.Fatalf("导出行数=%d，期望 2（插 3 删 1）: %s", exported.RowCount, result)
	}
	if !strings.Contains(string(result), "null") {
		t.Fatalf("导出未保留 NULL 语义（note 列应为 null）: %s", result)
	}

	// ── 11. instance 缺省回落 default（与 backup/restore 同口径）──
	// r195 契约不一致：表操作方法强制 instance，backup 允许省略。统一后省略也必须可用，
	// 且回显的 instance 就是 default（证明落到的是 default 而非别的实例）。
	result, perr = call(t, conn, "db-postgres.indexes",
		`{"database":"`+tableOpsDB+`","schema":"public","table":"orders"}`)
	mustOK(t, "STEP11 indexes 省略 instance", result, perr)
	var omitted struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal(result, &omitted); err != nil {
		t.Fatalf("解析 STEP11: %v（%s）", err, result)
	}
	if omitted.Instance != "default" {
		t.Fatalf("省略 instance 时回显 instance=%q，期望 default: %s", omitted.Instance, result)
	}
}

// hasTable 判断 tables 结果里是否含指定 schema.name。
func hasTable(items []struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Type   string `json:"type"`
}, schema, name string) bool {
	for _, item := range items {
		if item.Schema == schema && item.Name == name {
			return true
		}
	}
	return false
}

// assertIndexChange 断言索引 DDL 的 result **内容**，而不只是「调用没报错」。
//
// r195 真机缺陷：createIndex/dropIndex 返回 {"type":"response","id":"i2","req_id":"r2"}
// ——无 result 无 error，而当时的 e2e 只 mustOK 就放行（mustOK 收到 nil/nil 视为成功）。
// 这里强制：result 非空、operation 精确匹配、executed 为 true，三者缺一即失败。
func assertIndexChange(t *testing.T, label string, result json.RawMessage, wantOperation string) {
	t.Helper()
	if len(result) == 0 {
		t.Fatalf("%s 返回空帧（无 result）——调用方无法区分成功与未执行", label)
	}
	var parsed struct {
		Operation string `json:"operation"`
		Executed  *bool  `json:"executed"`
	}
	if err := json.Unmarshal(result, &parsed); err != nil {
		t.Fatalf("%s 解析失败: %v（%s）", label, err, result)
	}
	if parsed.Operation != wantOperation {
		t.Fatalf("%s operation=%q，期望 %q（%s）", label, parsed.Operation, wantOperation, result)
	}
	if parsed.Executed == nil {
		t.Fatalf("%s 缺少 executed 字段（README 承诺 {operation, executed}）: %s", label, result)
	}
	if !*parsed.Executed {
		t.Fatalf("%s executed=false，期望 true: %s", label, result)
	}
}

// decodeIndexes 解析 indexes 结果。
func decodeIndexes(t *testing.T, label string, raw json.RawMessage) []struct {
	Name    string `json:"name"`
	Unique  bool   `json:"unique"`
	Primary bool   `json:"primary"`
} {
	t.Helper()
	var parsed struct {
		Indexes []struct {
			Name    string `json:"name"`
			Unique  bool   `json:"unique"`
			Primary bool   `json:"primary"`
		} `json:"indexes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("%s 解析失败: %v（%s）", label, err, raw)
	}
	if len(parsed.Indexes) == 0 {
		t.Fatalf("%s 索引列表为空: %s", label, raw)
	}
	return parsed.Indexes
}

// assertIndexFlags 断言指定索引的 unique/primary 真值。
//
// 真值来源是 pg_index.indisprimary（容器内 psql 直查可复核），不是 indexdef 文本：
// PG 的主键索引写作 CREATE UNIQUE INDEX orders_pkey …，从不含 "PRIMARY KEY" 字样。
func assertIndexFlags(t *testing.T, label string, indexes []struct {
	Name    string `json:"name"`
	Unique  bool   `json:"unique"`
	Primary bool   `json:"primary"`
}, name string, wantUnique, wantPrimary bool) {
	t.Helper()
	for _, item := range indexes {
		if item.Name != name {
			continue
		}
		if item.Unique != wantUnique || item.Primary != wantPrimary {
			t.Fatalf("%s 索引 %s unique/primary=%v/%v，期望 %v/%v",
				label, name, item.Unique, item.Primary, wantUnique, wantPrimary)
		}
		return
	}
	t.Fatalf("%s 未找到索引 %s", label, name)
}

// seedTableOpsDatabase 建一个干净的临时库 + orders 表（含 NULL 列与外键，覆盖两类边界）。
// 每次重建：用例断言的是「这次跑出来的状态」，不能受上一轮残留影响。
func seedTableOpsDatabase(t *testing.T, container string) {
	t.Helper()
	dockerExec(t, container, "psql", "-U", "postgres", "-d", "postgres", "-c",
		"DROP DATABASE IF EXISTS "+tableOpsDB)
	dockerExec(t, container, "psql", "-U", "postgres", "-d", "postgres", "-c",
		"CREATE DATABASE "+tableOpsDB)
	dockerExec(t, container, "psql", "-U", "postgres", "-d", tableOpsDB, "-c",
		"CREATE TABLE orders (id int PRIMARY KEY, name text NOT NULL, amount numeric, note text)")
	dockerExec(t, container, "psql", "-U", "postgres", "-d", tableOpsDB, "-c",
		"CREATE TABLE customers (id int PRIMARY KEY)")
	dockerExec(t, container, "psql", "-U", "postgres", "-d", tableOpsDB, "-c",
		"ALTER TABLE orders ADD COLUMN customer_id int REFERENCES customers(id)")
}
