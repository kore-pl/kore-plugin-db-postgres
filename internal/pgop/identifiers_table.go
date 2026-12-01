package pgop

import (
	"errors"
	"regexp"
	"strings"
)

// 表操作标识符与过滤词法防线。
// 所有用户提供的标识符先过白名单，再经 quoteIdentifier 包裹；where/order 不接受任意 SQL。

var tableIdentifierRE = regexp.MustCompile(`^[a-zA-Z0-9_]{1,63}$`)
var schemaRE = regexp.MustCompile(`^[a-zA-Z0-9_]{1,63}$`)

var whereOperators = map[string]string{
	"=": "=", "eq": "=",
	"<>": "<>", "!=": "<>", "ne": "<>",
	">": ">", "gt": ">",
	">=": ">=", "ge": ">=",
	"<": "<", "lt": "<",
	"<=": "<=", "le": "<=",
	"like":        "LIKE",
	"ilike":       "ILIKE",
	"is null":     "IS NULL",
	"is not null": "IS NOT NULL",
}

var indexMethods = map[string]struct{}{
	"btree": {}, "hash": {}, "gin": {}, "gist": {}, "spgist": {}, "brin": {},
}

var orderDirections = map[string]string{
	"": "ASC", "asc": "ASC", "desc": "DESC",
}

// validateSchemaName 校验 schema 标识符：pg_catalog / information_schema / pg_* 不允许写。
func validateSchemaName(schema string) error {
	if schema == "" {
		return nil // 缺省走当前 search_path
	}
	if len(schema) > maxIdentifierBytes || !schemaRE.MatchString(schema) {
		return errors.New("schema 参数只应包含字母、数字与下划线，长度 1-63")
	}
	return nil
}

// validateTableName 校验表/索引名（不含 schema 前缀，前缀单独走 schema 参数）。
func validateTableName(name string) error {
	if name == "" {
		return errors.New("请填写表名或索引名，不能为空")
	}
	if len(name) > maxIdentifierBytes || !tableIdentifierRE.MatchString(name) {
		return errors.New("表名或索引名只应包含字母、数字与下划线，长度 1-63")
	}
	return nil
}

// IsProtectedSchema 判断 schema 是否属于 PostgreSQL 系统命名空间（大小写不敏感）。
func IsProtectedSchema(schema string) bool {
	_, ok := protectedSchemas[strings.ToLower(strings.TrimSpace(schema))]
	return ok || strings.HasPrefix(strings.ToLower(strings.TrimSpace(schema)), "pg_")
}

// normalizeSchemaForWrite 写操作要求显式 schema 且不得落在系统命名空间。
func normalizeSchemaForWrite(schema string) (string, error) {
	schema = strings.TrimSpace(schema)
	if schema == "" {
		return "", errors.New("写操作必须显式指定 schema（如 public），不接受省略或 search_path 隐式解析")
	}
	if err := validateSchemaName(schema); err != nil {
		return "", err
	}
	if IsProtectedSchema(schema) {
		return "", errors.New("schema " + schema + " 属系统命名空间，请勿写入")
	}
	return schema, nil
}

// qualifyTable 返回经过双重防线的 schema.table SQL 片段；两个标识符都已过白名单。
func qualifyTable(schema, table string) string {
	if schema == "" {
		return quoteIdentifier(table)
	}
	return quoteIdentifier(schema) + "." + quoteIdentifier(table)
}

// normalizeWhereCondition 校验并归一化一个过滤条件；返回 SQL 模板片段与是否需要参数。
func normalizeWhereCondition(c whereCondition) (string, bool, error) {
	if err := validateTableName(c.Column); err != nil {
		return "", false, errors.New("where.column 非法: " + err.Error())
	}
	op, ok := whereOperators[strings.ToLower(strings.TrimSpace(c.Op))]
	if !ok {
		return "", false, errors.New("where.op 应在白名单内（=, <>, !=, >, >=, <, <=, LIKE, ILIKE, IS NULL, IS NOT NULL）")
	}
	column := quoteIdentifier(c.Column)
	if op == "IS NULL" || op == "IS NOT NULL" {
		return column + " " + op, false, nil
	}
	if len(c.Value) > maxCellBytes {
		return "", false, errors.New("where.value 请勿超过 8 KiB 上限")
	}
	return column + " " + op + " $", true, nil
}

// normalizeOrderTerm 校验排序项，direction 只接受 asc/desc（缺省 asc）。
func normalizeOrderTerm(t orderTerm) (string, error) {
	if err := validateTableName(t.Column); err != nil {
		return "", errors.New("order.column 非法: " + err.Error())
	}
	dir, ok := orderDirections[strings.ToLower(strings.TrimSpace(t.Direction))]
	if !ok {
		return "", errors.New("order.direction 只应填写 asc 或 desc")
	}
	return quoteIdentifier(t.Column) + " " + dir, nil
}
