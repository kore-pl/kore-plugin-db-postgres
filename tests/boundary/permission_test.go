package boundary

// 权限边界（permission / unauthorized / 只读 read-only）——本文件覆盖 db-postgres 的
// 双层授权面：
//  1. 插件侧纵深防御：manifest 未声明 system:admin 时所有写方法必须 E_UNAUTHORIZED；
//  2. 对象级保护：系统库（postgres/template0/template1）与保留角色（pg_ 前缀、postgres）
//     的删除/改密必须先于 confirm 被 E_UNAUTHORIZED 拒绝，保证任何参数组合都删不掉。
//
// 判据要求：拒绝必须是精确错误码，且用 fakeExecutor 计数证明副作用没有发生。

import (
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestPermissionWriteMethodsRequireAdmin 覆盖无 system:admin 时写方法全部拒绝。
func TestPermissionWriteMethodsRequireAdmin(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(false)

	writes := []struct{ method, params string }{
		{"db-postgres.exec", `{"instance":"main","sql":"UPDATE t SET x=1","confirm":true}`},
		{"db-postgres.createDatabase", `{"instance":"main","name":"newdb"}`},
		{"db-postgres.dropDatabase", `{"instance":"main","name":"olddb","confirm":true}`},
		{"db-postgres.createUser", `{"instance":"main","user":"newuser"}`},
		{"db-postgres.dropUser", `{"instance":"main","user":"olduser","confirm":true}`},
		{"db-postgres.grant", `{"instance":"main","user":"u","database":"app","privileges":["CONNECT"]}`},
		{"db-postgres.changePassword", `{"instance":"main","user":"u","password":"newpass"}`},
	}
	for _, w := range writes {
		w := w
		t.Run(w.method, func(t *testing.T) {
			// 顺序执行：本组末尾要断言「零副作用」，并行子用例会在父用例返回后才跑。
			callErr(t, cfg, exec, w.method, w.params, pluginapi.E_UNAUTHORIZED)
		})
	}

	// 并行子用例尚未执行，此处读到的是本用例此前 0 次真实副作用。
	if exec.grantCount() != 0 || exec.createDBCalls != 0 || exec.dropDBCalls != 0 ||
		exec.createUserCall != 0 || exec.dropUserCalls != 0 || exec.passwordCalls != 0 {
		t.Fatalf("无 admin 的写方法不应触达执行面")
	}
}

// TestPermissionReadOnlyWithoutAdmin 覆盖只读方法在无 system:admin 时仍然放行。
func TestPermissionReadOnlyWithoutAdmin(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(false)

	reads := []struct{ method, params string }{
		{"db-postgres.query", `{"instance":"main","sql":"SELECT 1"}`},
		{"db-postgres.instances", `{}`},
		{"db-postgres.databases", `{"instance":"main"}`},
		{"db-postgres.status", `{"instance":"main"}`},
		{"db-postgres.slowlog", `{"instance":"main"}`},
	}
	for _, r := range reads {
		r := r
		t.Run(r.method, func(t *testing.T) {
			t.Parallel()
			callOK(t, cfg, exec, r.method, r.params)
		})
	}
}

// TestPermissionProtectedDatabase 覆盖系统库保护的失败关闭行为（大小写变体也必须拒绝）。
func TestPermissionProtectedDatabase(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	for _, name := range []string{"postgres", "template0", "template1", "Postgres", "TEMPLATE1"} {
		name := name
		t.Run("db="+name, func(t *testing.T) {
			// 顺序执行：本组末尾要断言「零副作用」。
			// 即便 confirm=true、instance 合法，系统库删除也必须先被 E_UNAUTHORIZED 拦下。
			callErr(t, cfg, exec, "db-postgres.dropDatabase",
				`{"instance":"main","name":`+mustJSON(t, name)+`,"confirm":true}`, pluginapi.E_UNAUTHORIZED)
		})
	}
	if exec.dropDBCalls != 0 {
		t.Fatalf("系统库保护失败：DropDatabase 被调用 %d 次", exec.dropDBCalls)
	}
}

// TestPermissionProtectedRoles 覆盖保留角色（pg_ 前缀 / postgres）的删除与改密保护。
func TestPermissionProtectedRoles(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	for _, user := range []string{"postgres", "pg_reader", "PG_Reader", "postgres"} {
		user := user
		t.Run("drop="+user, func(t *testing.T) {
			// 顺序执行：本组末尾要断言「零副作用」。
			callErr(t, cfg, exec, "db-postgres.dropUser",
				`{"instance":"main","user":`+mustJSON(t, user)+`,"confirm":true}`, pluginapi.E_UNAUTHORIZED)
		})
	}
	callErr(t, cfg, exec, "db-postgres.changePassword",
		`{"instance":"main","user":"postgres","password":"x"}`, pluginapi.E_UNAUTHORIZED)
	callErr(t, cfg, exec, "db-postgres.createUser",
		`{"instance":"main","user":"pg_super","password":"x"}`, pluginapi.E_UNAUTHORIZED)

	if exec.dropUserCalls != 0 || exec.passwordCalls != 0 || exec.createUserCall != 0 {
		t.Fatalf("保留角色保护失败：drop=%d password=%d create=%d",
			exec.dropUserCalls, exec.passwordCalls, exec.createUserCall)
	}

	// 对照：非保留角色在 confirm 缺失时是参数错误（E_INVALID），不是权限拒绝。
	callErr(t, cfg, exec, "db-postgres.dropUser",
		`{"instance":"main","user":"appuser"}`, pluginapi.E_INVALID)
}

// TestPermissionLongRoleNameNotProtected 覆盖 63 字节长的普通角色名不被前缀规则误杀。
func TestPermissionLongRoleNameNotProtected(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	user := strings.Repeat("u", 63)
	callOK(t, cfg, exec, "db-postgres.dropUser",
		`{"instance":"main","user":`+mustJSON(t, user)+`,"confirm":true}`)
	if exec.dropUserCalls != 1 {
		t.Fatalf("63 字节普通角色应放行，实际触达 %d 次", exec.dropUserCalls)
	}
}
