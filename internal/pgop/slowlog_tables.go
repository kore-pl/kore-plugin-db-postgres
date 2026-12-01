package pgop

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 0.7.0 慢查询增强：slowlogConfig 给前端可读状态与单位，slowlogEntries 用 pg_stat_statements。
// 和 0.3.2 的 slowlog 一样，优先 SQL 视图，不读宿主日志文件，不触碰宿主生产库配置。

const slowlogConfigHint = "数据源 pg_stat_statements + log_min_duration_statement；时间单位：毫秒（ms）；" +
	"-1 表示禁用统计，0 表示记录全部语句；扩展需 CREATE EXTENSION pg_stat_statements 且 " +
	"shared_preload_libraries 预加载后重启实例"

// callSlowlogConfig 查看或设置当前库的 log_min_duration_statement。
func callSlowlogConfig(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p slowlogConfigParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, _, perr := normalizeReadTarget(cfg, p.Instance, p.Database, "")
	if perr != nil {
		return nil, perr
	}
	changed := false
	if p.MinDurationMS != nil {
		// 设置慢查询阈值是对数据库的写操作（ALTER DATABASE），必须先过 system:admin 门控。
		if perr := requireAdmin(cfg); perr != nil {
			return nil, perr
		}
		value := *p.MinDurationMS
		if value < -1 || value > 3600000 {
			return nil, invalid("min_duration_ms 需在 -1 到 3600000 之间")
		}
		if perr := requireDDLConfirm(p.Confirm, p.ConfirmText, "ALTER DATABASE", p.AuditNote); perr != nil {
			return nil, perr
		}
		if err := exec.SetSlowlogConfig(ic, db, value); err != nil {
			return nil, classify(err)
		}
		changed = true
	}
	current, err := exec.Query(ic, "SELECT current_setting('log_min_duration_statement')::text AS setting", db, 1)
	if err != nil {
		return nil, classify(err)
	}
	setting := ""
	if len(current.Rows) > 0 {
		var row struct {
			Setting string `json:"setting"`
		}
		if err := json.Unmarshal(current.Rows[0], &row); err == nil {
			setting = row.Setting
		}
	}
	currentMS := int64(-1)
	if parsed, ok := parseDurationSetting(setting); ok {
		currentMS = parsed
	}
	available := setting != ""
	return encode(SlowLogConfigResult{
		Instance: ic.Name, Database: db, Available: available, Setting: setting,
		Unit: "ms", CurrentMS: currentMS, Changed: changed, Hint: slowlogConfigHint,
		AuditNote: p.AuditNote,
	})
}

// parseDurationSetting 把 current_setting 的文本归一为毫秒。
//
// PostgreSQL 的 log_min_duration_statement 接受带单位的时间量（'2min' / '1h' / '250ms'），
// current_setting 会原样回显用户设置的那段文本，所以不能只 Sscanf 出数字就当毫秒——
// 上一版把 '2min' 解析成 2、'1h' 解析成 1（r194 真机实测），单位被整个丢掉。
// 这里按 PG 的时间单位表逐个换算，未知单位返回 false（由调用方保留 -1 保守值）。
func parseDurationSetting(setting string) (int64, bool) {
	setting = strings.ToLower(strings.TrimSpace(setting))
	if setting == "" {
		return 0, false
	}
	if setting == "-1" || setting == "off" {
		return -1, true
	}
	// 纯数字：PG 的裸数字含义就是毫秒。
	var plain int64
	if n, err := fmt.Sscanf(setting, "%d", &plain); err == nil && n == 1 {
		if _, err := strconv.ParseInt(setting, 10, 64); err == nil {
			return plain, true
		}
	}
	// 数字 + 单位：取最长的数字前缀，再按单位倍数换算。
	i := 0
	for i < len(setting) && (setting[i] == '-' || (setting[i] >= '0' && setting[i] <= '9')) {
		i++
	}
	if i == 0 {
		return 0, false
	}
	value, err := strconv.ParseInt(setting[:i], 10, 64)
	if err != nil {
		return 0, false
	}
	unit := strings.TrimSpace(setting[i:])
	multiplier, ok := durationUnitMS[unit]
	if !ok {
		return 0, false
	}
	return value * multiplier, true
}

// durationUnitMS 是 PostgreSQL 支持的时间单位到毫秒的换算表（见 PG 文档 "Date/Time Input"）。
var durationUnitMS = map[string]int64{
	"us": 0, "usec": 0, "usecs": 0, "microsecond": 0, "microseconds": 0,
	"ms": 1, "msec": 1, "msecs": 1, "millisecond": 1, "milliseconds": 1,
	"s": 1000, "sec": 1000, "secs": 1000, "second": 1000, "seconds": 1000,
	"min": 60000, "mins": 60000, "minute": 60000, "minutes": 60000,
	"h": 3600000, "hr": 3600000, "hrs": 3600000, "hour": 3600000, "hours": 3600000,
	"d": 86400000, "day": 86400000, "days": 86400000,
}

// callSlowlogEntries 用 pg_stat_statements 返回按总耗时倒序的慢查询条目。
func callSlowlogEntries(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p slowlogEntriesParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, _, perr := normalizeReadTarget(cfg, p.Instance, p.Database, "")
	if perr != nil {
		return nil, perr
	}
	minMS := p.MinMS
	if minMS < 0 || minMS > maxSlowLogMS {
		return nil, invalid(fmt.Sprintf("min_ms 需在 0 到 %d 之间", maxSlowLogMS))
	}
	limit := p.Limit
	if limit == 0 {
		limit = defaultSlowLogLimit
	}
	if limit < 1 || limit > maxSlowLogLimit {
		return nil, invalid(fmt.Sprintf("limit 需在 1 到 %d 之间", maxSlowLogLimit))
	}
	sql := "SELECT s.queryid::text AS digest, LEFT(regexp_replace(s.query, '[[:space:]]+', ' ', 'g'), 500) AS query, " +
		"s.calls AS calls, ROUND(s.total_exec_time::numeric, 3) AS total_ms, " +
		"ROUND((s.total_exec_time / GREATEST(s.calls,1))::numeric, 3) AS mean_ms, " +
		"ROUND(s.max_exec_time::numeric, 3) AS max_ms, s.rows::bigint AS rows " +
		"FROM pg_stat_statements s JOIN pg_database d ON d.oid = s.dbid " +
		"WHERE d.datname = " + quoteLiteral(db) + " AND s.total_exec_time >= " + fmt.Sprintf("%d", minMS) +
		" ORDER BY s.total_exec_time DESC LIMIT " + fmt.Sprintf("%d", limit)
	result, err := exec.Query(ic, sql, db, limit)
	if err != nil {
		if isPgStatStatementsUnavailable(err) {
			return encode(SlowLogEntriesResult{
				Instance: ic.Name, Database: db, Available: false, Unit: "ms",
				Entries: []SlowLogEntry{}, Count: 0, Hint: slowUnavailableHint(err),
			})
		}
		return nil, classify(err)
	}
	entries := make([]SlowLogEntry, 0, len(result.Rows))
	for _, row := range result.Rows {
		var item SlowLogEntry
		if err := json.Unmarshal(row, &item); err != nil || item.Digest == "" {
			continue
		}
		entries = append(entries, item)
	}
	return encode(SlowLogEntriesResult{
		Instance: ic.Name, Database: db, Available: true, Unit: "ms",
		Entries: entries, Count: len(entries), Hint: slowlogConfigHint,
	})
}
