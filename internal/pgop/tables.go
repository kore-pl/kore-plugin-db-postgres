package pgop

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 0.7.0 表操作的方法层：参数校验 → 结构安全 → 执行面调用 → 显式结构化结果。
// 所有写操作要求 system:admin + confirm=true + 显式非系统 schema；DDL 额外要求 confirm_text。

// normalizeReadTarget 解析表操作读路径的目标（实例 / 库 / schema）。
//
// instance 用 resolveInstance 而不是 findInstance：同仓 backup/restore 早就允许省略 instance
// 并回落 default，表操作却强制必填，同一插件两套语义（r195 契约不一致）。这里统一为
// 「显式名字优先 → default → 唯一实例 → 多实例才要求显式指定」，与 db-mysql 表操作同口径。
func normalizeReadTarget(instanceCfg Config, instance, database, schema string) (InstanceConfig, string, string, *pluginapi.Error) {
	ic, perr := resolveInstance(instanceCfg, instance)
	if perr != nil {
		return InstanceConfig{}, "", "", perr
	}
	db, perr := resolveDatabase(database)
	if perr != nil {
		return InstanceConfig{}, "", "", perr
	}
	schema = strings.TrimSpace(schema)
	if err := validateSchemaName(schema); err != nil {
		return InstanceConfig{}, "", "", invalid(err.Error())
	}
	return ic, db, schema, nil
}

// normalizeWriteTarget 解析表操作写路径的目标；instance 语义同 normalizeReadTarget。
func normalizeWriteTarget(cfg Config, instance, database, schema string) (InstanceConfig, string, string, *pluginapi.Error) {
	if perr := requireAdmin(cfg); perr != nil {
		return InstanceConfig{}, "", "", perr
	}
	ic, perr := resolveInstance(cfg, instance)
	if perr != nil {
		return InstanceConfig{}, "", "", perr
	}
	db, perr := resolveDatabase(database)
	if perr != nil {
		return InstanceConfig{}, "", "", perr
	}
	schema, err := normalizeSchemaForWrite(schema)
	if err != nil {
		return InstanceConfig{}, "", "", invalid(err.Error())
	}
	return ic, db, schema, nil
}

func requireConfirm(confirm bool, auditNote string) *pluginapi.Error {
	if !confirm {
		return invalid("写操作不可撤销：请传 confirm=true 并填写 audit_note 说明操作原因")
	}
	if strings.TrimSpace(auditNote) == "" {
		return invalid("请填写 audit_note（操作原因），本次调用会写入审计日志")
	}
	return nil
}

func requireDDLConfirm(confirm bool, confirmText, expected, auditNote string) *pluginapi.Error {
	if perr := requireConfirm(confirm, auditNote); perr != nil {
		return perr
	}
	if !strings.EqualFold(strings.TrimSpace(confirmText), expected) {
		return invalid("危险操作需要手打确认短语：请把 confirm_text 设为 " + expected)
	}
	return nil
}

// normalizePage 归一化分页入参：0 表示「未传，走默认值」，负数与超上限一律拒绝。
//
// 上一版把 defaultSize 标成 `_ = defaultSize` 丢掉了：调用方按 README 省略 page/page_size
// （字段缺省为 0）时会直接报「page 需在 1 到 100000 之间」，默认分页从未生效。
func normalizePage(page, pageSize, defaultSize, maxSize int) (int, int, *pluginapi.Error) {
	if page == 0 {
		page = 1
	}
	if pageSize == 0 {
		pageSize = defaultSize
	}
	if page < 1 || page > maxPageNumber {
		return 0, 0, invalid(fmt.Sprintf("page 需在 1 到 %d 之间（省略表示第 1 页）", maxPageNumber))
	}
	if pageSize < 1 || pageSize > maxSize {
		return 0, 0, invalid(fmt.Sprintf("page_size 需在 1 到 %d 之间（省略表示 %d）", maxSize, defaultSize))
	}
	return page, pageSize, nil
}

// callTables 列出表/视图，显式支持多 schema（schema 省略时按当前 search_path）。
func callTables(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p tablesParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeReadTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	var b strings.Builder
	b.WriteString("SELECT n.nspname::text AS schema, c.relname::text AS name, ")
	b.WriteString("CASE c.relkind WHEN 'r' THEN 'table' WHEN 'v' THEN 'view' WHEN 'm' THEN 'materialized_view' WHEN 'p' THEN 'partitioned_table' ELSE c.relkind::text END AS type, ")
	b.WriteString("COALESCE(pg_total_relation_size(c.oid), 0)::bigint AS size_bytes, ")
	b.WriteString("COALESCE(c.reltuples::bigint, 0)::bigint AS row_estimate ")
	b.WriteString("FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace ")
	b.WriteString("WHERE c.relkind IN ('r','v','m','p') AND n.nspname NOT IN ('pg_catalog','information_schema') ")
	b.WriteString("AND n.nspname NOT LIKE 'pg_toast%' AND n.nspname NOT LIKE 'pg_temp%' ")
	if schema != "" {
		b.WriteString("AND n.nspname = ")
		b.WriteString(quoteLiteral(schema))
	}
	b.WriteString(" ORDER BY n.nspname, c.relname LIMIT ")
	b.WriteString(fmt.Sprintf("%d", maxTablesPageSize+1))
	result, err := exec.Query(ic, b.String(), db, maxTablesPageSize+1)
	if err != nil {
		return nil, classify(err)
	}
	tables := make([]TableInfo, 0, len(result.Rows))
	for _, row := range result.Rows {
		var item struct {
			Schema      string `json:"schema"`
			Name        string `json:"name"`
			Type        string `json:"type"`
			SizeBytes   int64  `json:"size_bytes"`
			RowEstimate int64  `json:"row_estimate"`
		}
		if err := json.Unmarshal(row, &item); err != nil || item.Name == "" {
			continue
		}
		tables = append(tables, TableInfo(item))
	}
	truncated := len(tables) > maxTablesPageSize
	if truncated {
		tables = tables[:maxTablesPageSize]
	}
	return encode(TablesResult{
		Instance: ic.Name, Database: db, Schema: schema, Tables: tables,
		Count: len(tables), Truncated: truncated,
	})
}

// callTableRows 按结构化 where/order 分页读表，并带 count 总数。
func callTableRows(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p tableRowsParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeReadTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Table); err != nil {
		return nil, invalid(err.Error())
	}
	if len(p.Where) > maxWhereConditions {
		return nil, invalid(fmt.Sprintf("请减少 where 条件，最多 %d 条", maxWhereConditions))
	}
	if len(p.Order) > maxOrderTerms {
		return nil, invalid(fmt.Sprintf("请减少 order 排序项，最多 %d 项", maxOrderTerms))
	}
	page, pageSize, perr := normalizePage(p.Page, p.PageSize, defaultRowsPageSize, maxRowsPageSize)
	if perr != nil {
		return nil, perr
	}
	b, err := buildTableRowsSQL(schema, p.Table, p.Where, p.Order, page, pageSize)
	if err != nil {
		return nil, invalid(err.Error())
	}
	sql := prepareExecuteSQL(b)
	result, execErr := exec.Query(ic, sql, db, pageSize+1)
	if execErr != nil {
		return nil, classify(execErr)
	}
	rows, count, truncated := decodeCountedRows(result)
	return encode(TableRowsResult{
		Instance: ic.Name, Database: db, Schema: schema, Table: p.Table,
		Columns: result.Columns, Rows: rows, Count: count, Page: page, PageSize: pageSize,
		RowCount: len(rows), Truncated: truncated,
	})
}

// callInsertRow 参数化 INSERT（两级确认 + 审计）。
func callInsertRow(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p insertRowParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeWriteTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Table); err != nil {
		return nil, invalid(err.Error())
	}
	if perr := requireConfirm(p.Confirm, p.AuditNote); perr != nil {
		return nil, perr
	}
	b, err := buildInsertSQL(schema, p.Table, p.Values)
	if err != nil {
		return nil, invalid(err.Error())
	}
	affected, perr := execCountedDML(exec, ic, db, b)
	if perr != nil {
		return nil, perr
	}
	return encode(RowChangeResult{
		Instance: ic.Name, Database: db, Schema: schema, Table: p.Table,
		Operation: "insert", Affected: affected, Committed: true, AuditNote: p.AuditNote,
	})
}

// callUpdateRow 参数化 UPDATE（按主键，两级确认 + 审计）。
func callUpdateRow(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p updateRowParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeWriteTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Table); err != nil {
		return nil, invalid(err.Error())
	}
	if perr := requireConfirm(p.Confirm, p.AuditNote); perr != nil {
		return nil, perr
	}
	b, err := buildUpdateSQL(schema, p.Table, p.Values, p.PrimaryKey, p.KeyValue)
	if err != nil {
		return nil, invalid(err.Error())
	}
	affected, perr := execCountedDML(exec, ic, db, b)
	if perr != nil {
		return nil, perr
	}
	return encode(RowChangeResult{
		Instance: ic.Name, Database: db, Schema: schema, Table: p.Table,
		Operation: "update", Affected: affected, Committed: true, AuditNote: p.AuditNote,
	})
}

// callDeleteRow 参数化 DELETE（按主键，两级确认 + 审计）。
func callDeleteRow(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p deleteRowParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeWriteTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Table); err != nil {
		return nil, invalid(err.Error())
	}
	if perr := requireConfirm(p.Confirm, p.AuditNote); perr != nil {
		return nil, perr
	}
	b, err := buildDeleteSQL(schema, p.Table, p.PrimaryKey, p.KeyValue)
	if err != nil {
		return nil, invalid(err.Error())
	}
	affected, perr := execCountedDML(exec, ic, db, b)
	if perr != nil {
		return nil, perr
	}
	return encode(RowChangeResult{
		Instance: ic.Name, Database: db, Schema: schema, Table: p.Table,
		Operation: "delete", Affected: affected, Committed: true, AuditNote: p.AuditNote,
	})
}

// callDescribeTable 读取列 / 约束 / 主键 / 外键（显式 schema，多 schema 可用）。
func callDescribeTable(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p indexesParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeReadTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Table); err != nil {
		return nil, invalid(err.Error())
	}
	// nullable 必须 ::text 输出：psql 在 --csv 下把 boolean 渲染成 t/f，直接塞进 Go 的 bool
	// 字段会反序列化失败，上一版因此把整行 continue 掉——用户拿到空 columns 且没有任何报错。
	columnSQL := "SELECT c.column_name::text AS name, c.data_type::text AS data_type, c.udt_name::text AS udt_name, " +
		"(c.is_nullable = 'YES')::text AS nullable, COALESCE(c.column_default, '')::text AS default, c.ordinal_position::int AS ordinal_position " +
		"FROM information_schema.columns c WHERE c.table_name = " + quoteLiteral(p.Table)
	if schema != "" {
		columnSQL += " AND c.table_schema = " + quoteLiteral(schema)
	}
	columnSQL += " ORDER BY c.ordinal_position"
	columnResult, err := exec.Query(ic, columnSQL, db, maxTablesPageSize)
	if err != nil {
		return nil, classify(err)
	}
	columns := make([]ColumnInfo, 0, len(columnResult.Rows))
	for _, row := range columnResult.Rows {
		item, decodeErr := decodeColumnInfo(row)
		if decodeErr != nil {
			// 不再静默跳过：解析失败意味着这一列会从前端消失，必须让调用方看见。
			return nil, internalErr("解析列信息失败: " + decodeErr.Error())
		}
		if item.Name == "" {
			continue
		}
		columns = append(columns, item)
	}
	constraintSQL := "SELECT con.conname::text AS name, contype::text AS type, " +
		"array_to_string(ARRAY(SELECT a.attname::text FROM pg_attribute a JOIN unnest(con.conkey) WITH ORDINALITY k(attnum, ord) ON a.attnum = k.attnum WHERE a.attrelid = con.conrelid ORDER BY k.ord), ',') AS columns, " +
		"COALESCE(fns.nspname, '')::text AS foreign_schema, COALESCE(fcl.relname, '')::text AS foreign_table, " +
		"COALESCE(array_to_string(ARRAY(SELECT a.attname::text FROM pg_attribute a JOIN unnest(con.confkey) WITH ORDINALITY k(attnum, ord) ON a.attnum = k.attnum WHERE a.attrelid = con.confrelid ORDER BY k.ord), ','), '')::text AS foreign_columns " +
		"FROM pg_constraint con JOIN pg_class cl ON cl.oid = con.conrelid JOIN pg_namespace ns ON ns.oid = cl.relnamespace " +
		"LEFT JOIN pg_class fcl ON fcl.oid = con.confrelid LEFT JOIN pg_namespace fns ON fns.oid = fcl.relnamespace " +
		"WHERE cl.relname = " + quoteLiteral(p.Table)
	if schema != "" {
		constraintSQL += " AND ns.nspname = " + quoteLiteral(schema)
	}
	constraintSQL += " ORDER BY con.conname"
	constraintResult, err := exec.Query(ic, constraintSQL, db, maxTablesPageSize)
	if err != nil {
		return nil, classify(err)
	}
	constraints := make([]ConstraintInfo, 0, len(constraintResult.Rows))
	for _, row := range constraintResult.Rows {
		var item ConstraintInfo
		if err := json.Unmarshal(row, &item); err != nil || item.Name == "" {
			continue
		}
		constraints = append(constraints, item)
	}
	return encode(DescribeTableResult{
		Instance: ic.Name, Database: db, Schema: schema, Table: p.Table,
		Columns: columns, Constraints: constraints,
	})
}

// callIndexes 读取索引元数据（显式 schema，多 schema 可用）。
//
// unique / primary 必须取**目录真值**（pg_index.indisunique / pg_index.indisprimary），
// 不能从 indexdef 文本里找 "PRIMARY KEY"：PG 的主键索引写作
// `CREATE UNIQUE INDEX orders_pkey ON public.orders USING btree (id)`，该字符串**从不出现**，
// 旧实现因此让 primary 恒为 false（r195 真机：目录直查 indisprimary=t，插件给 false）。
// psql 在 --csv 下把 boolean 渲染成 t/f，故::text 取出后由 parsePgBool 显式解析，
// 解析失败返回 E_INTERNAL 而不是静默当成 false（同 describeTable 的口径）。
func callIndexes(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p indexesParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeReadTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if p.Table != "" {
		if err := validateTableName(p.Table); err != nil {
			return nil, invalid(err.Error())
		}
	}
	sql := "SELECT n.nspname::text AS schema, t.relname::text AS table, c.relname::text AS name, " +
		"i.indisunique::text AS is_unique, i.indisprimary::text AS is_primary, " +
		"COALESCE(pg_get_indexdef(c.oid), '')::text AS definition " +
		"FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid " +
		"JOIN pg_class t ON t.oid = i.indrelid JOIN pg_namespace n ON n.oid = c.relnamespace " +
		"WHERE n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'"
	if schema != "" {
		sql += " AND n.nspname = " + quoteLiteral(schema)
	}
	if p.Table != "" {
		sql += " AND t.relname = " + quoteLiteral(p.Table)
	}
	sql += " ORDER BY n.nspname, t.relname, c.relname LIMIT " + fmt.Sprintf("%d", maxTablesPageSize+1)
	result, err := exec.Query(ic, sql, db, maxTablesPageSize+1)
	if err != nil {
		return nil, classify(err)
	}
	indexes := make([]IndexInfo, 0, len(result.Rows))
	for _, row := range result.Rows {
		var item struct {
			Schema     string `json:"schema"`
			Table      string `json:"table"`
			Name       string `json:"name"`
			IsUnique   string `json:"is_unique"`
			IsPrimary  string `json:"is_primary"`
			Definition string `json:"definition"`
		}
		if err := json.Unmarshal(row, &item); err != nil || item.Name == "" {
			continue
		}
		unique, err := parsePgBool(item.IsUnique)
		if err != nil {
			return nil, internalErr("解析索引 unique 失败: " + err.Error())
		}
		primary, err := parsePgBool(item.IsPrimary)
		if err != nil {
			return nil, internalErr("解析索引 primary 失败: " + err.Error())
		}
		indexes = append(indexes, IndexInfo{
			Schema: item.Schema, Table: item.Table, Name: item.Name,
			Unique: unique, Primary: primary,
			Method: indexMethodFromDefinition(item.Definition), Columns: indexColumnsFromDefinition(item.Definition),
			Definition: item.Definition,
		})
	}
	truncated := len(indexes) > maxTablesPageSize
	if truncated {
		indexes = indexes[:maxTablesPageSize]
	}
	return encode(IndexesResult{
		Instance: ic.Name, Database: db, Schema: schema, Table: p.Table, Indexes: indexes, Count: len(indexes),
	})
}

func indexMethodFromDefinition(definition string) string {
	for _, method := range []string{"btree", "hash", "gin", "gist", "spgist", "brin"} {
		if strings.Contains(strings.ToLower(definition), "using "+method) {
			return method
		}
	}
	return "btree"
}

func indexColumnsFromDefinition(definition string) string {
	start := strings.Index(definition, "(")
	end := strings.LastIndex(definition, ")")
	if start < 0 || end <= start {
		return ""
	}
	return definition[start+1 : end]
}

// execCountedDML 执行一条参数化 DML 并返回**真实受影响行数**。
//
// psql 在 --csv 模式下对无 RETURNING 的 DML 不输出任何行，直接读 RowCount 永远得 0；
// 这里统一包成 CTE（dml RETURNING 1 → count(*)），一次往返拿到精确行数。
func execCountedDML(exec Executor, ic InstanceConfig, db string, b boundSQL) (int64, *pluginapi.Error) {
	counted := buildAffectedSQL(b.SQL)
	counted.Params = b.Params
	result, execErr := exec.Exec(ic, prepareExecuteSQL(counted), db, maxExecRows)
	if execErr != nil {
		return 0, classify(execErr)
	}
	return decodeAffected(result), nil
}

// callCreateIndex / callDropIndex 由独立文件实现（DDL 确认更严格）。
