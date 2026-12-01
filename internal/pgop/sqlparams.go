package pgop

import (
	"encoding/json"
	"fmt"
	"strings"
)

// boundSQL 是一条参数化 SQL 与其按顺序排列的 $n 参数。
// 用于 tableRows / insertRow / updateRow / deleteRow：所有字面量走 $n，psql 由 PREPARE/EXECUTE 绑定。
type boundSQL struct {
	SQL    string
	Params []string
}

// appendParam 追加一个参数并返回 "$n" 占位符。
func (b *boundSQL) appendParam(value string) string {
	b.Params = append(b.Params, value)
	return fmt.Sprintf("$%d", len(b.Params))
}

// prepareExecuteSQL 把参数化 SQL 包进 PREPARE/EXECUTE 事务：
//
//	BEGIN; PREPARE kore_stmt AS <sql>; EXECUTE kore_stmt(...); DEALLOCATE kore_stmt; COMMIT;
//
// 参数统一用 quoteLiteral 转成 SQL 字面量，但只在 PREPARE 之后作为 EXECUTE 的实参传入，
// 不进入 SQL 结构（即使用户值含引号/分号也只改变数据，不改变语句形状）。
func prepareExecuteSQL(b boundSQL) string {
	var out strings.Builder
	out.WriteString("BEGIN;\n")
	out.WriteString("PREPARE kore_stmt AS " + b.SQL + ";\n")
	out.WriteString(executeStmt(b.Params) + ";\n")
	out.WriteString("DEALLOCATE kore_stmt;\n")
	out.WriteString("COMMIT;\n")
	return out.String()
}

// executeStmt 构造 EXECUTE 语句。
//
// 零参数时**不能**写 `EXECUTE kore_stmt()`——PostgreSQL 的语法是 `EXECUTE name` 或
// `EXECUTE name (params)`，空括号是 syntax error（r194 真机用 all-is_null INSERT 抓到）。
func executeStmt(params []string) string {
	if len(params) == 0 {
		return "EXECUTE kore_stmt"
	}
	quoted := make([]string, 0, len(params))
	for _, value := range params {
		quoted = append(quoted, quoteLiteral(value))
	}
	return "EXECUTE kore_stmt(" + strings.Join(quoted, ", ") + ")"
}

// buildAffectedSQL 把一条 DML 包成「返回受影响行数」的 CTE。
//
// 为什么必须这么做：psql 在 --csv 模式下对没有 RETURNING 的 INSERT/UPDATE/DELETE
// 不产生任何输出行（只有 command tag，而 --quiet + CSV 把它也吞了），所以
// `result.RowCount` 恒为 0——上一版把 affected 报成 0 是错的口径。
// 用 `WITH __kore_dml AS (<dml> RETURNING 1) SELECT count(*)::bigint AS affected FROM __kore_dml`
// 精确拿到行数，且不改变语句语义（CTE 里的 DML 仍是一次性执行）。
func buildAffectedSQL(dml string) boundSQL {
	return boundSQL{SQL: "WITH __kore_dml AS (" + dml + " RETURNING 1) SELECT count(*)::bigint AS affected FROM __kore_dml"}
}

// decodeAffected 从 CTE 计数结果里取 affected；缺失时返回 0 而不是臆造。
func decodeAffected(result QueryResult) int64 {
	for _, row := range result.Rows {
		var envelope struct {
			Affected int64 `json:"affected"`
		}
		if err := json.Unmarshal(row, &envelope); err == nil {
			return envelope.Affected
		}
	}
	return 0
}

// buildTableRowsSQL 构造带 count 的分页查询。
//
// count 必须统计**全部命中行**，不能只统计当页：窗口函数在 inner 查询里算（inner 不带 LIMIT），
// 外层再排序 + LIMIT/OFFSET。若把 count(*) OVER() 放在带 LIMIT 的查询外层，只会数到当页行数。
//
// 参数顺序：先 where 的各 $n，再 LIMIT/OFFSET；两者共用同一个 EXECUTE 实参列表。
func buildTableRowsSQL(schema, table string, where []whereCondition, order []orderTerm, page, pageSize int) (boundSQL, error) {
	q := qualifyTable(schema, table)
	b := boundSQL{}
	parts := make([]string, 0, len(where))
	for _, c := range where {
		fragment, needsParam, err := normalizeWhereCondition(c)
		if err != nil {
			return boundSQL{}, err
		}
		if needsParam {
			fragment = strings.Replace(fragment, "$", b.appendParam(c.Value), 1)
		}
		parts = append(parts, fragment)
	}
	inner := "SELECT *, count(*) OVER() AS __kore_count FROM " + q
	if len(parts) > 0 {
		inner += " WHERE " + strings.Join(parts, " AND ")
	}
	outer := "SELECT * FROM (" + inner + ") AS __kore_rows"
	if len(order) > 0 {
		terms := make([]string, 0, len(order))
		for _, t := range order {
			term, err := normalizeOrderTerm(t)
			if err != nil {
				return boundSQL{}, err
			}
			terms = append(terms, term)
		}
		outer += " ORDER BY " + strings.Join(terms, ", ")
	}
	outer += " LIMIT " + b.appendParam(fmt.Sprintf("%d", pageSize))
	outer += " OFFSET " + b.appendParam(fmt.Sprintf("%d", (page-1)*pageSize))
	b.SQL = outer
	return b, nil
}

// normalizeColumnValues 校验具名列值：列名白名单、数量上限、重复列拒绝。
func normalizeColumnValues(values []columnValue) error {
	if len(values) == 0 {
		return fmt.Errorf("请提供至少 1 列 values")
	}
	if len(values) > maxDMLValues {
		return fmt.Errorf("请减少 values 列数，最多 %d 列", maxDMLValues)
	}
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if err := validateTableName(v.Column); err != nil {
			return fmt.Errorf("values.column 非法: %w", err)
		}
		if _, dup := seen[v.Column]; dup {
			return fmt.Errorf("请去掉重复的 values 列 %q", v.Column)
		}
		seen[v.Column] = struct{}{}
	}
	return nil
}

// buildInsertSQL 构造 INSERT INTO schema.table (cols...) VALUES ($1,$2,...) 参数化 SQL。
func buildInsertSQL(schema, table string, values []columnValue) (boundSQL, error) {
	if err := normalizeColumnValues(values); err != nil {
		return boundSQL{}, err
	}
	cols := make([]string, 0, len(values))
	placeholders := make([]string, 0, len(values))
	b := boundSQL{}
	for _, v := range values {
		cols = append(cols, quoteIdentifier(v.Column))
		if v.IsNull {
			placeholders = append(placeholders, "NULL")
			continue
		}
		placeholders = append(placeholders, b.appendParam(v.Value))
	}
	b.SQL = "INSERT INTO " + qualifyTable(schema, table) + " (" + strings.Join(cols, ", ") +
		") VALUES (" + strings.Join(placeholders, ", ") + ")"
	return b, nil
}

// buildUpdateSQL 构造 UPDATE ... SET col=$n WHERE pk=$n 参数化 SQL。
func buildUpdateSQL(schema, table string, values []columnValue, primaryKey, keyValue string) (boundSQL, error) {
	if err := normalizeColumnValues(values); err != nil {
		return boundSQL{}, err
	}
	if err := validateTableName(primaryKey); err != nil {
		return boundSQL{}, fmt.Errorf("primary_key 非法: %w", err)
	}
	b := boundSQL{}
	sets := make([]string, 0, len(values))
	for _, v := range values {
		set := quoteIdentifier(v.Column) + " = "
		if v.IsNull {
			set += "NULL"
		} else {
			set += b.appendParam(v.Value)
		}
		sets = append(sets, set)
	}
	where := quoteIdentifier(primaryKey) + " = " + b.appendParam(keyValue)
	b.SQL = "UPDATE " + qualifyTable(schema, table) + " SET " + strings.Join(sets, ", ") + " WHERE " + where
	return b, nil
}

// buildDeleteSQL 构造 DELETE FROM ... WHERE pk=$n 参数化 SQL。
func buildDeleteSQL(schema, table, primaryKey, keyValue string) (boundSQL, error) {
	if err := validateTableName(primaryKey); err != nil {
		return boundSQL{}, fmt.Errorf("primary_key 非法: %w", err)
	}
	b := boundSQL{}
	where := quoteIdentifier(primaryKey) + " = " + b.appendParam(keyValue)
	b.SQL = "DELETE FROM " + qualifyTable(schema, table) + " WHERE " + where
	return b, nil
}
