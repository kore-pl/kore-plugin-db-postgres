package pgop

import (
	"encoding/json"
	"fmt"
	"strings"
)

// 本文件定义 0.7.0 表操作能力的显式参数/结果 schema。
// 对外结构不使用 any / object / map[string]any：动态行值统一收口为 json.RawMessage，
// 过滤条件用带类型前缀的对象数组表达，由 builder 转成 $n 参数化 SQL。

const (
	defaultTablesPageSize = 100
	maxTablesPageSize     = 500
	defaultRowsPageSize   = 20
	maxRowsPageSize       = 100
	maxWhereConditions    = 20
	maxOrderTerms         = 8
	maxDMLValues          = 100
	maxExplainSQLBytes    = 64 * 1024
	// maxPageNumber 是 page 上限（防止 offset 溢出与无意义的深翻页）。
	maxPageNumber = 100000
)

// protectedSchemas 是禁止一切写操作的系统 schema（比较忽略大小写）。
var protectedSchemas = map[string]struct{}{
	"pg_catalog":         {},
	"information_schema": {},
	"pg_toast":           {},
	"pg_toast_temp_1":    {},
	"pg_temp_1":          {},
	"pg_temp_2":          {},
	"pg_temp_3":          {},
	"pg_temp_4":          {},
	"pg_temp_5":          {},
	"pg_temp_6":          {},
	"pg_temp_7":          {},
	"pg_temp_8":          {},
	"pg_temp_9":          {},
	"pg_temp_10":         {},
	"pg_temp_11":         {},
	"pg_temp_12":         {},
	"pg_temp_13":         {},
	"pg_temp_14":         {},
	"pg_temp_15":         {},
	"pg_temp_16":         {},
	"pg_temp_17":         {},
	"pg_temp_18":         {},
	"pg_temp_19":         {},
	"pg_temp_20":         {},
}

// tablesParams 是 db-postgres.tables 的显式入参形状；schema 省略时查当前 search_path。
type tablesParams struct {
	Instance string `json:"instance"`
	Database string `json:"database"`
	Schema   string `json:"schema"`
}

// TableInfo 是一张表/视图的最小显式元数据。
type TableInfo struct {
	Schema      string `json:"schema"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	SizeBytes   int64  `json:"size_bytes"`
	RowEstimate int64  `json:"row_estimate"`
}

// TablesResult 是 db-postgres.tables 的结果。
type TablesResult struct {
	Instance  string      `json:"instance"`
	Database  string      `json:"database"`
	Schema    string      `json:"schema,omitempty"`
	Tables    []TableInfo `json:"tables"`
	Count     int         `json:"count"`
	Truncated bool        `json:"truncated"`
}

// ColumnInfo 是 describeTable 返回的一列的显式结构。
type ColumnInfo struct {
	Name            string `json:"name"`
	DataType        string `json:"data_type"`
	UDTName         string `json:"udt_name"`
	Nullable        bool   `json:"nullable"`
	Default         string `json:"default"`
	OrdinalPosition int    `json:"ordinal_position"`
}

// ConstraintInfo 是 describeTable 返回的一条约束/主键/外键信息。
type ConstraintInfo struct {
	Name           string `json:"name"`
	Type           string `json:"type"`
	Columns        string `json:"columns"`
	ForeignSchema  string `json:"foreign_schema,omitempty"`
	ForeignTable   string `json:"foreign_table,omitempty"`
	ForeignColumns string `json:"foreign_columns,omitempty"`
}

// DescribeTableResult 是 db-postgres.describeTable 的结果。
type DescribeTableResult struct {
	Instance    string           `json:"instance"`
	Database    string           `json:"database"`
	Schema      string           `json:"schema"`
	Table       string           `json:"table"`
	Columns     []ColumnInfo     `json:"columns"`
	Constraints []ConstraintInfo `json:"constraints"`
}

// tableRowsParams 是 db-postgres.tableRows 的显式入参。
// where/order 是结构化过滤，不接受任意 SQL 片段。
type tableRowsParams struct {
	Instance string           `json:"instance"`
	Database string           `json:"database"`
	Schema   string           `json:"schema"`
	Table    string           `json:"table"`
	Where    []whereCondition `json:"where"`
	Order    []orderTerm      `json:"order"`
	Page     int              `json:"page"`
	PageSize int              `json:"page_size"`
}

// whereCondition 是单个过滤条件：column <op> value（value 走 $n 参数）。
// 支持的 op：=、<>、!=、>、>=、<、<=、LIKE、ILIKE、IS NULL、IS NOT NULL。
type whereCondition struct {
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

// orderTerm 是单个排序项（column 过白名单，direction 限定 ASC/DESC）。
type orderTerm struct {
	Column    string `json:"column"`
	Direction string `json:"direction"`
}

// TableRowsResult 带总 count（同一 psql 调用里用窗口函数返回）与分页元数据。
type TableRowsResult struct {
	Instance  string            `json:"instance"`
	Database  string            `json:"database"`
	Schema    string            `json:"schema"`
	Table     string            `json:"table"`
	Columns   []string          `json:"columns"`
	Rows      []json.RawMessage `json:"rows"`
	Count     int64             `json:"count"`
	Page      int               `json:"page"`
	PageSize  int               `json:"page_size"`
	RowCount  int               `json:"row_count"`
	Truncated bool              `json:"truncated"`
}

// columnValue 是一个具名列值：IsNull=true 时 Value 被忽略并写成 SQL NULL 参数。
// 用显式数组代替 map[string]any，保证 schema 可被前端与协议层静态描述。
type columnValue struct {
	Column string `json:"column"`
	Value  string `json:"value"`
	IsNull bool   `json:"is_null"`
}

// insertRowParams 是 db-postgres.insertRow 的显式入参；values 为具名列值数组。
type insertRowParams struct {
	Instance  string        `json:"instance"`
	Database  string        `json:"database"`
	Schema    string        `json:"schema"`
	Table     string        `json:"table"`
	Values    []columnValue `json:"values"`
	Confirm   bool          `json:"confirm"`
	AuditNote string        `json:"audit_note"`
}

// updateRowParams 是 db-postgres.updateRow 的显式入参。
type updateRowParams struct {
	Instance   string        `json:"instance"`
	Database   string        `json:"database"`
	Schema     string        `json:"schema"`
	Table      string        `json:"table"`
	Values     []columnValue `json:"values"`
	PrimaryKey string        `json:"primary_key"`
	KeyValue   string        `json:"key_value"`
	Confirm    bool          `json:"confirm"`
	AuditNote  string        `json:"audit_note"`
}

// deleteRowParams 是 db-postgres.deleteRow 的显式入参。
type deleteRowParams struct {
	Instance   string `json:"instance"`
	Database   string `json:"database"`
	Schema     string `json:"schema"`
	Table      string `json:"table"`
	PrimaryKey string `json:"primary_key"`
	KeyValue   string `json:"key_value"`
	Confirm    bool   `json:"confirm"`
	AuditNote  string `json:"audit_note"`
}

// RowChangeResult 是三种行级 DML 的共同结果；SQL 不回显，审计信息落审计字段。
type RowChangeResult struct {
	Instance  string `json:"instance"`
	Database  string `json:"database"`
	Schema    string `json:"schema"`
	Table     string `json:"table"`
	Operation string `json:"operation"`
	Affected  int64  `json:"affected"`
	Committed bool   `json:"committed"`
	AuditNote string `json:"audit_note,omitempty"`
}

// indexesParams 是 db-postgres.indexes 的显式入参。
type indexesParams struct {
	Instance string `json:"instance"`
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Table    string `json:"table"`
}

// IndexInfo 是 pg_indexes 的一条显式投影。
type IndexInfo struct {
	Schema     string `json:"schema"`
	Table      string `json:"table"`
	Name       string `json:"name"`
	Unique     bool   `json:"unique"`
	Primary    bool   `json:"primary"`
	Method     string `json:"method"`
	Columns    string `json:"columns"`
	Definition string `json:"definition"`
}

// IndexesResult 是 db-postgres.indexes 的结果。
type IndexesResult struct {
	Instance string      `json:"instance"`
	Database string      `json:"database"`
	Schema   string      `json:"schema"`
	Table    string      `json:"table"`
	Indexes  []IndexInfo `json:"indexes"`
	Count    int         `json:"count"`
}

// createIndexParams 是 db-postgres.createIndex 的显式入参。
type createIndexParams struct {
	Instance    string   `json:"instance"`
	Database    string   `json:"database"`
	Schema      string   `json:"schema"`
	Table       string   `json:"table"`
	Name        string   `json:"name"`
	Columns     []string `json:"columns"`
	Unique      bool     `json:"unique"`
	Method      string   `json:"method"`
	Confirm     bool     `json:"confirm"`
	ConfirmText string   `json:"confirm_text"`
	AuditNote   string   `json:"audit_note"`
}

// dropIndexParams 是 db-postgres.dropIndex 的显式入参。
type dropIndexParams struct {
	Instance    string `json:"instance"`
	Database    string `json:"database"`
	Schema      string `json:"schema"`
	Name        string `json:"name"`
	Confirm     bool   `json:"confirm"`
	ConfirmText string `json:"confirm_text"`
	AuditNote   string `json:"audit_note"`
}

// IndexChangeResult 是索引变更结果。
type IndexChangeResult struct {
	Instance  string `json:"instance"`
	Database  string `json:"database"`
	Schema    string `json:"schema"`
	Name      string `json:"name"`
	Operation string `json:"operation"`
	Executed  bool   `json:"executed"`
	AuditNote string `json:"audit_note,omitempty"`
}

// explainParams 是 db-postgres.explain 的显式入参；只接受 SELECT/EXPLAIN/WITH 前缀。
type explainParams struct {
	Instance string `json:"instance"`
	Database string `json:"database"`
	SQL      string `json:"sql"`
	Analyze  bool   `json:"analyze"`
	Limit    int    `json:"limit"`
}

// ExplainResult 是查询计划结果；plan 为 psql 返回的文本行。
type ExplainResult struct {
	Instance string   `json:"instance"`
	Database string   `json:"database"`
	Plan     []string `json:"plan"`
	Analyze  bool     `json:"analyze"`
	Count    int      `json:"count"`
}

// slowlogConfigParams 是 db-postgres.slowlogConfig 的显式入参。
type slowlogConfigParams struct {
	Instance string `json:"instance"`
	Database string `json:"database"`
	// MinDurationMS 设置 log_min_duration_statement（-1 禁用，0 全记，≥1 毫秒阈值）。
	// 0 值用 Write 指针区分「设置为 0」和「不修改」。
	MinDurationMS *int64 `json:"min_duration_ms"`
	Confirm       bool   `json:"confirm"`
	ConfirmText   string `json:"confirm_text"`
	AuditNote     string `json:"audit_note"`
}

// SlowLogConfigResult 给前端可用状态与单位。
type SlowLogConfigResult struct {
	Instance  string `json:"instance"`
	Database  string `json:"database"`
	Available bool   `json:"available"`
	Setting   string `json:"setting"`
	Unit      string `json:"unit"`
	CurrentMS int64  `json:"current_ms"`
	Changed   bool   `json:"changed"`
	Hint      string `json:"hint"`
	AuditNote string `json:"audit_note,omitempty"`
}

// slowlogEntriesParams 是 db-postgres.slowlogEntries 的显式入参。
type slowlogEntriesParams struct {
	Instance string `json:"instance"`
	Database string `json:"database"`
	MinMS    int    `json:"min_ms"`
	Limit    int    `json:"limit"`
}

// SlowLogEntry 是一条 pg_stat_statements 记录的显式投影。
type SlowLogEntry struct {
	Digest  string  `json:"digest"`
	Query   string  `json:"query"`
	Calls   int64   `json:"calls"`
	TotalMS float64 `json:"total_ms"`
	MeanMS  float64 `json:"mean_ms"`
	MaxMS   float64 `json:"max_ms"`
	Rows    int64   `json:"rows"`
}

// SlowLogEntriesResult 给前端可用状态与单位。
type SlowLogEntriesResult struct {
	Instance  string         `json:"instance"`
	Database  string         `json:"database"`
	Available bool           `json:"available"`
	Unit      string         `json:"unit"`
	Entries   []SlowLogEntry `json:"entries"`
	Count     int            `json:"count"`
	Hint      string         `json:"hint"`
}

// decodeColumnInfo 解析 describeTable 的一列。
//
// psql 在 --csv 模式下把 PostgreSQL boolean 渲染成 t/f 文本，而 ColumnInfo.Nullable
// 是 Go bool，直接 json.Unmarshal 会报 "cannot unmarshal string into Go struct field"。
// 这里显式收 t/f/true/false/1/0，其余视为解析错误而不是静默当成 false。
func decodeColumnInfo(row json.RawMessage) (ColumnInfo, error) {
	var wire struct {
		Name            string `json:"name"`
		DataType        string `json:"data_type"`
		UDTName         string `json:"udt_name"`
		Nullable        string `json:"nullable"`
		Default         string `json:"default"`
		OrdinalPosition int    `json:"ordinal_position"`
	}
	if err := json.Unmarshal(row, &wire); err != nil {
		return ColumnInfo{}, err
	}
	nullable, err := parsePgBool(wire.Nullable)
	if err != nil {
		return ColumnInfo{}, err
	}
	return ColumnInfo{
		Name: wire.Name, DataType: wire.DataType, UDTName: wire.UDTName,
		Nullable: nullable, Default: wire.Default, OrdinalPosition: wire.OrdinalPosition,
	}, nil
}

// parsePgBool 把 psql 的布尔文本归一为 Go bool。
func parsePgBool(text string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "t", "true", "1", "yes", "on":
		return true, nil
	case "f", "false", "0", "no", "off", "":
		return false, nil
	}
	return false, fmt.Errorf("无法识别的布尔值 %q", text)
}
