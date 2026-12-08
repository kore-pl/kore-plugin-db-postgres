package pgop

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件是 PostgreSQL **跨大版本升级**（D4 版本升级）的规划面。
//
// 走 Debian/Ubuntu 的 postgresql-common：pg_upgradecluster 迁移集群，pg_dropcluster
// 清理失败的目标集群，pg_ctlcluster 重启旧集群。RHEL 系没有这些工具，返回
// E_UNSUPPORTED，不伪造路径。所有执行经内核 root-action 的强形状（ADR-0074 §5）。

// pgMajorPattern 与内核 shapePGMajor 同口径（10–19）。
var pgMajorPattern = regexp.MustCompile(`^1[0-9]$`)

// pgClusterPattern 与内核 shapePGCluster 同口径。
var pgClusterPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// root-action id：与 info.json 逐字一致。
const (
	actionPGUpgrade = "pg-upgradecluster"
	actionPGDrop    = "pg-dropcluster"
	actionPGCtl     = "pg-ctlcluster"
)

// PGCluster 是 pg_lsclusters 的一行。
type PGCluster struct {
	Version string `json:"version"`
	Name    string `json:"name"`
	Port    string `json:"port,omitempty"`
	Status  string `json:"status"`
	DataDir string `json:"data_dir,omitempty"`
}

// clusterParams 是 cluster.upgradePlan / upgrade 的入参。
type clusterParams struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Cluster     string `json:"cluster"`
	DryRun      bool   `json:"dry_run"`
	ResetTarget bool   `json:"reset_target"`
}

// ClusterUpgradePlan 是只读计划：版本、前置检查结果与步骤。
type ClusterUpgradePlan struct {
	Supported              bool        `json:"supported"`
	From                   string      `json:"from,omitempty"`
	To                     string      `json:"to,omitempty"`
	Cluster                string      `json:"cluster"`
	InstalledMajors        []string    `json:"installed_majors"`
	TargetPackageInstalled bool        `json:"target_package_installed"`
	SourceCluster          *PGCluster  `json:"source_cluster,omitempty"`
	TargetClusterExists    bool        `json:"target_cluster_exists"`
	Clusters               []PGCluster `json:"clusters"`
	Steps                  []string    `json:"steps"`
	Warnings               []string    `json:"warnings,omitempty"`
	BlockedReason          string      `json:"blocked_reason,omitempty"`
}

// ClusterUpgradeResult 是 upgrade 的执行结果（含回退与回读）。
type ClusterUpgradeResult struct {
	Plan           ClusterUpgradePlan `json:"plan"`
	Executed       bool               `json:"executed"`
	ExitCode       int                `json:"exit_code"`
	Stdout         string             `json:"stdout,omitempty"`
	Verified       bool               `json:"verified"`
	RolledBack     bool               `json:"rolled_back"`
	RollbackDetail string             `json:"rollback_detail,omitempty"`
	Clusters       []PGCluster        `json:"clusters,omitempty"`
}

// callClusterUpgradePlan 只读：列集群、查包、给前置检查结果。
func callClusterUpgradePlan(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	var p clusterParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	plan, perr := buildClusterUpgradePlan(cfg, p)
	if perr != nil {
		return nil, perr
	}
	return encode(plan)
}

// callClusterUpgrade 执行跨大版本升级；dry_run 只返回计划。
func callClusterUpgrade(raw json.RawMessage, cfg Config) (json.RawMessage, *pluginapi.Error) {
	var p clusterParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	plan, perr := buildClusterUpgradePlan(cfg, p)
	if perr != nil {
		return nil, perr
	}
	if p.DryRun {
		return encode(plan)
	}
	if !plan.Supported {
		return nil, unsupported(nonEmpty(plan.BlockedReason, "跨大版本升级仅支持 Debian/Ubuntu 的 pg_upgradecluster"))
	}
	if plan.BlockedReason != "" {
		return nil, invalid(plan.BlockedReason)
	}
	if cfg.RootAction == nil {
		return nil, &pluginapi.Error{Code: pluginapi.E_NEED_ROOT,
			Message: "插件未获得内核 root-action 通道，无法执行 pg_upgradecluster"}
	}
	// 安装新主版本包通常会自动创建一个空的目标集群；用户确认 reset_target 后
	// 先按受控形状删除它，否则 pg_upgradecluster 会拒绝在已有集群上升级。
	if plan.TargetClusterExists {
		if _, code, err := cfg.RootAction(actionPGDrop, []string{plan.To, plan.Cluster, "--stop"}); err != nil || code != 0 {
			return nil, upstream("清理目标集群 " + plan.To + "/" + plan.Cluster + " 失败: " + clusterFailure(err, code))
		}
	}
	return executeClusterUpgrade(cfg, plan)
}

// buildClusterUpgradePlan 解析版本、做前置检查并生成步骤。
func buildClusterUpgradePlan(cfg Config, p clusterParams) (ClusterUpgradePlan, *pluginapi.Error) {
	clusters, err := cfg.Package.clusters()()
	plan := ClusterUpgradePlan{Cluster: strings.TrimSpace(p.Cluster), Clusters: clusters}
	if plan.Cluster == "" {
		plan.Cluster = "main"
	}
	if err != nil {
		plan.BlockedReason = "无法读取 PostgreSQL 集群列表: " + err.Error()
		return plan, nil
	}
	manager := packageManagerForRuntime(cfg)
	plan.InstalledMajors = installedMajors(clusters)
	if manager != packageManagerApt {
		plan.BlockedReason = "跨大版本升级仅支持 Debian/Ubuntu（pg_upgradecluster）；当前系统不是 apt 系"
		return plan, nil
	}
	if _, err := cfg.Package.lookPath()("pg_upgradecluster"); err != nil {
		plan.BlockedReason = "未找到 pg_upgradecluster（需要 postgresql-common）"
		return plan, nil
	}
	plan.Supported = true

	from, to, perr := resolveClusterVersions(p, plan.InstalledMajors)
	if perr != nil {
		return plan, perr
	}
	plan.From, plan.To = from, to
	if !pgMajorPattern.MatchString(from) || !pgMajorPattern.MatchString(to) {
		return plan, invalid("主版本必须是 10–19 的两位数，请按此范围填写后重试")
	}
	fromNumber, _ := strconv.Atoi(from)
	toNumber, _ := strconv.Atoi(to)
	if toNumber <= fromNumber {
		return plan, invalid(fmt.Sprintf("目标主版本 %s 必须大于当前主版本 %s", to, from))
	}
	if !pgClusterPattern.MatchString(plan.Cluster) {
		return plan, invalid("集群名非法，请填写合法集群名后重试: " + plan.Cluster)
	}

	for index := range clusters {
		cluster := clusters[index]
		if cluster.Version == from && cluster.Name == plan.Cluster {
			plan.SourceCluster = &clusters[index]
		}
		if cluster.Version == to && cluster.Name == plan.Cluster {
			plan.TargetClusterExists = true
		}
	}
	if plan.SourceCluster == nil {
		plan.BlockedReason = fmt.Sprintf("未找到 %s/%s 集群", from, plan.Cluster)
	}
	if plan.TargetClusterExists {
		if p.ResetTarget {
			plan.Warnings = append(plan.Warnings,
				fmt.Sprintf("目标集群 %s/%s 已存在，将按 reset_target 先删除（空集群）再升级", to, plan.Cluster))
		} else {
			plan.BlockedReason = fmt.Sprintf("目标集群 %s/%s 已存在；确认可删除后传 reset_target=true 再升级", to, plan.Cluster)
		}
	}

	_, installed, probeErr := cfg.Package.probe()(packageManagerApt, "postgresql-"+to)
	if probeErr != nil {
		plan.Warnings = append(plan.Warnings, "探测新主版本软件包失败："+probeErr.Error())
	}
	plan.TargetPackageInstalled = installed
	if !installed {
		plan.BlockedReason = fmt.Sprintf("目标主版本软件包 postgresql-%s 未安装；请先执行 package.install", to)
	}
	plan.Steps = []string{}
	if plan.TargetClusterExists {
		plan.Steps = append(plan.Steps,
			fmt.Sprintf("pg_dropcluster %s %s --stop", to, plan.Cluster))
	}
	plan.Steps = append(plan.Steps,
		fmt.Sprintf("pg_upgradecluster %s %s %s", from, plan.Cluster, to))
	return plan, nil
}

// resolveClusterVersions 决定 from / to：显式优先，缺省用唯一已安装主版本与下一个。
func resolveClusterVersions(p clusterParams, installed []string) (string, string, *pluginapi.Error) {
	from := strings.TrimSpace(p.From)
	to := strings.TrimSpace(p.To)
	if from == "" {
		if len(installed) != 1 {
			return "", "", invalid(fmt.Sprintf("无法自动确定当前主版本（已安装：%s），请显式传 from",
				strings.Join(installed, ", ")))
		}
		from = installed[0]
	}
	if to == "" {
		number, err := strconv.Atoi(from)
		if err != nil {
			return "", "", invalid("from 必须是两位主版本号，请填写 10–19 后重试")
		}
		to = strconv.Itoa(number + 1)
	}
	return from, to, nil
}

// packageManagerForRuntime 从 os-release 判定包管理器（探测注入不影响该判定）。
func packageManagerForRuntime(cfg Config) string {
	id, _, idLike, err := readOSRelease(cfg.Package)
	if err != nil {
		return ""
	}
	return packageManagerFor(id, idLike)
}

// installedMajors 返回已安装的版本化主版本（去重升序）。
func installedMajors(clusters []PGCluster) []string {
	seen := make(map[string]struct{}, len(clusters))
	majors := make([]string, 0, len(clusters))
	for _, cluster := range clusters {
		if _, ok := seen[cluster.Version]; ok {
			continue
		}
		seen[cluster.Version] = struct{}{}
		majors = append(majors, cluster.Version)
	}
	// 集群数量很少，插入排序避免额外依赖。
	for i := 1; i < len(majors); i++ {
		for j := i; j > 0 && majors[j] < majors[j-1]; j-- {
			majors[j], majors[j-1] = majors[j-1], majors[j]
		}
	}
	return majors
}
