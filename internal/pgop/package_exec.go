package pgop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件是**数据库软件安装/升级**的执行面：版本探测（只读）与 root-action 执行。
//
// 安全边界：插件自身不 exec apt-get/dnf，只把「已通过形状校验的动作 + 闭集包名」
// 交给内核 root-action；内核按 timeout_s 回收进程组，插件不做超时猜测。

// lookPath 返回二进制探测函数（零值走 exec.LookPath）。
func (c PackageConfig) lookPath() func(string) (string, error) {
	if c.LookPath != nil {
		return c.LookPath
	}
	return exec.LookPath
}

// probe 返回软件包版本探测函数（零值走 dpkg-query / rpm）。
func (c PackageConfig) probe() func(string, string) (string, bool, error) {
	if c.Probe != nil {
		return c.Probe
	}
	return systemProbe
}

// systemProbe 通过发行版包数据库只读查询版本；exit code 1 归一为「未安装」。
func systemProbe(manager, pkg string) (string, bool, error) {
	bin := "dpkg-query"
	args := []string{"-W", "-f=${Version}", pkg}
	if manager == packageManagerDNF {
		bin = "rpm"
		args = []string{"-q", "--qf", "%{VERSION}-%{RELEASE}", pkg}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		// dpkg-query / rpm 均用 exit 1 表示「未安装」；其它退出码是真实故障。
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("%s 查询 %s 失败: %v", bin, pkg, err)
	}
	version := strings.TrimSpace(string(out))
	if version == "" {
		return "", false, fmt.Errorf("%s 查询 %s 返回空版本", bin, pkg)
	}
	return version, true, nil
}

// executePackagePlan 执行「刷新索引 → 安装/仅升级 → 回读」。
func executePackagePlan(cfg Config, action string, plan PackagePlan) (json.RawMessage, *pluginapi.Error) {
	if plan.Package == "" {
		return nil, invalid("未能确定目标软件包，请通过参数指定软件包后重试")
	}
	result := PackageResult{Action: action, Package: plan.Package, Manager: plan.Manager, Plan: plan}
	result.VersionBefore = plan.CurrentVersion

	// 先刷新索引：包列表过期会让「安装成功」落到旧版本，回读时才发现不一致。
	// 卸载不需要索引，直接执行 remove。
	if action != PackageActionUninstall {
		if _, code, err := cfg.RootAction(plan.UpdateAction, nil); err != nil || code != 0 {
			return nil, packageChannelError(plan.UpdateAction, code, err)
		}
	}

	actionID := plan.InstallAction
	switch action {
	case PackageActionUpgrade:
		actionID = plan.UpgradeAction
	case PackageActionUninstall:
		actionID = plan.RemoveAction
	}
	stdout, code, err := cfg.RootAction(actionID, []string{plan.Package})
	result.ExitCode = code
	result.Stdout = truncateText(string(stdout), 4096)
	if err != nil {
		return nil, packageChannelError(actionID, code, err)
	}
	if code != 0 {
		return nil, upstream(fmt.Sprintf("%s %s 退出码 %d", actionID, plan.Package, code))
	}
	result.Executed = true

	version, installed, probeErr := cfg.Package.probe()(plan.Manager, plan.Package)
	result.VersionAfter = version
	if probeErr != nil {
		return nil, upstream("已执行 " + actionID + "，但回读软件包版本失败: " + probeErr.Error())
	}
	if action == PackageActionUninstall {
		if installed {
			return nil, upstream(fmt.Sprintf("已执行 %s，但回读显示 %s 仍处于已安装状态；不把「命令退出 0」当作已生效",
				actionID, plan.Package))
		}
		result.Verified = true
		return encode(result)
	}
	if !installed {
		return nil, upstream(fmt.Sprintf("已执行 %s，但回读显示 %s 仍未安装；不把「命令退出 0」当作已生效",
			actionID, plan.Package))
	}
	if action == PackageActionUpgrade && version == plan.CurrentVersion {
		result.Verified = false
		result.Note = "版本未变化（可能已是最新版本，或软件源无可用更新）"
		return encode(result)
	}
	result.Verified = true
	return encode(result)
}

// packageChannelError 把通道错误归一为协议错误：保留内核 E_* 与 hint，其余归 E_UPSTREAM。
func packageChannelError(actionID string, exitCode int, err error) *pluginapi.Error {
	if err != nil {
		var channelErr *ChannelError
		if errors.As(err, &channelErr) && strings.HasPrefix(channelErr.Code, "E_") {
			return &pluginapi.Error{Code: channelErr.Code, Message: channelErr.Message}
		}
		return upstream("执行 " + actionID + " 失败: " + err.Error())
	}
	return upstream(fmt.Sprintf("%s 退出码 %d", actionID, exitCode))
}
