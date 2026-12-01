package pgop

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 0.7.0 表操作的真实执行面：全部 SQL 由本文件白名单构造，目标库经 resolveDatabase 校验后
// 作为 psql -d 参数（不进 SQL）；所有字面量值通过 PREPARE/EXECUTE 的 $n 参数绑定。
// 不触碰宿主生产库：只在调用方明确配置实例时运行，缺省维护库为 postgres。

// queryText 执行一条只读 SQL 并按 limit 解析为文本行（每行保留原始 CSV 文本）。
func (c *Client) queryText(instance InstanceConfig, sql, database string, limit int) ([]string, error) {
	stdout, perr := c.run(instance, database, sql, c.queryTimeout())
	if perr != nil {
		return nil, perr
	}
	columns, cells, truncated, err := parseCSV(stdout, limit, maxCellBytes)
	if err != nil {
		return nil, opErrorf(pluginapi.E_INTERNAL, "解析查询输出失败: %v", err)
	}
	if truncated {
		return nil, opErrorf(pluginapi.E_UPSTREAM, "查询结果超过 %d 行上限", limit)
	}
	rows := make([]string, 0, len(cells))
	for _, row := range cells {
		parts := make([]string, len(row))
		copy(parts, row)
		rows = append(rows, strings.Join(parts, "\t"))
	}
	_ = columns
	return rows, nil
}

// firstScalar 执行只读 SQL 并取第一行第一列（用于 SET 回读）。
func (c *Client) firstScalar(instance InstanceConfig, database, sql string) (string, error) {
	stdout, perr := c.run(instance, database, sql, c.queryTimeout())
	if perr != nil {
		return "", perr
	}
	_, rows, _, err := parseCSV(stdout, 1, maxCellBytes)
	if err != nil {
		return "", opErrorf(pluginapi.E_INTERNAL, "解析回读输出失败: %v", err)
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "", opErrorf(pluginapi.E_UPSTREAM, "回读查询未返回数据行")
	}
	return rows[0][0], nil
}

// Explain 执行 EXPLAIN（可选 ANALYZE，仅用于只读 SELECT/WITH）并返回文本计划行。
func (c *Client) Explain(instance InstanceConfig, sql, database string, analyze bool, limit int) (ExplainResult, error) {
	if limit <= 0 || limit > maxTablesPageSize {
		limit = defaultTablesPageSize
	}
	prefix := "EXPLAIN "
	if analyze {
		prefix = "EXPLAIN (ANALYZE, BUFFERS) "
	}
	rows, err := c.queryText(instance, prefix+sql, database, limit)
	if err != nil {
		return ExplainResult{}, err
	}
	return ExplainResult{Plan: rows, Analyze: analyze, Count: len(rows)}, nil
}

// CreateIndex 构造 CREATE [UNIQUE] INDEX ... USING <method> (cols...) 并走 stdin。
//
// database 必须由调用方带进来：索引是库内对象，上一版固定连 defaultDatabase，
// 在 myapp 库建索引会落到 postgres 库上并报 `relation ... does not exist`。
func (c *Client) CreateIndex(instance InstanceConfig, database, schema, table, name string, columns []string, unique bool, method string) error {
	if err := validateSchemaName(schema); err != nil {
		return opErrorf(pluginapi.E_INVALID, "schema 非法: %v", err)
	}
	if IsProtectedSchema(schema) {
		return opErrorf(pluginapi.E_UNAUTHORIZED, "系统 schema 禁止建索引: %s", schema)
	}
	if schema == "" {
		return opErrorf(pluginapi.E_INVALID, "建索引必须显式指定 schema（如 public）")
	}
	database, perrDB := resolveDatabase(database)
	if perrDB != nil {
		return perrDB
	}
	for _, item := range []string{table, name} {
		if err := validateTableName(item); err != nil {
			return opErrorf(pluginapi.E_INVALID, "%v", err)
		}
	}
	if len(columns) == 0 || len(columns) > maxOrderTerms {
		return opErrorf(pluginapi.E_INVALID, "请提供 1..%d 个 columns 列", maxOrderTerms)
	}
	method = strings.ToLower(strings.TrimSpace(method))
	if method == "" {
		method = "btree"
	}
	if _, ok := indexMethods[method]; !ok {
		return opErrorf(pluginapi.E_INVALID, "请选择白名单内的 index method（btree/hash/gin/gist/spgist/brin）: %s", method)
	}
	quoted := make([]string, 0, len(columns))
	for _, col := range columns {
		if err := validateTableName(col); err != nil {
			return opErrorf(pluginapi.E_INVALID, "index column 非法: %v", err)
		}
		quoted = append(quoted, quoteIdentifier(col))
	}
	uniqueSQL := ""
	if unique {
		uniqueSQL = "UNIQUE "
	}
	sql := fmt.Sprintf("CREATE %sINDEX %s ON %s USING %s (%s);\n", uniqueSQL,
		quoteIdentifier(name), qualifyTable(schema, table), method, strings.Join(quoted, ", "))
	_, perr := c.runStdin(instance, database, sql, c.queryTimeout())
	return perr
}

// DropIndex 构造 DROP INDEX schema.name 并走 stdin。
//
// 同样必须连到目标库：DROP INDEX 只解析当前库内的索引。
func (c *Client) DropIndex(instance InstanceConfig, database, schema, name string) error {
	if err := validateSchemaName(schema); err != nil {
		return opErrorf(pluginapi.E_INVALID, "schema 非法: %v", err)
	}
	if IsProtectedSchema(schema) {
		return opErrorf(pluginapi.E_UNAUTHORIZED, "系统 schema 禁止删索引: %s", schema)
	}
	if schema == "" {
		return opErrorf(pluginapi.E_INVALID, "删索引必须显式指定 schema（如 public）")
	}
	if err := validateTableName(name); err != nil {
		return opErrorf(pluginapi.E_INVALID, "%v", err)
	}
	database, perrDB := resolveDatabase(database)
	if perrDB != nil {
		return perrDB
	}
	sql := "DROP INDEX " + quoteIdentifier(schema) + "." + quoteIdentifier(name) + ";\n"
	_, perr := c.runStdin(instance, database, sql, c.queryTimeout())
	return perr
}

// SetSlowlogConfig 设置 log_min_duration_statement（单位毫秒，-1 禁用），随后回读当前值。
func (c *Client) SetSlowlogConfig(instance InstanceConfig, database string, minDurationMS int64) error {
	if minDurationMS < -1 || minDurationMS > 3600000 {
		return opErrorf(pluginapi.E_INVALID, "min_duration_ms 需在 -1 到 3600000 之间")
	}
	database, perrDB := resolveDatabase(database)
	if perrDB != nil {
		return perrDB
	}
	sql := "ALTER DATABASE " + quoteIdentifier(database) + " SET log_min_duration_statement = " +
		strconv.FormatInt(minDurationMS, 10) + ";\n"
	if _, perr := c.runStdin(instance, defaultDatabase, sql, c.queryTimeout()); perr != nil {
		return perr
	}
	_, err := c.firstScalar(instance, database,
		"SELECT current_setting('log_min_duration_statement')")
	return err
}

// decodeCountedRows 解析 tableRows 的 count 窗口列并返回动态行 JSON。
func decodeCountedRows(result QueryResult) ([]json.RawMessage, int64, bool) {
	count := int64(0)
	rows := make([]json.RawMessage, 0, len(result.Rows))
	for _, row := range result.Rows {
		var envelope struct {
			Count int64 `json:"__kore_count"`
		}
		if err := json.Unmarshal(row, &envelope); err == nil && envelope.Count > 0 {
			count = envelope.Count
		}
		// 删除窗口列后再回显给用户，避免内部列名泄漏到前端。
		var object map[string]json.RawMessage
		if err := json.Unmarshal(row, &object); err != nil {
			continue
		}
		delete(object, "__kore_count")
		cleaned, err := json.Marshal(object)
		if err != nil {
			continue
		}
		rows = append(rows, json.RawMessage(cleaned))
	}
	return rows, count, result.Truncated
}
