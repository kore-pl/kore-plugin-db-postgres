package pgop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 本文件锁定 db-postgres 的软件安装/升级面：只读计划、主版本判定、闭集包名、
// root-action 执行、回读校验与错误透传。外部依赖全部注入，不触宿主包管理器。

type pkgCall struct {
	id   string
	args []string
}

// newPackageTestConfig 构造测试配置：installedPkg 模拟本机已安装的包（空串=未安装）。
func newPackageTestConfig(t *testing.T, osRelease string, installedPkg *string, versionAfter string) (Config, *[]pkgCall) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "os-release")
	if err := os.WriteFile(path, []byte(osRelease), 0o600); err != nil {
		t.Fatalf("写 os-release: %v", err)
	}
	calls := &[]pkgCall{}
	cfg := Config{
		Package: PackageConfig{
			OSReleasePath: path,
			LookPath:      func(string) (string, error) { return "/usr/bin/pkg", nil },
			Probe: func(manager, pkg string) (string, bool, error) {
				if *installedPkg == "" || pkg != *installedPkg {
					return "", false, nil
				}
				return versionAfter, true, nil
			},
		},
		RootAction: func(id string, args []string) ([]byte, int, error) {
			*calls = append(*calls, pkgCall{id: id, args: args})
			if (id == actionAptRemove || id == actionDNFRemove) && len(args) == 1 {
				*installedPkg = ""
				return []byte("ok"), 0, nil
			}
			if (id == actionAptInstall || id == actionDNFInstall ||
				id == actionAptUpgrade || id == actionDNFUpgrade) && len(args) == 1 {
				*installedPkg = args[0]
			}
			return []byte("ok"), 0, nil
		},
	}
	return cfg, calls
}

func callPackage(t *testing.T, cfg Config, method string, params any) (json.RawMessage, *pluginapi.Error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("序列化参数: %v", err)
	}
	return Call("db-postgres."+method, raw, cfg, nil)
}

func TestPackagePlanSelectsInstalledMajor(t *testing.T) {
	installedPkg := "postgresql-16"
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\nVERSION_ID=\"24.04\"\n", &installedPkg, "16.4-1")
	raw, perr := callPackage(t, cfg, "package.plan", packageParams{})
	if perr != nil {
		t.Fatalf("plan 失败: %v", perr)
	}
	var plan PackagePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	if !plan.Supported || plan.Manager != packageManagerApt {
		t.Fatalf("应识别 apt，实际 supported=%v manager=%q reason=%q",
			plan.Supported, plan.Manager, plan.BlockedReason)
	}
	if plan.Package != "postgresql-16" || !plan.Installed || plan.CurrentVersion != "16.4-1" {
		t.Fatalf("目标包错误: %+v", plan)
	}
}

func TestPackageInstallDefaultsToMeta(t *testing.T) {
	installedPkg := ""
	cfg, calls := newPackageTestConfig(t, "ID=debian\n", &installedPkg, "16.4-1")
	raw, perr := callPackage(t, cfg, "package.install", packageParams{})
	if perr != nil {
		t.Fatalf("install 失败: %v", perr)
	}
	var result PackageResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if result.Package != "postgresql" || !result.Verified {
		t.Fatalf("首次安装应默认元包并 verified: %+v", result)
	}
	if len(*calls) != 2 || (*calls)[1].id != actionAptInstall || (*calls)[1].args[0] != "postgresql" {
		t.Fatalf("动作调用错误: %v", *calls)
	}
}

func TestPackageInstallDryRunDoesNotExecute(t *testing.T) {
	installedPkg := ""
	cfg, calls := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "")
	raw, perr := callPackage(t, cfg, "package.install",
		packageParams{Package: "postgresql-17", DryRun: true})
	if perr != nil {
		t.Fatalf("dry_run 失败: %v", perr)
	}
	var plan PackagePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	if plan.Package != "postgresql-17" {
		t.Fatalf("目标包=%q", plan.Package)
	}
	if len(*calls) != 0 {
		t.Fatalf("dry_run 不应执行任何动作，实际 %v", *calls)
	}
}

func TestPackageUpgradeRequiresInstalled(t *testing.T) {
	installedPkg := ""
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "")
	_, perr := callPackage(t, cfg, "package.upgrade", packageParams{})
	if perr == nil || perr.Code != pluginapi.E_NOTFOUND {
		t.Fatalf("未安装时升级应 E_NOTFOUND，实际 %+v", perr)
	}
}

func TestPackageUpgradeMetaOnlyUnsupported(t *testing.T) {
	installedPkg := "postgresql"
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "16.4-1")
	_, perr := callPackage(t, cfg, "package.upgrade", packageParams{})
	if perr == nil || perr.Code != pluginapi.E_UNSUPPORTED {
		t.Fatalf("仅元包时升级应 E_UNSUPPORTED，实际 %+v", perr)
	}
}

func TestPackageUpgradeCrossMajorRejected(t *testing.T) {
	installedPkg := "postgresql-16"
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "16.4-1")
	_, perr := callPackage(t, cfg, "package.upgrade", packageParams{Package: "postgresql-17"})
	if perr == nil || perr.Code != pluginapi.E_UNSUPPORTED {
		t.Fatalf("跨大版本升级应 E_UNSUPPORTED，实际 %+v", perr)
	}
}

func TestPackageUpgradeUnchangedIsNotVerified(t *testing.T) {
	installedPkg := "postgresql-16"
	cfg, calls := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "16.4-1")
	raw, perr := callPackage(t, cfg, "package.upgrade", packageParams{})
	if perr != nil {
		t.Fatalf("upgrade 失败: %v", perr)
	}
	var result PackageResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if result.Verified || result.Note == "" {
		t.Fatalf("版本未变化不得标记 verified: %+v", result)
	}
	if len(*calls) != 2 || (*calls)[1].id != actionAptUpgrade {
		t.Fatalf("升级动作错误: %v", *calls)
	}
}

func TestPackageRHELUsesDNF(t *testing.T) {
	installedPkg := ""
	cfg, calls := newPackageTestConfig(t, "ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", &installedPkg, "16.4-1")
	raw, perr := callPackage(t, cfg, "package.install", packageParams{})
	if perr != nil {
		t.Fatalf("dnf install 失败: %v", perr)
	}
	var result PackageResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if result.Manager != packageManagerDNF || result.Package != "postgresql-server" {
		t.Fatalf("应为 dnf + postgresql-server: %+v", result)
	}
	if len(*calls) != 2 || (*calls)[0].id != actionDNFRefresh || (*calls)[1].id != actionDNFInstall {
		t.Fatalf("dnf 动作错误: %v", *calls)
	}
}

func TestPackageRejectsPackageOutsideClosedSet(t *testing.T) {
	installedPkg := ""
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "")
	_, perr := callPackage(t, cfg, "package.install", packageParams{Package: "openssh-server"})
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("闭集外包名应 E_INVALID，实际 %+v", perr)
	}
}

func TestPackageUnknownDistroUnsupported(t *testing.T) {
	installedPkg := ""
	cfg, _ := newPackageTestConfig(t, "ID=alpine\n", &installedPkg, "")
	raw, perr := callPackage(t, cfg, "package.plan", packageParams{})
	if perr != nil {
		t.Fatalf("plan 不应报错: %v", perr)
	}
	var plan PackagePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	if plan.Supported || plan.BlockedReason == "" {
		t.Fatalf("未知发行版应 supported=false 且有原因: %+v", plan)
	}
	_, perr = callPackage(t, cfg, "package.install", packageParams{Package: "postgresql"})
	if perr == nil || perr.Code != pluginapi.E_UNSUPPORTED {
		t.Fatalf("未知发行版安装应 E_UNSUPPORTED，实际 %+v", perr)
	}
}

func TestPackageWithoutRootChannel(t *testing.T) {
	installedPkg := ""
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "")
	cfg.RootAction = nil
	_, perr := callPackage(t, cfg, "package.install", packageParams{Package: "postgresql"})
	if perr == nil || perr.Code != pluginapi.E_NEED_ROOT {
		t.Fatalf("无通道应 E_NEED_ROOT，实际 %+v", perr)
	}
}

func TestPackagePreservesChannelErrorCode(t *testing.T) {
	installedPkg := ""
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "")
	cfg.RootAction = func(string, []string) ([]byte, int, error) {
		return nil, -1, &ChannelError{Code: pluginapi.E_INVALID, Message: "追加参数不合法"}
	}
	_, perr := callPackage(t, cfg, "package.install", packageParams{Package: "postgresql"})
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("应透传内核 E_INVALID，实际 %+v", perr)
	}
}

func TestPackageUpgradeFailurePropagates(t *testing.T) {
	installedPkg := "postgresql-16"
	cfg, _ := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "16.4-1")
	cfg.RootAction = func(id string, _ []string) ([]byte, int, error) {
		if id == actionAptUpgrade {
			return nil, 100, errors.New("E: 无法升级")
		}
		return nil, 0, nil
	}
	_, perr := callPackage(t, cfg, "package.upgrade", packageParams{})
	if perr == nil || perr.Code != pluginapi.E_UPSTREAM {
		t.Fatalf("升级失败应 E_UPSTREAM，实际 %+v", perr)
	}
}

func TestPackageInstallRejectsAlreadyInstalled(t *testing.T) {
	installedPkg := "postgresql-16"
	cfg, calls := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "16.4-1")
	_, perr := callPackage(t, cfg, "package.install", packageParams{Package: "postgresql-16"})
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("已安装时再 install 应 E_INVALID，实际 %+v", perr)
	}
	if len(*calls) != 0 {
		t.Fatalf("被拒绝的安装不应执行动作: %v", *calls)
	}
}

func TestPackageUninstallExecutesAndVerifies(t *testing.T) {
	installedPkg := "postgresql-16"
	cfg, calls := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "16.4-1")
	raw, perr := callPackage(t, cfg, "package.uninstall", packageParams{})
	if perr != nil {
		t.Fatalf("uninstall 失败: %v", perr)
	}
	var result PackageResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析结果: %v", err)
	}
	if !result.Executed || !result.Verified || result.VersionAfter != "" {
		t.Fatalf("卸载应执行并回读为未安装: %+v", result)
	}
	if len(*calls) != 1 || (*calls)[0].id != actionAptRemove || (*calls)[0].args[0] != "postgresql-16" {
		t.Fatalf("卸载动作错误: %v", *calls)
	}
}

func TestPackageUninstallRequiresInstalled(t *testing.T) {
	installedPkg := ""
	cfg, calls := newPackageTestConfig(t, "ID=ubuntu\n", &installedPkg, "")
	_, perr := callPackage(t, cfg, "package.uninstall", packageParams{Package: "postgresql-17"})
	if perr == nil || perr.Code != pluginapi.E_NOTFOUND {
		t.Fatalf("未安装时卸载应 E_NOTFOUND，实际 %+v", perr)
	}
	if len(*calls) != 0 {
		t.Fatalf("未安装时不应执行动作: %v", *calls)
	}
}
