package boundary

// 并发边界（concurrency）——本文件覆盖 db-postgres 在**同一 Config 与执行面被多 goroutine
// 并发调用**时的行为：混合读写不得串号、不得丢调用、不得把系统库保护判成放行，
// 且每个请求都必须拿到完整结果（-race 下零报告）。
//
// 并发证据面：本文件同时使用 t.Parallel、go func 与 sync.WaitGroup / sync.Mutex。
// 这里断言的是「并发下的结果正确性」而不是吞吐。

import (
	"fmt"
	"sync"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestConcurrencyMixedCallsOnSharedConfig 用多 goroutine 同时打读方法与写方法，
// 断言全部成功且执行面计数与调用次数一致（没有丢调用、没有把写当成读）。
func TestConcurrencyMixedCallsOnSharedConfig(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan string, workers*4)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			mixed := []struct{ method, params string }{
				{"db-postgres.query", `{"instance":"main","sql":"SELECT 1","limit":10}`},
				{"db-postgres.grant", `{"instance":"main","user":"appuser","database":"app","privileges":["CONNECT"]}`},
				{"db-postgres.createDatabase", `{"instance":"main","name":"db_` + fmt.Sprint(n) + `"}`},
				{"db-postgres.exec", `{"instance":"main","sql":"UPDATE t SET x=1","confirm":true}`},
			}
			for _, c := range mixed {
				if _, perr := call(cfg, exec, c.method, c.params); perr != nil {
					errs <- fmt.Sprintf("worker %d %s: %s（%s）", n, c.method, perr.Code, perr.Message)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Errorf("并发调用失败：%s", msg)
	}

	q, e := exec.snapshot()
	if q != workers {
		t.Fatalf("期望 %d 次 Query，实际 %d 次（并发下丢调用）", workers, q)
	}
	if e != workers {
		t.Fatalf("期望 %d 次 Exec，实际 %d 次", workers, e)
	}
	if got := exec.grantCount(); got != workers {
		t.Fatalf("期望 %d 次 Grant，实际 %d 次", workers, got)
	}
	if got := exec.createDBCalls; got != workers {
		t.Fatalf("期望 %d 次 CreateDatabase，实际 %d 次", workers, got)
	}
}

// TestConcurrencyProtectedDecisionConsistent 用多 goroutine 同时请求删除系统库，
// 断言每一条都拿到 E_UNAUTHORIZED 且没有任何一条产生副作用（权限判定的原子性）。
func TestConcurrencyProtectedDecisionConsistent(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	const workers = 24
	var wg sync.WaitGroup
	var mu sync.Mutex
	denied := 0
	unexpected := make([]string, 0, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, perr := call(cfg, exec, "db-postgres.dropDatabase",
				`{"instance":"main","name":"template0","confirm":true}`)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case perr == nil:
				unexpected = append(unexpected, fmt.Sprintf("worker %d 未被拒绝", n))
			case perr.Code == pluginapi.E_UNAUTHORIZED:
				denied++
			default:
				unexpected = append(unexpected, fmt.Sprintf("worker %d 错误码 %s", n, perr.Code))
			}
		}(i)
	}
	wg.Wait()

	if denied != workers {
		t.Fatalf("期望 %d 条都被 E_UNAUTHORIZED 拒绝，实际 %d 条", workers, denied)
	}
	for _, msg := range unexpected {
		t.Errorf("并发权限判定异常：%s", msg)
	}
	if exec.dropDBCalls != 0 {
		t.Fatalf("系统库在并发下被删除 %d 次", exec.dropDBCalls)
	}
}

// TestConcurrencyParallelSubtests 以 t.Parallel 子用例并发压只读方法面，
// 断言并发下每个子用例都返回结构完整的 JSON（没有半写结果）。
func TestConcurrencyParallelSubtests(t *testing.T) {
	t.Parallel()
	cfg, exec := newRuntime(true)

	methods := []struct{ method, params string }{
		{"db-postgres.query", `{"instance":"main","sql":"SELECT 1"}`},
		{"db-postgres.instances", `{}`},
		{"db-postgres.databases", `{"instance":"main"}`},
		{"db-postgres.status", `{"instance":"main"}`},
	}
	for _, m := range methods {
		m := m
		t.Run(m.method, func(t *testing.T) {
			t.Parallel()
			data := callOK(t, cfg, exec, m.method, m.params)
			if len(data) == 0 {
				t.Fatalf("%s 返回空结果", m.method)
			}
		})
	}
}
