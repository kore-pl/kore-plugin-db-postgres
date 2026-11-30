package boundary

// 资源耗尽边界（上限 / 配额 / exhaust）——本文件覆盖 db-postgres 对「资源上限」的处理：
// 可拒绝的上限必须精确拒绝（SQL 字节预算、标识符字节、口令字节、行数上限、授权条数），
// 可透传的上限必须原样交给执行面（不静默下调），避免一次调用把宿主内存或连接打爆。

import (
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// sqlWithBytes 构造长度精确为 n 字节的合法只读语句（尾部注释吸收填充）。
func sqlWithBytes(n int) string {
	const prefix = "SELECT 1 -- "
	return prefix + strings.Repeat("x", n-len(prefix))
}

// TestResourceSQLByteBudget 覆盖单条 SQL 的 64 KiB 字节预算：恰好 64 KiB 放行，多 1 字节拒绝。
func TestResourceSQLByteBudget(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	const maxSQL = 64 * 1024
	exact := sqlWithBytes(maxSQL)
	if len(exact) != maxSQL {
		t.Fatalf("构造语句长度不符：%d", len(exact))
	}
	callOK(t, cfg, exec, "db-postgres.query",
		`{"instance":"main","sql":`+mustJSON(t, exact)+`}`)

	tooLong := sqlWithBytes(maxSQL + 1)
	callErr(t, cfg, exec, "db-postgres.query",
		`{"instance":"main","sql":`+mustJSON(t, tooLong)+`}`, pluginapi.E_INVALID)

	if q, _ := exec.snapshot(); q != 1 {
		t.Fatalf("期望只有恰好 64 KiB 的语句触达执行面 1 次，实际 %d 次", q)
	}
}

// TestResourcePasswordByteBudget 覆盖口令 1024 字节上限与 NUL 拒绝（口令只进 stdin）。
func TestResourcePasswordByteBudget(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	callOK(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"appuser","password":`+mustJSON(t, strings.Repeat("p", 1024))+`}`)
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"appuser","password":`+mustJSON(t, strings.Repeat("p", 1025))+`}`, pluginapi.E_INVALID)
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"appuser","password":"ab\u0000cd"}`, pluginapi.E_INVALID)

	if exec.createUserCall != 1 {
		t.Fatalf("期望只有 1024 字节口令放行 1 次，实际 %d 次", exec.createUserCall)
	}
}

// TestResourceIdentifierByteBudget 覆盖标识符 63 字节上限的边界内侧透传。
func TestResourceIdentifierByteBudget(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	const maxIdent = 63
	name := strings.Repeat("r", maxIdent)
	callOK(t, cfg, exec, "db-postgres.createDatabase",
		`{"instance":"main","name":`+mustJSON(t, name)+`}`)
	callOK(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":`+mustJSON(t, name)+`}`)
	if exec.createDBCalls != 1 || exec.createUserCall != 1 {
		t.Fatalf("63 字节标识符应放行：db=%d user=%d", exec.createDBCalls, exec.createUserCall)
	}

	// 64 字节在参数校验阶段拒绝（不触达执行面）。
	callErr(t, cfg, exec, "db-postgres.createDatabase",
		`{"instance":"main","name":`+mustJSON(t, strings.Repeat("r", 64))+`}`, pluginapi.E_INVALID)
	if exec.createDBCalls != 1 {
		t.Fatalf("64 字节库名不应触达执行面，实际 %d 次", exec.createDBCalls)
	}
}

// TestResourceQueryRowCeiling 覆盖 query 行数上限 1000 的透传（执行面收到精确 limit）。
func TestResourceQueryRowCeiling(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	callOK(t, cfg, exec, "db-postgres.query",
		`{"instance":"main","sql":"SELECT 1","limit":1000}`)
	if got := exec.lastQueryLimit(); got != 1000 {
		t.Fatalf("limit 上限未原样透传：%d", got)
	}
	// 上限 +1 在参数校验阶段拒绝（不触达执行面）。
	callErr(t, cfg, exec, "db-postgres.query",
		`{"instance":"main","sql":"SELECT 1","limit":1001}`, pluginapi.E_INVALID)
	if got := exec.lastQueryLimit(); got != 1000 {
		t.Fatalf("越界 limit 不应触达执行面，最后收到的仍是 %d", got)
	}
}

// TestResourceExecRowCeiling 覆盖 exec 固定结果行预算（maxExecRows=100）的透传。
func TestResourceExecRowCeiling(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	callOK(t, cfg, exec, "db-postgres.exec",
		`{"instance":"main","sql":"UPDATE t SET x=1 RETURNING *","confirm":true}`)
	if got := exec.lastExecLimit(); got != 100 {
		t.Fatalf("exec 结果行预算应为 100，实际 %d", got)
	}
}

// TestResourceGrantPrivilegeCap 覆盖授权条数上限 8：8 条放行并归一化，9 条拒绝。
func TestResourceGrantPrivilegeCap(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	eight := `["CONNECT","CREATE","TEMP","TEMPORARY","ALL","connect","create","temp"]`
	callOK(t, cfg, exec, "db-postgres.grant",
		`{"instance":"main","user":"appuser","database":"app","privileges":`+eight+`}`)
	got := exec.privilegesList()[0]
	// 归一化去重后只剩 4 个规范值（CONNECT/CREATE/TEMPORARY/ALL）。
	if len(got) != 4 {
		t.Fatalf("8 条输入归一化后应为 4 个规范值，实际 %v", got)
	}

	nine := `["CONNECT","CREATE","TEMP","TEMPORARY","ALL","CONNECT","CREATE","TEMP","TEMPORARY"]`
	callErr(t, cfg, exec, "db-postgres.grant",
		`{"instance":"main","user":"appuser","database":"app","privileges":`+nine+`}`, pluginapi.E_INVALID)
	if exec.grantCount() != 1 {
		t.Fatalf("9 条授权不应触达执行面，实际 %d 次", exec.grantCount())
	}
}
