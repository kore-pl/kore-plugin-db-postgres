package pgop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// Call 执行一个 db-postgres 方法：先校验方法名与参数，再调用执行面并结构化结果。
// exec 为 nil 时使用基于本机 psql（或 docker exec psql）的 Client。
func Call(method string, params json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	verb, ok := businessVerb(method)
	if !ok {
		return nil, errNotFound(method)
	}
	if cfg.Err != nil {
		return nil, invalid("PostgreSQL 实例配置非法: " + cfg.Err.Error())
	}
	if exec == nil {
		exec = NewClient(cfg)
	}
	switch verb {
	case "server.start", "server.stop", "server.restart", "server.reload",
		"server.enable", "server.disable":
		return callServerControl(params, cfg)
	case "server.logs":
		return callServerLogs(params, cfg)
	case "package.plan":
		return callPackagePlan(params, cfg)
	case "package.install":
		return callPackageInstall(params, cfg)
	case "package.upgrade":
		return callPackageUpgrade(params, cfg)
	case "package.uninstall":
		return callPackageUninstall(params, cfg)
	case "cluster.upgradePlan":
		return callClusterUpgradePlan(params, cfg)
	case "cluster.upgrade":
		return callClusterUpgrade(params, cfg)
	case "instances":
		return callInstances(params, cfg, exec)
	case "databases":
		return callDatabases(params, cfg, exec)
	case "query":
		return callQuery(params, cfg, exec)
	case "exec":
		return callExec(params, cfg, exec)
	case "status":
		return callStatus(params, cfg, exec)
	case "slowlog":
		return callSlowlog(params, cfg, exec)
	case "createDatabase":
		return callCreateDatabase(params, cfg, exec)
	case "dropDatabase":
		return callDropDatabase(params, cfg, exec)
	case "createUser":
		return callCreateUser(params, cfg, exec)
	case "dropUser":
		return callDropUser(params, cfg, exec)
	case "grant":
		return callGrant(params, cfg, exec)
	case "changePassword":
		return callChangePassword(params, cfg, exec)
	case "backup":
		return callBackup(params, cfg, exec)
	case "restore":
		return callRestore(params, cfg, exec)
	case "backupList":
		return callBackupList(params, cfg)
	case "backupDelete":
		return callBackupDelete(params, cfg)
	case "backupDownload":
		return callBackupDownload(params, cfg)
	case "tables":
		return callTables(params, cfg, exec)
	case "tableRows":
		return callTableRows(params, cfg, exec)
	case "insertRow":
		return callInsertRow(params, cfg, exec)
	case "updateRow":
		return callUpdateRow(params, cfg, exec)
	case "deleteRow":
		return callDeleteRow(params, cfg, exec)
	case "describeTable":
		return callDescribeTable(params, cfg, exec)
	case "indexes":
		return callIndexes(params, cfg, exec)
	case "createIndex":
		return callCreateIndex(params, cfg, exec)
	case "dropIndex":
		return callDropIndex(params, cfg, exec)
	case "explain":
		return callExplain(params, cfg, exec)
	case "slowlogConfig":
		return callSlowlogConfig(params, cfg, exec)
	case "slowlogEntries":
		return callSlowlogEntries(params, cfg, exec)
	}
	return nil, errNotFound(method)
}

// methodPrefix 是方法名的插件域前缀：协议要求 `<plugin-id>.<action>`（PLUGIN-PROTOCOL §7.2）。
const methodPrefix = "db-postgres."

// businessVerb 把 db-postgres.<verb> 归一为动词名；域不是本插件 id 的一律拒绝。
func businessVerb(method string) (string, bool) {
	verb, ok := strings.CutPrefix(method, methodPrefix)
	if !ok {
		return "", false
	}
	switch verb {
	case "instances", "databases", "query", "exec", "status", "slowlog",
		"createDatabase", "dropDatabase", "createUser", "dropUser", "grant", "changePassword",
		"backup", "restore", "backupList", "backupDelete", "backupDownload",
		"tables", "tableRows", "insertRow", "updateRow", "deleteRow", "describeTable",
		"indexes", "createIndex", "dropIndex", "explain", "slowlogConfig", "slowlogEntries",
		"server.start", "server.stop", "server.restart", "server.reload",
		"server.enable", "server.disable", "server.logs",
		"package.plan", "package.install", "package.upgrade", "package.uninstall",
		"cluster.upgradePlan", "cluster.upgrade":
		return verb, true
	}
	return "", false
}

// findInstance 按名字取实例配置；名字非法返回 E_INVALID，未配置返回 E_NOTFOUND。
func findInstance(cfg Config, name string) (InstanceConfig, *pluginapi.Error) {
	if name == "" {
		return InstanceConfig{}, invalid("请填写必填参数 instance（要操作的数据库连接名称）")
	}
	if err := validateInstanceName(name); err != nil {
		return InstanceConfig{}, invalid(err.Error())
	}
	for _, instance := range cfg.Instances {
		if instance.Name == name {
			return instance, nil
		}
	}
	return InstanceConfig{}, &pluginapi.Error{
		Code:    pluginapi.E_NOTFOUND,
		Message: fmt.Sprintf("未配置实例 %q（已配置: %s）", name, configuredNames(cfg)),
	}
}

// resolveDatabase 校验可选的 database 入参（目标业务库）：空串回落维护库 postgres，
// 非空必须过 ValidateDatabaseName 白名单（字母/数字/下划线 1..63），非法返回 E_INVALID。
// psql 的 -d 直接吃这个名字，绝不接受引号 / 分号 / 空白 / 选项前缀，防 argv 与 SQL 注入。
//
// metadata 方法（instances/databases/status/slowlog）不接这个参数：它们查的是
// pg_database / pg_stat_* 等实例级视图，连接哪个库结果都一样，走维护库即可；
// 只有用户 SQL（query/exec）需要按库切换。
func resolveDatabase(name string) (string, *pluginapi.Error) {
	database := strings.TrimSpace(name)
	if database == "" {
		return defaultDatabase, nil
	}
	if err := ValidateDatabaseName(database); err != nil {
		return "", invalid("database 需要是合法的库名（字母、数字、下划线，1-63 位）：" + err.Error())
	}
	return database, nil
}

// resolveInstance 按名字取实例；名字为空时优先 default，其次唯一实例，
// 多于一个时要求显式指定。与 db-mysql 的 resolveInstance 同口径：
// 备份/恢复这类「目录级」操作允许省略 instance（页面始终会带上当前选中的连接）。
func resolveInstance(cfg Config, name string) (InstanceConfig, *pluginapi.Error) {
	if name != "" {
		return findInstance(cfg, name)
	}
	if len(cfg.Instances) == 0 {
		return InstanceConfig{}, invalid("未配置 PostgreSQL 实例：请先在设置里填写数据库地址并按需保存")
	}
	for _, instance := range cfg.Instances {
		if instance.Name == DefaultInstanceName {
			return instance, nil
		}
	}
	if len(cfg.Instances) == 1 {
		return cfg.Instances[0], nil
	}
	return InstanceConfig{}, invalid("存在多个实例，请用 instance 指定目标实例")
}

// configuredNames 返回已配置实例名摘要，用于 E_NOTFOUND 提示（不含主机/密码）。
func configuredNames(cfg Config) string {
	if len(cfg.Instances) == 0 {
		return "无（请先在设置里填写数据库地址并按需保存）"
	}
	names := make([]string, 0, len(cfg.Instances))
	for i, instance := range cfg.Instances {
		if i == 10 {
			names = append(names, "…")
			break
		}
		names = append(names, instance.Name)
	}
	return strings.Join(names, ", ")
}

// classify 把执行面错误映射为协议错误码：四类故障各有对应，其余走 OpError / E_INTERNAL。
//
// 类型化 nil 防线：Go 的 error 接口若装了 (*OpError)(nil)，err != nil 为真但底层
// 指针为 nil；调用 err.Error() 或解引用 errors.As 的结果都会 SIGSEGV（r20-e2e 真机抓到）。
// 入口用 reflect 挡掉所有「指针型类型化 nil」——不针对单一错误类型打补丁；
// 每个 errors.As 命中后再确认目标指针非 nil。
func classify(err error) *pluginapi.Error {
	if err == nil || isNilError(err) {
		return nil
	}
	var opErr *OpError
	if errors.As(err, &opErr) && opErr != nil {
		return &pluginapi.Error{Code: opErr.Code, Message: opErr.Message}
	}
	var faultErr *FaultError
	if errors.As(err, &faultErr) && faultErr != nil {
		switch faultErr.Kind {
		case FaultKill:
			return upstream("进程被信号 9 终止: " + faultErr.Message)
		case FaultTimeout:
			return upstream("调用超时: " + faultErr.Message)
		case FaultDisk:
			return internalErr("磁盘满: " + faultErr.Message)
		case FaultCgroup:
			return unsupported("cgroup 限额触发: " + faultErr.Message)
		}
	}
	return internalErr("执行面失败: " + err.Error())
}

func invalid(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_INVALID, Message: msg}
}

func errNotFound(method string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_NOTFOUND, Message: "未知方法: " + method}
}

func upstream(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_UPSTREAM, Message: msg}
}

func internalErr(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_INTERNAL, Message: msg}
}

func unsupported(msg string) *pluginapi.Error {
	return &pluginapi.Error{Code: pluginapi.E_UNSUPPORTED, Message: msg}
}

// decodeParams 校验 params 是 JSON 对象并反序列化到目标形状。
func decodeParams(raw json.RawMessage, target any) *pluginapi.Error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return invalid("请传入参数对象 params（不能为空或 null）")
	}
	if trimmed[0] != '{' {
		return invalid("params 需要是 JSON 对象，请传 {...} 格式")
	}
	if err := json.Unmarshal(trimmed, target); err != nil {
		return invalid("params 解析失败，请检查 JSON 格式: " + err.Error())
	}
	return nil
}

// encode 把结果编码为 json.RawMessage；序列化失败归 E_INTERNAL。
func encode(v any) (json.RawMessage, *pluginapi.Error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, internalErr("序列化结果失败: " + err.Error())
	}
	return data, nil
}
