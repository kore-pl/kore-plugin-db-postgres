//go:build linux

// 真实 ENOSPC 用例：备份目录是 64 KiB tmpfs，pg_dump 替身把导出内容写满该文件系统，
// 由内核返回真实 ENOSPC。断言：方法返回可读错误（含 errno 原文）、无结果体、
// 绝不静默成功、失败后不残留半写文件。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-db-postgres/internal/pgop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的备份目录。
	realENOSPCChildEnv = "KORE_REAL_ENOSPC_EXPORT_DIR"

	// realENOSPCChildCase 是子用例过滤表达式：父进程复跑同一二进制时只跑它。
	realENOSPCChildCase = "^TestRealENOSPCNoHalfWrite$"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与 0 字节目标文件，
	// 远小于一次导出输出（400 KiB）。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodKiB 是 pg_dump 替身写出的 KiB 数（400 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodKiB = 400
)

// TestRealENOSPCNoHalfWrite 真实 ENOSPC（方法级）：备份目录是 64 KiB tmpfs，
// pg_dump 替身是真实子进程、stdout 直连插件打开的备份文件 → 写满后内核 ENOSPC →
// db-postgres.backup 返回可读错误、无结果体、无半写残留。
func TestRealENOSPCNoHalfWrite(t *testing.T) {
	requireRealFault(t)
	if exportDir := os.Getenv(realENOSPCChildEnv); exportDir != "" {
		requireENOSPCBackup(t, exportDir)
		return
	}

	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=400'`")
	sh := requireBin(t, "sh", "复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 400 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	flood := strconv.Itoa(realENOSPCFloodKiB)
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=` + flood + `
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出：%v；原文：%s）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=%s'`",
			probeErr, lastLine(string(probeOut)), flood))
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产备份路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, realENOSPCChildCase)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastLine(string(childOut)))
}

// requireENOSPCBackup 是命名空间内的子用例：在已挂 64 KiB tmpfs 的备份目录上走真实
// 备份路径（Client.Backup → 真实子进程 dd 写 stdout），断言内核 ENOSPC 被读成可读
// 错误且无半写。
func requireENOSPCBackup(t *testing.T, exportDir string) {
	t.Helper()

	// 证据 0：目录容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(exportDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", exportDir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("备份目录容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 证据 1：控制组——内核对本目录的 400 KiB 写入真的返回 ENOSPC。
	probePath := filepath.Join(exportDir, "kernel-probe.bin")
	writeErr := os.WriteFile(probePath, make([]byte, realENOSPCFloodKiB<<10), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(writeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：写 %d KiB 未返回 ENOSPC，而是 %v", realENOSPCFloodKiB, writeErr)
	}

	// 证据 2：生产备份路径。pg_dump 替身是真实子进程，stdout 直连插件打开的备份文件；
	// 写满 tmpfs 后内核返回 ENOSPC，子进程以非零退出并把 errno 原文写进 stderr。
	scriptDir := t.TempDir() // 在 tmpfs 之外，避免替身脚本本身占用备份目录
	psql := writeExecutable(t, filepath.Join(scriptDir, "fake-psql.sh"), "#!/bin/sh\nexit 0\n")
	dump := writeExecutable(t, filepath.Join(scriptDir, "fake-pg_dump.sh"),
		fmt.Sprintf("#!/bin/sh\nexec dd if=/dev/zero bs=1024 count=%d\n", realENOSPCFloodKiB))
	cfg := realConfig(pgop.InstanceConfig{
		Name: "primary", Host: "127.0.0.1", Port: 5432, User: "postgres",
	}, psql, dump, exportDir)
	raw, perr := pgop.Call("db-postgres.backup",
		json.RawMessage(`{"instance":"primary","database":"kore_fault","file_path":"kore_fault.dump"}`), cfg, nil)
	requireReadableFailure(t, callOutcome{raw: raw, perr: perr}, pluginapi.E_UPSTREAM, "No space left on device")
	if strings.Contains(perr.Message, "超时") {
		t.Fatalf("ENOSPC 场景落到超时分支（写失败应当立即返回）：%q", perr.Message)
	}

	// 证据 3：无半写——失败路径必须删除半成品文件，目录不留任何残留。
	target := filepath.Join(exportDir, "kore_fault.dump")
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("备份失败后仍残留目标文件 %s（半写）：stat err=%v", target, err)
	}
	entries, err := os.ReadDir(exportDir)
	if err != nil {
		t.Fatalf("读取备份目录失败：%v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("备份失败后目录仍有残留：%v", names)
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组 %d KiB 写入 → ENOSPC；"+
		"db-postgres.backup 返回 %s（%q）；目标文件已删除、目录残留 0 项",
		totalBytes, realENOSPCFloodKiB, perr.Code, perr.Message)
}
