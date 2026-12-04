package pgop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件锁定 PostgreSQL 跨大版本升级：前置检查、pg_upgradecluster 执行、
// 失败回退与回读校验。集群列表 / 包探测 / 提权通道全部注入。

func newClusterTestConfig(t *testing.T, osRelease string, clusters *[]PGCluster,
	targetInstalled *bool) (Config, *[]pkgCall) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(path, []byte(osRelease), 0o600); err != nil {
		t.Fatalf("写 os-release: %v", err)
	}
	calls := &[]pkgCall{}
	cfg := Config{
		Package: PackageConfig{
			OSReleasePath: path,
			LookPath:      func(string) (string, error) { return "/usr/bin/tool", nil },
			Probe: func(manager, pkg string) (string, bool, error) {
				if pkg == "postgresql-17" && *targetInstalled {
					return "17.1-1", true, nil
				}
				return "", false, nil
			},
			Clusters: func() ([]PGCluster, error) {
				return append([]PGCluster(nil), (*clusters)...), nil
			},
		},
	}
	cfg.RootAction = func(id string, args []string) ([]byte, int, error) {
		*calls = append(*calls, pkgCall{id: id, args: args})
		switch id {
		case actionPGUpgrade:
			// 模拟迁移途中产生目标集群后失败（覆盖回退里的 drop 分支）。
			if os.Getenv("KORE_TEST_CLUSTER_FAIL") == "1" {
				*clusters = append(*clusters, PGCluster{Version: "17", Name: "main", Status: "down"})
				return nil, 1, errors.New("pg_upgradecluster: 迁移失败")
			}
			*clusters = append(*clusters, PGCluster{Version: "17", Name: "main", Status: "online"})
		case actionPGDrop:
			filtered := make([]PGCluster, 0, len(*clusters))
			for _, cluster := range *clusters {
				if cluster.Version == args[0] && cluster.Name == args[1] {
					continue
				}
				filtered = append(filtered, cluster)
			}
			*clusters = filtered
		}
		return []byte("ok"), 0, nil
	}
	return cfg, calls
}

func TestClusterUpgradePlanSuccess(t *testing.T) {
	clusters := []PGCluster{{Version: "16", Name: "main", Port: "5432", Status: "online"}}
	installed := true
	cfg, _ := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgradePlan", clusterParams{From: "16", To: "17"})
	if perr != nil {
		t.Fatalf("plan 失败: %v", perr)
	}
	var plan ClusterUpgradePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	if !plan.Supported || plan.BlockedReason != "" || plan.SourceCluster == nil ||
		!plan.TargetPackageInstalled || plan.TargetClusterExists {
		t.Fatalf("计划不符合预期: %+v", plan)
	}
	if len(plan.Steps) != 1 || plan.Steps[0] != "pg_upgradecluster 16 main 17" {
		t.Fatalf("步骤错误: %v", plan.Steps)
	}
}

func TestClusterUpgradePlanBlockedByExistingTarget(t *testing.T) {
	clusters := []PGCluster{
		{Version: "16", Name: "main", Status: "online"},
		{Version: "17", Name: "main", Status: "down"},
	}
	installed := true
	cfg, _ := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgradePlan", clusterParams{From: "16", To: "17"})
	if perr != nil {
		t.Fatalf("plan 失败: %v", perr)
	}
	var plan ClusterUpgradePlan
	_ = json.Unmarshal(raw, &plan)
	if !plan.TargetClusterExists || plan.BlockedReason == "" {
		t.Fatalf("目标集群存在时应阻断: %+v", plan)
	}
}

func TestClusterUpgradePlanBlockedByMissingPackage(t *testing.T) {
	clusters := []PGCluster{{Version: "16", Name: "main", Status: "online"}}
	installed := false
	cfg, _ := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgradePlan", clusterParams{From: "16", To: "17"})
	if perr != nil {
		t.Fatalf("plan 失败: %v", perr)
	}
	var plan ClusterUpgradePlan
	_ = json.Unmarshal(raw, &plan)
	if plan.TargetPackageInstalled || plan.BlockedReason == "" {
		t.Fatalf("缺少目标包时应阻断: %+v", plan)
	}
}

func TestClusterUpgradeUnsupportedOnRHEL(t *testing.T) {
	clusters := []PGCluster{{Version: "16", Name: "main", Status: "online"}}
	installed := true
	cfg, _ := newClusterTestConfig(t, "ID=rocky\nID_LIKE=\"rhel\"\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgrade", clusterParams{From: "16", To: "17"})
	if perr == nil || perr.Code != pluginapi.E_UNSUPPORTED {
		t.Fatalf("RHEL 应 E_UNSUPPORTED（plan=%s），实际 %+v", raw, perr)
	}
}

func TestClusterUpgradeExecutesAndVerifies(t *testing.T) {
	clusters := []PGCluster{{Version: "16", Name: "main", Status: "online"}}
	installed := true
	cfg, calls := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgrade", clusterParams{From: "16", To: "17"})
	if perr != nil {
		t.Fatalf("upgrade 失败: %v", perr)
	}
	var result ClusterUpgradeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if !result.Executed || !result.Verified {
		t.Fatalf("应执行并回读目标集群在线: %+v", result)
	}
	if len(*calls) != 1 || (*calls)[0].id != actionPGUpgrade ||
		len((*calls)[0].args) != 3 || (*calls)[0].args[0] != "16" ||
		(*calls)[0].args[1] != "main" || (*calls)[0].args[2] != "17" {
		t.Fatalf("升级动作错误: %v", *calls)
	}
}

func TestClusterUpgradeFailureRollsBack(t *testing.T) {
	t.Setenv("KORE_TEST_CLUSTER_FAIL", "1")
	clusters := []PGCluster{{Version: "16", Name: "main", Status: "online"}}
	installed := true
	cfg, calls := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	_, perr := callPackage(t, cfg, "cluster.upgrade", clusterParams{From: "16", To: "17"})
	if perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("升级失败应 E_UPSTREAM，实际 %+v", perr)
	}
	ids := make([]string, 0, len(*calls))
	for _, call := range *calls {
		ids = append(ids, call.id)
	}
	if len(ids) != 3 || ids[0] != actionPGUpgrade || ids[1] != actionPGDrop || ids[2] != actionPGCtl {
		t.Fatalf("回退动作顺序错误: %v", ids)
	}
}

func TestClusterUpgradeResetTarget(t *testing.T) {
	clusters := []PGCluster{
		{Version: "16", Name: "main", Status: "online"},
		{Version: "17", Name: "main", Status: "down"},
	}
	installed := true
	cfg, calls := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgrade",
		clusterParams{From: "16", To: "17", ResetTarget: true})
	if perr != nil {
		t.Fatalf("reset_target 升级失败: %v", perr)
	}
	var result ClusterUpgradeResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if !result.Verified {
		t.Fatalf("应回读目标集群在线: %+v", result)
	}
	if len(*calls) != 2 || (*calls)[0].id != actionPGDrop || (*calls)[1].id != actionPGUpgrade {
		t.Fatalf("应先删除目标集群再升级: %v", *calls)
	}
}

func TestClusterUpgradeDryRunDoesNotExecute(t *testing.T) {
	clusters := []PGCluster{{Version: "16", Name: "main", Status: "online"}}
	installed := true
	cfg, calls := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	if _, perr := callPackage(t, cfg, "cluster.upgrade",
		clusterParams{From: "16", To: "17", DryRun: true}); perr != nil {
		t.Fatalf("dry_run 失败: %v", perr)
	}
	if len(*calls) != 0 {
		t.Fatalf("dry_run 不应执行: %v", *calls)
	}
}

func TestClusterUpgradeDerivesVersions(t *testing.T) {
	clusters := []PGCluster{{Version: "16", Name: "main", Status: "online"}}
	installed := true
	cfg, _ := newClusterTestConfig(t, "ID=ubuntu\n", &clusters, &installed)
	raw, perr := callPackage(t, cfg, "cluster.upgradePlan", clusterParams{})
	if perr != nil {
		t.Fatalf("plan 失败: %v", perr)
	}
	var plan ClusterUpgradePlan
	_ = json.Unmarshal(raw, &plan)
	if plan.From != "16" || plan.To != "17" {
		t.Fatalf("应推导 16 → 17，实际 %s → %s", plan.From, plan.To)
	}
}
