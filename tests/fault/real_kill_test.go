//go:build linux

// 真实 SIGKILL 用例：psql 替身是生产 runner 真实拉起的子进程，测试从外部 kill -9
// （等价于内核 OOM killer / 运维强杀），断言生产 runner 不会把「进程被杀」当成成功。
//
// 与 db-mysql 的真实 kill 用例同构：替身先把自身 PID 落到脚本同目录的 runner.pid，
// 再 exec 进长驻 sleep——被杀的就是生产 runner 启动并 Wait 的那个 PID，不是孙进程。
package fault

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-db-postgres/internal/pgop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// fakePsqlWaitToBeKilled 是 psql 替身：记录自身 PID 后 exec sleep 等待外部 kill -9。
const fakePsqlWaitToBeKilled = `#!/bin/sh
printf '%s\n' "$$" > "$(dirname "$0")/runner.pid"
exec sleep 30
`

// TestRealKill9RunnerReadableFailure 真实 SIGKILL：生产 Client 用替身拉起真实 psql
// 子进程，测试从外部 kill -9 该进程 → db-postgres.query 必须返回可读的 E_UPSTREAM，
// 且不得返回结果体（无静默成功）、不得落到超时分支（那是另一类故障）。
func TestRealKill9RunnerReadableFailure(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 30'` + `kill -9 <pid>`")

	dir := t.TempDir()
	bin := writeExecutable(t, filepath.Join(dir, "fake-psql.sh"), fakePsqlWaitToBeKilled)
	cfg := realConfig(pgop.InstanceConfig{
		Name: "primary", Host: "127.0.0.1", Port: 5432, User: "postgres",
	}, bin, "", "")

	out := callAsync("db-postgres.query", `{"instance":"primary","sql":"SELECT 1"}`, cfg)
	pid := waitPIDFile(t, filepath.Join(dir, "runner.pid"))

	// 先证真：进程活着才谈得上「被 kill -9 杀死」。
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("runner.pid=%d 在注入前已不存在（%v），pid 文件可能是陈旧值", pid, err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}

	outcome := awaitCall(t, out)
	requireReadableFailure(t, outcome, pluginapi.E_UPSTREAM)
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("错误落到超时分支，说明子进程不是被 SIGKILL 终止的：%q", outcome.perr.Message)
	}
	// 生产 execError 必须点名执行组件（psql）并给出失败语义，不能只回一句空话。
	if !strings.Contains(outcome.perr.Message, "psql") || !strings.Contains(outcome.perr.Message, "失败") {
		t.Fatalf("错误信息未点名 psql 执行失败，可读性不足：%q", outcome.perr.Message)
	}
	requireProcessReaped(t, pid)

	t.Logf("真实 SIGKILL 证据：真实子进程 pid=%d 被 kill -9；db-postgres.query 返回 %s（%q）；结果体为空；kill(pid,0)=ESRCH",
		pid, outcome.perr.Code, outcome.perr.Message)
}
