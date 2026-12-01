package pgop

import (
	"encoding/json"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// callExplain 只接受只读 SELECT / EXPLAIN / WITH 前缀；ANALYZE 只允许 SELECT/WITH 内层。
// 复用 ValidateReadOnlySQL 的写关键字/副作用函数/多语句防线，避免 EXPLAIN ANALYZE 执行写语句。
func callExplain(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p explainParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, _, perr := normalizeReadTarget(cfg, p.Instance, p.Database, "")
	if perr != nil {
		return nil, perr
	}
	sql := strings.TrimSpace(p.SQL)
	if sql == "" {
		return nil, invalid("请填写必填参数 sql（要分析的 SQL）")
	}
	if len(sql) > maxExplainSQLBytes {
		return nil, invalid("SQL 超过 64 KiB，请缩短后再试")
	}
	leading := firstKeyword(sql)
	if _, ok := readOnlyLeadingKeywords[leading]; !ok {
		return nil, invalid("请让 explain 的 sql 以 SELECT / EXPLAIN / WITH 开头")
	}
	if perr := ValidateReadOnlySQL(sql); perr != nil {
		return nil, perr
	}
	if p.Analyze {
		inner := sql
		if leading == "EXPLAIN" {
			inner = strings.TrimSpace(stripExplainPrefix(sql[len(leading):]))
			if ik := firstKeyword(inner); ik != "SELECT" && ik != "WITH" {
				return nil, invalid("explain analyze 请只用于 SELECT / WITH 内层语句")
			}
		}
		if firstKeyword(inner) == "SELECT" && selectIntoRE.MatchString(strings.ToUpper(inner)) {
			return nil, invalid("explain analyze 请勿传入 SELECT INTO 语句")
		}
	}
	limit := p.Limit
	if limit < 1 || limit > maxTablesPageSize {
		limit = defaultTablesPageSize
	}
	result, err := exec.Explain(ic, sql, db, p.Analyze, limit)
	if err != nil {
		return nil, classify(err)
	}
	result.Instance = ic.Name
	result.Database = db
	return encode(result)
}
