package pgop

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件是 PostgreSQL 跨大版本升级的执行面：集群列表探测（只读）、
// pg_upgradecluster 执行与失败回退。

// clusters 返回集群列表探测函数（零值走 pg_lsclusters）。
func (c PackageConfig) clusters() func() ([]PGCluster, error) {
	if c.Clusters != nil {
		return c.Clusters
	}
	return systemClusters
}

// systemClusters 解析 `pg_lsclusters --no-header`：
// 列顺序为 Ver Cluster Port Status Owner Data directory Log file。
func systemClusters() ([]PGCluster, error) {
	bin, err := exec.LookPath("pg_lsclusters")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--no-header").Output()
	if err != nil {
		return nil, err
	}
	clusters := make([]PGCluster, 0, 4)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		cluster := PGCluster{Version: fields[0], Name: fields[1], Port: fields[2], Status: fields[3]}
		if len(fields) >= 6 {
			cluster.DataDir = fields[5]
		}
		clusters = append(clusters, cluster)
	}
	return clusters, nil
}

// executeClusterUpgrade 执行 pg_upgradecluster，并在失败时尽力回退。
//
// 回退顺序：删除本次新建的目标集群 → 重启旧集群。两者都按 root-action 固定形状执行；
// 回退结果如实写进错误消息，绝不把「回退失败」写成成功。
func executeClusterUpgrade(cfg Config, plan ClusterUpgradePlan) (json.RawMessage, *pluginapi.Error) {
	result := ClusterUpgradeResult{Plan: plan}
	stdout, code, err := cfg.RootAction(actionPGUpgrade, []string{plan.From, plan.Cluster, plan.To})
	result.ExitCode = code
	result.Stdout = truncateText(string(stdout), 4096)
	if err != nil || code != 0 {
		rolledBack, detail := rollbackClusterUpgrade(cfg, plan)
		return nil, upstream(fmt.Sprintf("pg_upgradecluster 执行失败%s：%s（回退：%s）",
			rollbackSuffix(rolledBack), clusterFailure(err, code), detail))
	}
	result.Executed = true

	clusters, listErr := cfg.Package.clusters()()
	if listErr != nil {
		return nil, upstream("升级命令已执行，但回读集群列表失败: " + listErr.Error())
	}
	result.Clusters = clusters
	for _, cluster := range clusters {
		if cluster.Version == plan.To && cluster.Name == plan.Cluster {
			result.Verified = cluster.Status == "online"
		}
	}
	if !result.Verified {
		return nil, upstream("pg_upgradecluster 已退出 0，但回读未发现目标集群在线；请人工核对，不视为成功")
	}
	return encode(result)
}

// rollbackClusterUpgrade 回退到升级前状态：先删目标集群，再启动旧集群。
func rollbackClusterUpgrade(cfg Config, plan ClusterUpgradePlan) (bool, string) {
	details := make([]string, 0, 2)
	ok := true
	clusters, listErr := cfg.Package.clusters()()
	if listErr != nil {
		details = append(details, "无法回读集群列表: "+listErr.Error())
		ok = false
	} else {
		for _, cluster := range clusters {
			if cluster.Version != plan.To || cluster.Name != plan.Cluster {
				continue
			}
			if _, code, err := cfg.RootAction(actionPGDrop, []string{plan.To, plan.Cluster, "--stop"}); err != nil || code != 0 {
				details = append(details, "删除目标集群失败: "+clusterFailure(err, code))
				ok = false
			} else {
				details = append(details, "已删除目标集群 "+plan.To+"/"+plan.Cluster)
			}
		}
	}
	if _, code, err := cfg.RootAction(actionPGCtl, []string{plan.From, plan.Cluster, "start"}); err != nil || code != 0 {
		details = append(details, "重启旧集群失败: "+clusterFailure(err, code))
		ok = false
	} else {
		details = append(details, "已启动旧集群 "+plan.From+"/"+plan.Cluster)
	}
	return ok, strings.Join(details, "；")
}

// clusterFailure 把通道错误归并为一句可读原因。
func clusterFailure(err error, exitCode int) string {
	if err == nil {
		return "退出码 " + strconv.Itoa(exitCode)
	}
	return err.Error()
}

// rollbackSuffix 生成错误消息里的回退状态后缀。
func rollbackSuffix(ok bool) string {
	if ok {
		return "，已回退到升级前状态"
	}
	return "，回退未完成，请人工核对"
}
