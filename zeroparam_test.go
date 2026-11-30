package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/pengtang1024/kore-plugin-db-postgres/internal/plugincfg"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// TestConfigSetZeroParamWrite 是 G-33 判据 A1（写操作零参数不得返回 E_INVALID）的
// in-process 回归证明。
//
// 为什么选 config.set 而不是六个域名写方法（诚实口径）：
//   - info.json 把 db-postgres.config.set 声明为 system:admin，是真正的写方法；
//   - createDatabase / dropDatabase / createUser / dropUser / grant / changePassword
//     都有不可约的必填目标（name / user / database，删类还要求 confirm=true）。
//     对它们传 {} 回 E_INVALID「缺少必填参数 name/user」是正确且带行动指引的行为；
//     猜一个库名/账号让空参成功，等于写到用户没指定的目标，那才是 UX 事故；
//   - config.set 的零参数语义天然成立：{"values":{}} 表示「没有任何配置项要修改」，
//     仍是一次真实写（读旧值 → 合并空 patch → 校验 → 0600 原子写回 config.json），
//     幂等且不会写到用户未指定的目标。
//
// 全程 in-process、fake 级替身：dispatch() 直调（与真实请求同一入口）；
// 状态目录与内存配置由仓内现有 testConfig(t) 替身提供（t.TempDir + plugincfg.Store），
// 不连 PostgreSQL、不执行 psql/docker、不联网、不需要 root（G-29）。
func TestConfigSetZeroParamWrite(t *testing.T) {
	for _, method := range []string{"db-postgres.config.set", "config.set"} {
		t.Run(method, func(t *testing.T) {
			cfg := testConfig(t) // 隔离状态目录 + 默认实例；cfg.client 为 nil，写路径不会用到它
			configPath := filepath.Join(cfg.stateDir, plugincfg.ConfigFileName)
			if _, err := os.Stat(configPath); !os.IsNotExist(err) {
				t.Fatalf("前置状态不干净：隔离目录已有配置文件: %v", err)
			}

			request := &pluginapi.Request{
				Type:   pluginapi.TypeRequest,
				ID:     "zp-" + method,
				ReqID:  "zp-" + method,
				Method: method,
				Params: json.RawMessage(`{"values":{}}`), // 零参数：没有任何配置项要设置
			}
			response, shutdown := dispatch(request, cfg, testLogger())
			if shutdown {
				t.Fatal("零参数写操作不应触发 kore.shutdown")
			}
			if response == nil {
				t.Fatal("dispatch 返回 nil 响应")
			}
			if response.Error != nil {
				if response.Error.Code == pluginapi.E_INVALID {
					t.Fatalf("零参数写返回 E_INVALID（违反 G-33 A1）: %s", response.Error.Message)
				}
				t.Fatalf("零参数写返回不允许的错误: code=%s message=%s",
					response.Error.Code, response.Error.Message)
			}

			var result plugincfg.SetResult
			if err := json.Unmarshal(response.Result, &result); err != nil {
				t.Fatalf("解析零参数写结果失败: %v (%s)", err, response.Result)
			}
			if !result.Saved || !result.Applied {
				t.Fatalf("零参数写应幂等成功 saved=true/applied=true，实际 %+v", result)
			}

			// 证明执行面真的跑过：空 patch 也经 Store.Write 原子落盘到隔离目录，
			// 而不是被参数校验挡回后回了个空成功。
			info, err := os.Stat(configPath)
			if err != nil {
				t.Fatalf("零参数写未落盘到隔离的 KORE_STATE_DIR: %v", err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("配置文件权限=%o，期望 600", perm)
			}
			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatalf("读取落盘配置失败: %v", err)
			}
			var written fileValues
			if err := strictDecode(raw, &written); err != nil {
				t.Fatalf("落盘配置不是合法 fileValues: %v (%s)", err, raw)
			}
			if written.Host != defaultHost || written.Port != defaultPort ||
				written.User != defaultUser || written.PasswordEnv != defaultPasswordEnv {
				t.Fatalf("空 patch 应保留默认连接参数，实际 %+v", written)
			}
			// 内存态同步从 default 切到 file，下一次调用立即使用新值。
			if cfg.source != plugincfg.SourceFile {
				t.Fatalf("config.set 后 source=%q，期望 file", cfg.source)
			}
		})
	}
}
