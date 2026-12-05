//go:build linux

// 真实故障套件（task-123 起）：真实子进程 SIGKILL、真实容器停机、真实内核 ENOSPC、
// 真实 cgroup 内存软限（委派子树 memory.high，节流不杀进程）。
//
// 四类都由 KORE_REAL_FAULT=1 门控：未开启时打印 skip 原因后跳过——skip 不是通过，
// 真实注入由 `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
// 这与 tests/fault 既有的合成注入用例（inject_test.go）互补：合成用例覆盖
// 四方法级 FaultKind → 协议码映射，真实用例覆盖「物理故障 → 生产执行路径 → 可读错误」。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-db-postgres/internal/pgop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realRunnerReadyTimeout 是等待 runner 替身登记 PID 的上限。
	realRunnerReadyTimeout = 10 * time.Second

	// realCallBudget 是注入故障后等待方法收敛的上限：故障方法必须返回，不能挂住。
	realCallBudget = 20 * time.Second
)

// requireRealFault 检查门控；未开启时 skip 并打印原因（默认 go test 只跑非真实用例）。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，而门控跳过
// 必须在默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实子进程/内核 ENOSPC/容器/cgroup 内存软限）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原文）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s\n", reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeExecutable 写一个 0755 的可执行脚本文件，返回其绝对路径。
func writeExecutable(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入可执行脚本 %s 失败：%v", path, err)
	}
	return path
}

// realConfig 构造走生产 Client 的插件配置：PsqlBin/DumpBin 指到真实可执行的替身，
// ExportDir 用调用方给的目录（ENOSPC 用例挂的是 64 KiB tmpfs）。
func realConfig(instance pgop.InstanceConfig, psqlBin, dumpBin, exportDir string) pgop.Config {
	return pgop.Config{
		Admin:          true,
		PsqlBin:        psqlBin,
		DumpBin:        dumpBin,
		ExportDir:      exportDir,
		ConnectTimeout: 5 * time.Second,
		QueryTimeout:   10 * time.Second,
		Instances:      []pgop.InstanceConfig{instance},
	}
}

// callOutcome 是一次方法调用的返回：协议结果与错误二选一。
type callOutcome struct {
	raw  json.RawMessage
	perr *pluginapi.Error
}

// callAsync 在 goroutine 里跑一次 pgop.Call（exec 传 nil → 用生产 Client）。
// 调用方负责先把真实子进程跑起来、注入故障，再收结果。
func callAsync(method, params string, cfg pgop.Config) <-chan callOutcome {
	out := make(chan callOutcome, 1)
	go func() {
		raw, perr := pgop.Call(method, json.RawMessage(params), cfg, nil)
		out <- callOutcome{raw: raw, perr: perr}
	}()
	return out
}

// awaitCall 在预算内收结果；超时即失败（真实故障注入后方法必须收敛）。
func awaitCall(t *testing.T, out <-chan callOutcome) callOutcome {
	t.Helper()
	select {
	case outcome := <-out:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实故障注入后方法 %s 内未返回（挂住）", realCallBudget)
		return callOutcome{}
	}
}

// requireReadableFailure 断言「失败但可读、绝不静默成功」：
// 不得返回结果体、必须有协议错误码、message 非空且含指定片段。
func requireReadableFailure(t *testing.T, outcome callOutcome, wantCode string, wantMessage ...string) {
	t.Helper()
	if outcome.perr == nil {
		t.Fatalf("真实故障注入后方法返回成功（静默成功），结果体：%s", outcome.raw)
	}
	if outcome.raw != nil {
		t.Fatalf("失败时不得返回结果体：%s", outcome.raw)
	}
	if outcome.perr.Code != wantCode {
		t.Fatalf("错误码 = %q，期望 %q（message=%q）", outcome.perr.Code, wantCode, outcome.perr.Message)
	}
	if strings.TrimSpace(outcome.perr.Message) == "" {
		t.Fatalf("错误码 %q 带空 message：错误不可读", outcome.perr.Code)
	}
	for _, want := range wantMessage {
		if !strings.Contains(outcome.perr.Message, want) {
			t.Fatalf("错误信息 %q 未含 %q", outcome.perr.Message, want)
		}
	}
}

// waitPIDFile 等待 runner 替身把自身 PID 写进文件（真实子进程已 exec 起来的证据）。
func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	pid, err := readPIDFile(path, realRunnerReadyTimeout)
	if err != nil {
		t.Fatalf("等待 runner 替身登记 PID 失败：%v", err)
	}
	return pid
}

// readPIDFile 轮询读取 PID 文件，直到超时。
func readPIDFile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); scanErr == nil && pid > 0 {
				return pid, nil
			}
			lastErr = fmt.Errorf("PID 文件内容非法：%q", string(data))
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("等待 %s 超时（%s）：%v", path, timeout, lastErr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// requireProcessReaped 断言进程已被生产 runner 的 Wait 回收：kill(pid, 0) 必须是 ESRCH。
func requireProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("真实子进程 pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", pid, err)
	}
}

// lastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
