//go:build linux

// 真实容器停机用例：启动真实 postgres:16 容器 → 对照确认方法可用 → docker stop →
// 同一方法（生产 Client，psql 优先 / docker exec 回退）必须返回可读失败且无结果体。
//
// docker daemon / 镜像 / 启动失败一律 skip 并打印原因与复现命令；stop 之后的断言是硬的
// ——「容器停掉但方法还报成功」会直接失败。
package fault

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-db-postgres/internal/pgop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realContainerImage 是本机需预置的镜像（不联网拉取）。
	realContainerImage = "postgres:16"

	// realContainerReadyBudget 是容器初始化（initdb + 首次启动 + TCP 监听）的上限。
	realContainerReadyBudget = 120 * time.Second

	// realContainerStopGrace 是 docker stop 的宽限秒数（postgres 收 SIGTERM 正常关闭）。
	realContainerStopGrace = "10"
)

// TestRealContainerStopReadableFailure 真实容器停机：postgres:16 停止后，
// db-postgres.query 必须返回可读的 E_UPSTREAM（连接失败/容器未运行原文），
// 且不得返回结果体。
func TestRealContainerStopReadableFailure(t *testing.T) {
	requireRealFault(t)
	docker := requireBin(t, "docker",
		"复现命令 `docker run -d --name kore-pg-real-test -e POSTGRES_PASSWORD=*** -p 127.0.0.1:15432:5432 postgres:16`")

	if out, err := exec.Command(docker, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：docker daemon 不可用（%v；原文：%s）",
			err, lastLine(string(out))))
	}
	if out, err := exec.Command(docker, "image", "inspect", "--format", "{{.Id}}", realContainerImage).CombinedOutput(); err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：本机无 %s 镜像（%v；原文：%s）；复现命令 `docker pull %s`",
			realContainerImage, err, lastLine(string(out)), realContainerImage))
	}

	name := fmt.Sprintf("kore-pg-real-%d-%d", os.Getpid(), time.Now().UnixNano())
	password := randomSecret(t)
	port := freeTCPPort(t)
	t.Cleanup(func() { _ = exec.Command(docker, "rm", "-f", name).Run() })

	runArgs := []string{
		"run", "-d", "--name", name,
		"-e", "POSTGRES_PASSWORD=" + password,
		"-p", fmt.Sprintf("127.0.0.1:%d:5432", port),
		realContainerImage,
	}
	if out, err := exec.Command(docker, runArgs...).CombinedOutput(); err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：%s 容器启动失败（%v；原文：%s）",
			realContainerImage, err, lastLine(string(out))))
	}
	if err := waitPostgresReady(docker, name, realContainerReadyBudget); err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：%s 未在 %s 内就绪（%v）；复现命令 `docker logs %s`",
			realContainerImage, realContainerReadyBudget, err, name))
	}

	// 配置口径：PsqlBin 留空 → 生产 Client 走「本机 psql 优先、否则 docker exec」的真实通道；
	// 实例名用 primary 而非 default，避免宿主 PGPASSWORD（内核注入语义）干扰本用例口令。
	//
	// 端口要跟着实际通道走：本机有 psql 时连宿主机发布端口；没有 psql 走 docker exec 时，
	// 容器内地址是 127.0.0.1:5432（dockerTarget 不再依赖已停机后读不到的端口映射）。
	instancePort := 5432
	if _, err := exec.LookPath("psql"); err == nil {
		instancePort = port
	}
	cfg := pgop.Config{
		DockerBin:       docker,
		DockerContainer: name,
		ConnectTimeout:  5 * time.Second,
		QueryTimeout:    10 * time.Second,
		Instances: []pgop.InstanceConfig{
			{Name: "primary", Host: "127.0.0.1", Port: instancePort, User: "postgres", Password: password},
		},
	}
	const queryParams = `{"instance":"primary","sql":"SELECT 1"}`

	// 对照组：容器在跑时方法必须真的成功——排除「一开始就连不上」的假故障。
	raw, perr := pgop.Call("db-postgres.query", json.RawMessage(queryParams), cfg, nil)
	if perr != nil {
		t.Fatalf("容器就绪但对照 query 失败（对照不成立）：%s（%q）", perr.Code, perr.Message)
	}
	var control pgop.QueryResult
	if err := json.Unmarshal(raw, &control); err != nil {
		t.Fatalf("对照组结果不是合法 QueryResult：%v（原文：%s）", err, raw)
	}
	if control.RowCount != 1 || len(control.Rows) != 1 {
		t.Fatalf("对照组 SELECT 1 行数 = %d（rows=%d），期望 1", control.RowCount, len(control.Rows))
	}
	requireEndpoint(t, port, true)

	if out, err := exec.Command(docker, "stop", "-t", realContainerStopGrace, name).CombinedOutput(); err != nil {
		t.Fatalf("docker stop %s 失败：%v（原文：%s）", name, err, lastLine(string(out)))
	}
	if running, err := containerRunning(docker, name); err != nil || running {
		t.Fatalf("docker stop 后容器仍在运行（running=%v，err=%v）", running, err)
	}
	requireEndpoint(t, port, false)

	raw, perr = pgop.Call("db-postgres.query", json.RawMessage(queryParams), cfg, nil)
	requireReadableFailure(t, callOutcome{raw: raw, perr: perr}, pluginapi.E_UPSTREAM)
	if strings.Contains(perr.Message, "超时") {
		t.Fatalf("停机场景落到超时分支（连接拒绝/容器未运行应当立即失败）：%q", perr.Message)
	}
	// 可读性：至少点名失败通道（psql / docker exec）或连接事实，不能是空泛一句话。
	message := perr.Message
	if !strings.Contains(message, "psql") && !strings.Contains(message, "docker exec") &&
		!strings.Contains(message, "connection") && !strings.Contains(message, "连接") {
		t.Fatalf("停机错误未点名通道或连接失败，可读性不足：%q", message)
	}

	t.Logf("真实容器停机证据：%s 容器 %s 已停、127.0.0.1:%d 拒绝 TCP；停机前 SELECT 1 行数=1；"+
		"停机后 db-postgres.query 返回 %s（%q）；结果体为空",
		realContainerImage, name, port, perr.Code, perr.Message)
}

// waitPostgresReady 轮询容器内 TCP 监听（127.0.0.1:5432），直到就绪或超时。
//
// 必须带 -h：官方镜像在 initdb 阶段会先在 Unix socket 上起临时 server，只探 socket
// 的 pg_isready 会在 TCP 尚未监听时就返回 0（实测 1s 假就绪、随后 connection refused）。
func waitPostgresReady(docker, name string, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	var last string
	for time.Now().Before(deadline) {
		if running, err := containerRunning(docker, name); err == nil && !running {
			return fmt.Errorf("容器已退出（State.Running=false）：%s", last)
		}
		out, err := exec.Command(docker, "exec", name, "pg_isready",
			"-h", "127.0.0.1", "-p", "5432", "-U", "postgres", "-d", "postgres").CombinedOutput()
		if err == nil {
			return nil
		}
		last = lastLine(string(out))
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("等待 TCP 就绪超时；最后一次输出：%s", last)
}

// containerRunning 读取容器运行状态。
func containerRunning(docker, name string) (bool, error) {
	out, err := exec.Command(docker, "inspect", "--format", "{{.State.Running}}", name).Output()
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

// requireEndpoint 断言 127.0.0.1:port 是否接受 TCP 连接（停机前后各做一次对照）。
func requireEndpoint(t *testing.T, port int, want bool) {
	t.Helper()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if want {
		if err != nil {
			t.Fatalf("容器运行中但 %s 不接受 TCP：%v", addr, err)
		}
		_ = conn.Close()
		return
	}
	if err == nil {
		_ = conn.Close()
		t.Fatalf("容器已停机但 %s 仍接受 TCP", addr)
	}
}

// freeTCPPort 取一个当前空闲的 127.0.0.1 端口给容器映射用。
func freeTCPPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请空闲端口失败：%v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("释放探测端口失败：%v", err)
	}
	return port
}

// randomSecret 生成一次性随机口令：容器是临时件，口令不落盘、不进日志。
func randomSecret(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("生成随机口令失败：%v", err)
	}
	return hex.EncodeToString(buf)
}
