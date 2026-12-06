package pgop

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件是**数据库软件安装/升级**的只读规划面（D1 安装部署、D4 版本升级）。
//
// 定位：db-postgres 管理的是 PostgreSQL 软件与实例，不是库表内容。安装/升级必须
// 经内核 root-action 的受控形状（ADR-0074）；插件只负责探测发行版、选出目标包、
// 生成可审阅的步骤，并在执行后回读版本。信息不足时返回 E_UNSUPPORTED，不猜、
// 不伪造成功。

// 包管理动作（对外参数 action 的取值）。
const (
	PackageActionPlan      = "plan"
	PackageActionInstall   = "install"
	PackageActionUpgrade   = "upgrade"
	PackageActionUninstall = "uninstall"
)

// 包管理器标识。
const (
	packageManagerApt = "apt"
	packageManagerDNF = "dnf"
)

// root-action id：与 info.json 逐字一致。
const (
	actionAptUpdate  = "pkg-apt-update"
	actionAptInstall = "pkg-apt-install"
	actionAptUpgrade = "pkg-apt-upgrade"
	actionAptRemove  = "pkg-apt-remove"
	actionDNFRefresh = "pkg-dnf-makecache"
	actionDNFInstall = "pkg-dnf-install"
	actionDNFUpgrade = "pkg-dnf-upgrade"
	actionDNFRemove  = "pkg-dnf-remove"
)

// packageParams 是 package.plan / install / upgrade 的入参。
type packageParams struct {
	Package string `json:"package"`
	DryRun  bool   `json:"dry_run"`
}

// packageCandidate 是某个候选包在本机的安装状态。
type packageCandidate struct {
	Package   string `json:"package"`
	Installed bool   `json:"installed"`
	Version   string `json:"version,omitempty"`
}

// PackagePlan 是只读计划：发行版、包管理器、候选包、将执行的步骤与阻断原因。
type PackagePlan struct {
	OSID           string             `json:"os_id"`
	OSVersion      string             `json:"os_version"`
	Manager        string             `json:"package_manager"`
	Supported      bool               `json:"supported"`
	Candidates     []packageCandidate `json:"candidates"`
	Package        string             `json:"package,omitempty"`
	Installed      bool               `json:"installed"`
	CurrentVersion string             `json:"current_version,omitempty"`
	UpdateAction   string             `json:"update_action,omitempty"`
	InstallAction  string             `json:"install_action,omitempty"`
	UpgradeAction  string             `json:"upgrade_action,omitempty"`
	RemoveAction   string             `json:"remove_action,omitempty"`
	Steps          []string           `json:"steps"`
	Warnings       []string           `json:"warnings,omitempty"`
	BlockedReason  string             `json:"blocked_reason,omitempty"`
}

// PackageResult 是 install / upgrade 的执行结果（含回读与是否 verified）。
type PackageResult struct {
	Action        string      `json:"action"`
	Package       string      `json:"package"`
	Manager       string      `json:"package_manager"`
	Plan          PackagePlan `json:"plan"`
	Executed      bool        `json:"executed"`
	ExitCode      int         `json:"exit_code"`
	Stdout        string      `json:"stdout,omitempty"`
	VersionBefore string      `json:"version_before,omitempty"`
	VersionAfter  string      `json:"version_after,omitempty"`
	Verified      bool        `json:"verified"`
	Note          string      `json:"note,omitempty"`
}

// PackageConfig 是包管理探测的注入面（测试用；零值走系统默认）。
type PackageConfig struct {
	// OSReleasePath 是 os-release 路径，缺省 /etc/os-release。
	OSReleasePath string
	// LookPath 是二进制探测函数，缺省 exec.LookPath。
	LookPath func(string) (string, error)
	// Probe 返回某包的版本与是否安装，缺省通过 dpkg-query / rpm 查询。
	Probe func(manager, pkg string) (version string, installed bool, err error)
	// Clusters 返回 PostgreSQL 集群列表，缺省通过 pg_lsclusters 查询。
	Clusters func() ([]PGCluster, error)
}

// callPackagePlan 只读：从不执行写动作。
func callPackagePlan(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	var p packageParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	plan, perr := buildPackagePlan(cfg, p.Package, PackageActionPlan)
	if perr != nil {
		return nil, perr
	}
	return encode(plan)
}

// callPackageInstall 安装软件包；dry_run 只返回计划。
func callPackageInstall(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	return callPackageWrite(raw, cfg, PackageActionInstall)
}

// callPackageUpgrade 仅升级已安装的主版本包；dry_run 只返回计划。
func callPackageUpgrade(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	return callPackageWrite(raw, cfg, PackageActionUpgrade)
}

// callPackageUninstall 卸载已安装的软件包（remove，保留数据目录）；dry_run 只返回计划。
func callPackageUninstall(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	return callPackageWrite(raw, cfg, PackageActionUninstall)
}

// callPackageWrite 是 install / upgrade 的共用执行面。
func callPackageWrite(raw json.RawMessage, cfg Config, action string) (json.RawMessage, *pluginapi.Error) {
	var p packageParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	plan, perr := buildPackagePlan(cfg, p.Package, action)
	if perr != nil {
		return nil, perr
	}
	if p.DryRun {
		return encode(plan)
	}
	if !plan.Supported {
		return nil, unsupported(nonEmpty(plan.BlockedReason, "当前系统不支持包管理安装/升级"))
	}
	if action == PackageActionUpgrade && !plan.Installed {
		return nil, &pluginapi.Error{
			Code:    pluginapi.E_NOTFOUND,
			Message: "未检测到已安装的 PostgreSQL 主版本包，无法升级；请先执行 install",
		}
	}
	if action == PackageActionUninstall && !plan.Installed {
		return nil, &pluginapi.Error{Code: pluginapi.E_NOTFOUND,
			Message: fmt.Sprintf("软件包 %s 未安装，无需卸载", plan.Package)}
	}
	// 安装写账本时以 package.remove 作为回滚；目标已安装会让回滚误删原有软件。
	if action == PackageActionInstall && plan.Installed {
		return nil, invalid("软件包 " + plan.Package + " 已安装；如需升级请使用 upgrade")
	}
	if cfg.RootAction == nil {
		return nil, &pluginapi.Error{
			Code: pluginapi.E_NEED_ROOT,
			Message: fmt.Sprintf("插件未获得 kernel root-action 通道，无法执行 %s；"+
				"请由内核注入 KORE_KERNEL_SOCK / KORE_PLUGIN_TOKEN / KORE_PLUGIN_ID 后重试", plan.Steps[len(plan.Steps)-1]),
		}
	}
	return executePackagePlan(cfg, action, plan)
}

// buildPackagePlan 探测发行版与候选包，并选出本次操作的目标包。
func buildPackagePlan(cfg Config, requested, action string) (PackagePlan, *pluginapi.Error) {
	osID, osVersion, idLike, err := readOSRelease(cfg.Package)
	plan := PackagePlan{OSID: osID, OSVersion: osVersion, Steps: []string{}}
	manager := packageManagerFor(osID, idLike)
	plan.Manager = manager
	if err != nil {
		plan.BlockedReason = "无法读取 /etc/os-release: " + err.Error()
		return plan, nil
	}
	if manager == "" {
		plan.BlockedReason = fmt.Sprintf("无法识别的发行版 %q（仅支持 apt / dnf 系）", osID)
		return plan, nil
	}
	lookPath := cfg.Package.lookPath()
	if _, err := lookPath(managerBinary(manager)); err != nil {
		plan.BlockedReason = fmt.Sprintf("未找到 %s（包管理器不可用）", managerBinary(manager))
		return plan, nil
	}
	plan.Supported = true
	plan.UpdateAction, plan.InstallAction, plan.UpgradeAction, plan.RemoveAction = packageActionIDs(manager)

	probe := cfg.Package.probe()
	for _, candidate := range packageCandidates(manager) {
		version, installed, probeErr := probe(manager, candidate)
		if probeErr != nil {
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("探测软件包 %s 失败：%v", candidate, probeErr))
			continue
		}
		plan.Candidates = append(plan.Candidates, packageCandidate{
			Package: candidate, Installed: installed, Version: version,
		})
	}

	target, perr := selectPackage(plan, requested, action)
	if perr != nil {
		return plan, perr
	}
	plan.Package = target
	for _, candidate := range plan.Candidates {
		if candidate.Package == target {
			plan.Installed = candidate.Installed
			plan.CurrentVersion = candidate.Version
		}
	}
	plan.Steps = packageSteps(manager, action, target)
	return plan, nil
}

// selectPackage 决定目标包：显式指定优先；否则优先已安装的版本化主版本包。
//
// 元包（postgresql / postgresql-server）无法确定主版本：升级时必须拒绝，因为
// 升级元包可能拉起新的大版本，而跨大版本需要 pg_upgradecluster（本插件不做）。
func selectPackage(plan PackagePlan, requested, action string) (string, *pluginapi.Error) {
	requested = strings.TrimSpace(requested)
	major, metaInstalled, perr := installedMajor(plan)
	if perr != nil {
		return "", perr
	}
	if requested != "" {
		if !hasCandidate(plan.Candidates, requested) {
			return "", invalid(fmt.Sprintf("包 %q 不在允许闭集内（可选：%s）",
				requested, candidateNames(plan.Candidates)))
		}
		if action == PackageActionUpgrade && major != "" && requested != major {
			return "", unsupported("仅支持在已安装主版本 " + major +
				" 内升级；跨大版本需要 pg_upgradecluster，本插件不执行")
		}
		if action == PackageActionUpgrade && major == "" && metaInstalled {
			return "", unsupported("检测到 PostgreSQL 元包但没有具体主版本包，无法安全升级；" +
				"跨大版本需要 pg_upgradecluster，本插件不执行")
		}
		return requested, nil
	}
	if major != "" {
		return major, nil
	}
	if action == PackageActionUpgrade {
		if metaInstalled {
			return "", unsupported("检测到 PostgreSQL 元包但没有具体主版本包，无法安全升级；" +
				"跨大版本需要 pg_upgradecluster，本插件不执行")
		}
		return "", nil
	}
	if action == PackageActionInstall {
		return primaryInstallPackage(plan.Manager), nil
	}
	return "", nil
}

// installedMajor 返回唯一已安装的版本化主版本包，以及元包是否安装。
func installedMajor(plan PackagePlan) (major string, metaInstalled bool, perr *pluginapi.Error) {
	majors := make([]string, 0, 1)
	for _, candidate := range plan.Candidates {
		if !candidate.Installed {
			continue
		}
		if isMetaPackage(candidate.Package) {
			metaInstalled = true
			continue
		}
		majors = append(majors, candidate.Package)
	}
	if len(majors) > 1 {
		return "", metaInstalled, invalid("检测到多个 PostgreSQL 主版本同时安装（" +
			strings.Join(majors, ", ") + "），请用 package 显式指定目标")
	}
	if len(majors) == 1 {
		return majors[0], metaInstalled, nil
	}
	return "", metaInstalled, nil
}

// isMetaPackage 报告是否是「指向默认主版本」的元包。
func isMetaPackage(pkg string) bool {
	return pkg == "postgresql" || pkg == "postgresql-server"
}

// readOSRelease 读取 ID / VERSION_ID / ID_LIKE。
func readOSRelease(cfg PackageConfig) (id, version, idLike string, err error) {
	path := strings.TrimSpace(cfg.OSReleasePath)
	if path == "" {
		path = "/etc/os-release"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", "", "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch key {
		case "ID":
			id = value
		case "VERSION_ID":
			version = value
		case "ID_LIKE":
			idLike = value
		}
	}
	if id == "" {
		return "", "", "", fmt.Errorf("缺少 ID 字段")
	}
	return id, version, idLike, nil
}

// packageManagerFor 把发行版映射到包管理器；空串表示不支持。
func packageManagerFor(id, idLike string) string {
	fields := append([]string{strings.ToLower(id)}, strings.Fields(strings.ToLower(idLike))...)
	for _, field := range fields {
		switch field {
		case "debian", "ubuntu", "linuxmint", "raspbian", "kali":
			return packageManagerApt
		case "rhel", "centos", "rocky", "almalinux", "fedora", "openeuler", "anolis", "ol":
			return packageManagerDNF
		}
	}
	return ""
}

// packageCandidates 返回包管理器下允许的 PostgreSQL 软件包闭集（与内核 shape 一致）。
func packageCandidates(manager string) []string {
	if manager == packageManagerDNF {
		return []string{"postgresql-server"}
	}
	candidates := make([]string, 0, 11)
	candidates = append(candidates, "postgresql")
	for major := 10; major <= 19; major++ {
		candidates = append(candidates, fmt.Sprintf("postgresql-%d", major))
	}
	return candidates
}

// primaryInstallPackage 是首次安装的默认包（apt 用元包，dnf 用 postgresql-server）。
func primaryInstallPackage(manager string) string {
	if manager == packageManagerDNF {
		return "postgresql-server"
	}
	return "postgresql"
}

// managerBinary 返回包管理器主命令。
func managerBinary(manager string) string {
	if manager == packageManagerDNF {
		return "dnf"
	}
	return "apt-get"
}

// packageActionIDs 返回该包管理器的四条动作 id。
func packageActionIDs(manager string) (update, install, upgrade, remove string) {
	if manager == packageManagerDNF {
		return actionDNFRefresh, actionDNFInstall, actionDNFUpgrade, actionDNFRemove
	}
	return actionAptUpdate, actionAptInstall, actionAptUpgrade, actionAptRemove
}

// packageSteps 生成面向人的步骤（与 root_actions 的 argv 对应）。
func packageSteps(manager, action, pkg string) []string {
	if action == PackageActionUninstall {
		return []string{removeCommand(manager, pkg)}
	}
	verbs := action
	if action == PackageActionPlan {
		verbs = PackageActionInstall
	}
	return []string{updateCommand(manager), installCommand(manager, verbs, pkg)}
}

// updateCommand / installCommand 只用于展示，不参与执行。
func updateCommand(manager string) string {
	if manager == packageManagerDNF {
		return "dnf makecache"
	}
	return "apt-get update"
}

func installCommand(manager, action, pkg string) string {
	if pkg == "" {
		pkg = "<package>"
	}
	if action == PackageActionUpgrade {
		if manager == packageManagerDNF {
			return "dnf upgrade -y " + pkg
		}
		return "apt-get install -y --only-upgrade --no-install-recommends " + pkg
	}
	if manager == packageManagerDNF {
		return "dnf install -y " + pkg
	}
	return "apt-get install -y --no-install-recommends " + pkg
}

func removeCommand(manager, pkg string) string {
	if pkg == "" {
		pkg = "<package>"
	}
	if manager == packageManagerDNF {
		return "dnf remove -y " + pkg
	}
	return "apt-get remove -y " + pkg
}

func hasCandidate(candidates []packageCandidate, pkg string) bool {
	for _, candidate := range candidates {
		if candidate.Package == pkg {
			return true
		}
	}
	return false
}

// candidateNames 返回候选包摘要（错误提示用）。
func candidateNames(candidates []packageCandidate) string {
	if len(candidates) == 0 {
		return "无"
	}
	names := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		names = append(names, candidate.Package)
	}
	return strings.Join(names, ", ")
}

func nonEmpty(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
