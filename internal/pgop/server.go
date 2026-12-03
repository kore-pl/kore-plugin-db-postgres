package pgop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件是**数据库软件/实例生命周期**面：启停、自启、日志。
//
// 定位（2026-12 对标校正）：db-postgres 的核心管理对象是 PostgreSQL 软件与实例，
// 不是库表内容。数据浏览/行编辑仍保留，但属于次级数据工作台，不参与生命周期评分。
//
// 执行边界：插件进程是低权 uid，不能自行 systemctl；写动作经内核 root-action 通道，
// 动作 id 与 info.json 的 systemctl-* 逐字一致，unit 由插件按受控形状追加。
// 执行后必须用 `systemctl is-active` / `is-enabled` 回读，回读不符即报错。

// RootActionFunc 是内核 root-action 通道的调用面（main 在环境变量齐备时注入）。
type RootActionFunc func(actionID string, args []string) (stdout []byte, exitCode int, err error)

// 生命周期动作（对外参数 action 的取值）。
const (
	ServerActionStart   = "start"
	ServerActionStop    = "stop"
	ServerActionRestart = "restart"
	ServerActionReload  = "reload"
	ServerActionEnable  = "enable"
	ServerActionDisable = "disable"
)

// serverActionIDs 把对外动作映射到 info.json 的动作 id。
var serverActionIDs = map[string]string{
	ServerActionStart:   "systemctl-start",
	ServerActionStop:    "systemctl-stop",
	ServerActionRestart: "systemctl-restart",
	ServerActionReload:  "systemctl-reload",
	ServerActionEnable:  "systemctl-enable",
	ServerActionDisable: "systemctl-disable",
}

// defaultUnitCandidates 是未配置 service 时的 systemd 单元候选。
var defaultUnitCandidates = []string{"postgresql", "postgres"}

// unitNamePattern 是 systemd 单元名允许的字符集（不含 .service 后缀）。
var unitNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.@-]{0,127}$`)

// reservedUnitPrefixes 是本地拒绝前缀；内核另有受保护单元清单，二者都不放行。
var reservedUnitPrefixes = []string{"kore", "ssh", "systemd-", "dbus"}

// reservedUnits 是本地明确拒绝的单元名。
var reservedUnits = map[string]struct{}{
	"network":    {},
	"networking": {},
	"remote-fs":  {},
}

// ChannelError 是内核 root-action 通道返回的结构化错误（保留协议错误码）。
type ChannelError struct {
	Code    string
	Message string
}

// Error 实现 error。
func (e *ChannelError) Error() string { return e.Code + ": " + e.Message }

// serverControlParams 是 server.* 启停方法的入参。
type serverControlParams struct {
	Instance string `json:"instance"`
	Action   string `json:"action"`
}

// ServerControlResult 是 server.* 启停方法的结果。
type ServerControlResult struct {
	Instance string `json:"instance"`
	Action   string `json:"action"`
	Unit     string `json:"unit"`
	Executed bool   `json:"executed"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout,omitempty"`
	ReadBack string `json:"read_back"`
	Verified bool   `json:"verified"`
	Error    string `json:"error,omitempty"`
}

// serverLogsParams 是 server.logs 的入参。
type serverLogsParams struct {
	Instance string `json:"instance"`
	Lines    int    `json:"lines"`
}

// ServerLogsResult 是 server.logs 的结果。
type ServerLogsResult struct {
	Instance string `json:"instance"`
	Unit     string `json:"unit"`
	Lines    int    `json:"lines"`
	Content  string `json:"content"`
}

// logs 条数上限（避免一次拉爆 journal）。
const (
	defaultLogLines = 200
	maxLogLines     = 1000
)

// callServerControl 执行实例启停/自启动作，并回读 systemd 状态。
func callServerControl(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	var p serverControlParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	action := strings.ToLower(strings.TrimSpace(p.Action))
	actionID, ok := serverActionIDs[action]
	if !ok {
		return nil, invalid(fmt.Sprintf("未知 action %q（允许：start / stop / restart / reload / enable / disable）", p.Action))
	}
	instance, perr := findInstance(cfg, p.Instance)
	if perr != nil {
		return nil, perr
	}
	unit, perr := resolveUnit(cfg, instance)
	if perr != nil {
		return nil, perr
	}
	if cfg.RootAction == nil {
		return nil, &pluginapi.Error{
			Code: pluginapi.E_NEED_ROOT,
			Message: fmt.Sprintf("插件未获得内核 root-action 通道，无法执行 systemctl %s %s；"+
				"请由内核注入 KORE_KERNEL_SOCK / KORE_PLUGIN_TOKEN / KORE_PLUGIN_ID 后重试，"+
				"或以 root 手工执行 `systemctl %s %s`", action, unit, action, unit),
		}
	}
	result := ServerControlResult{Instance: instance.Name, Action: action, Unit: unit}
	stdout, exitCode, err := cfg.RootAction(actionID, []string{unit})
	result.ExitCode = exitCode
	result.Stdout = truncateText(string(stdout), 2048)
	if err != nil {
		result.Error = err.Error()
		var channelErr *ChannelError
		if errors.As(err, &channelErr) && strings.HasPrefix(channelErr.Code, "E_") {
			return nil, &pluginapi.Error{Code: channelErr.Code, Message: channelErr.Message}
		}
		return nil, upstream("执行 systemctl " + action + " " + unit + " 失败: " + err.Error())
	}
	if exitCode != 0 {
		result.Error = fmt.Sprintf("systemctl 退出码 %d", exitCode)
		return nil, upstream("执行 systemctl " + action + " " + unit + " 失败: 退出码 " +
			strconv.Itoa(exitCode) + "；请检查该单元是否支持 " + action)
	}
	result.Executed = true

	readBack, rbErr := readBackState(cfg, unit, action)
	result.ReadBack = readBack
	if rbErr != nil {
		result.Error = rbErr.Error()
		return nil, upstream("已执行 systemctl " + action + " " + unit + "，但回读失败: " + rbErr.Error())
	}
	if !stateMatches(action, readBack) {
		result.Error = "回读状态与期望不符"
		return nil, upstream("已执行 systemctl " + action + " " + unit + "，但回读为 " + readBack +
			"（期望 " + expectedState(action) + "）；不把「命令退出 0」当作已生效")
	}
	result.Verified = true
	return encode(result)
}

// callServerLogs 读取单元日志（journalctl，只读）。
func callServerLogs(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	var p serverLogsParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	instance, perr := findInstance(cfg, p.Instance)
	if perr != nil {
		return nil, perr
	}
	unit, perr := resolveUnit(cfg, instance)
	if perr != nil {
		return nil, perr
	}
	lines := p.Lines
	if lines <= 0 {
		lines = defaultLogLines
	}
	if lines > maxLogLines {
		lines = maxLogLines
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(lines),
		"--no-pager", "-o", "short-iso")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, upstream("读取 " + unit + " 日志超时")
		}
		return nil, upstream("读取 " + unit + " 日志失败: " + err.Error() +
			"（非 root 且不在 systemd-journal 组时可能被拒绝）")
	}
	return encode(ServerLogsResult{
		Instance: instance.Name, Unit: unit, Lines: lines,
		Content: truncateText(string(out), 64*1024),
	})
}

// resolveUnit 解析实例对应的 systemd 单元：显式配置优先，否则按候选探测。
func resolveUnit(cfg Config, instance InstanceConfig) (string, *pluginapi.Error) {
	if strings.TrimSpace(instance.SystemdUnit) != "" {
		return validateUnit(instance.SystemdUnit)
	}
	candidates := cfg.UnitCandidates
	if len(candidates) == 0 {
		candidates = defaultUnitCandidates
	}
	installed, listErr := listInstalledUnits(cfg)
	for _, candidate := range candidates {
		if _, ok := installed[candidate]; ok {
			return validateUnit(candidate)
		}
	}
	// PostgreSQL 常见版本化/集群单元（postgresql-16、postgresql@16-main）：
	// 取字典序最小的已安装候选，保证结果稳定。
	versioned := make([]string, 0, 4)
	for name := range installed {
		if strings.HasPrefix(name, "postgresql-") || strings.HasPrefix(name, "postgresql@") {
			versioned = append(versioned, name)
		}
	}
	sort.Strings(versioned)
	if len(versioned) > 0 {
		return validateUnit(versioned[0])
	}
	if listErr != nil {
		return "", &pluginapi.Error{
			Code: pluginapi.E_UPSTREAM,
			Message: "无法列出 systemd 单元，且实例未显式配置 service: " + listErr.Error() +
				"；请设置 KORE_PG_SERVICE=<单元名> 或在实例配置里写 service 字段",
		}
	}
	return "", &pluginapi.Error{
		Code: pluginapi.E_NOTFOUND,
		Message: fmt.Sprintf("未找到已安装的 PostgreSQL 单元（候选：%s）；请设置 KORE_PG_SERVICE=<单元名> 指认实际单元",
			strings.Join(candidates, ", ")),
	}
}

// validateUnit 校验并归一 systemd 单元名（去掉 .service 后缀）。
func validateUnit(unit string) (string, *pluginapi.Error) {
	normalized := strings.TrimSpace(unit)
	normalized = strings.TrimSuffix(normalized, ".service")
	if !unitNamePattern.MatchString(normalized) {
		return "", invalid(fmt.Sprintf("systemd 单元名 %q 非法", unit))
	}
	lower := strings.ToLower(normalized)
	for _, prefix := range reservedUnitPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return "", invalid(fmt.Sprintf("拒绝操作受保护单元 %q（前缀 %s）", normalized, prefix))
		}
	}
	if _, ok := reservedUnits[lower]; ok {
		return "", invalid(fmt.Sprintf("拒绝操作受保护单元 %q", normalized))
	}
	return normalized, nil
}

// listInstalledUnits 列出已安装的 service 单元（去掉 .service 后缀）。
func listInstalledUnits(cfg Config) (map[string]struct{}, error) {
	bin := cfg.SystemctlBin
	if bin == "" {
		bin = "systemctl"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "list-unit-files", "--type=service",
		"--no-legend", "--no-pager")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%v %s", err, strings.TrimSpace(stderr.String()))
	}
	units := make(map[string]struct{})
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimSuffix(fields[0], ".service")
		units[name] = struct{}{}
	}
	return units, nil
}

// readBackState 回读 systemd 状态：自启用 is-enabled，其余用 is-active。
func readBackState(cfg Config, unit, action string) (string, error) {
	bin := cfg.SystemctlBin
	if bin == "" {
		bin = "systemctl"
	}
	verb := "is-active"
	if action == ServerActionEnable || action == ServerActionDisable {
		verb = "is-enabled"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, verb, unit)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	text := strings.TrimSpace(string(out))
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && text != "" {
			return text, nil
		}
		if ctx.Err() == context.DeadlineExceeded {
			return text, fmt.Errorf("systemctl %s %s 超时", verb, unit)
		}
		return text, fmt.Errorf("systemctl %s %s: %v %s", verb, unit, err, strings.TrimSpace(stderr.String()))
	}
	return text, nil
}

// expectedState 返回动作的期望回读状态。
func expectedState(action string) string {
	switch action {
	case ServerActionEnable:
		return "enabled"
	case ServerActionDisable:
		return "disabled"
	case ServerActionStop:
		return "inactive"
	default:
		return "active"
	}
}

// stateMatches 判断回读状态是否满足动作期望。
func stateMatches(action, state string) bool {
	if action == ServerActionStop {
		return state == "inactive" || state == "failed"
	}
	return state == expectedState(action)
}

// truncateText 截断过长输出，避免响应膨胀（保留头部，够定位即可）。
func truncateText(text string, limit int) string {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) <= limit {
		return trimmed
	}
	return trimmed[:limit] + "…（已截断）"
}
