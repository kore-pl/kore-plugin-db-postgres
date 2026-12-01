package pgop

import (
	"encoding/json"
	"strings"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 索引 DDL 走两级确认 + system:admin 审计；schema 必须显式且非系统命名空间。

// callCreateIndex 处理 db-postgres.createIndex。
func callCreateIndex(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p createIndexParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeWriteTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Table); err != nil {
		return nil, invalid(err.Error())
	}
	if err := validateTableName(p.Name); err != nil {
		return nil, invalid(err.Error())
	}
	method := strings.ToLower(strings.TrimSpace(p.Method))
	if method == "" {
		method = "btree"
	}
	if _, ok := indexMethods[method]; !ok {
		return nil, invalid("请检查 method 参数，仅支持 btree/hash/gin/gist/spgist/brin")
	}
	expected := "CREATE INDEX"
	if p.Unique {
		expected = "CREATE UNIQUE INDEX"
	}
	if perr := requireDDLConfirm(p.Confirm, p.ConfirmText, expected, p.AuditNote); perr != nil {
		return nil, perr
	}
	// 必须用 !isNilError 而不是 err != nil：执行面的 *OpError 成功时是 (*OpError)(nil)，
	// 装进 error 接口后 err != nil 为真（类型化 nil），会把成功当失败交给 classify；
	// classify 又把类型化 nil 判成 nil 返回 (nil, nil)，调用方拿到**既无 result 也无 error 的空帧**
	// （r195 真机原始响应 {"type":"response","id":"i2","req_id":"r2"}）。同仓 admin.go/callExec 均用 !isNilError。
	if err := exec.CreateIndex(ic, db, schema, p.Table, p.Name, p.Columns, p.Unique, method); !isNilError(err) {
		return nil, classify(err)
	}
	return encode(IndexChangeResult{
		Instance: ic.Name, Database: db, Schema: schema, Name: p.Name,
		Operation: "create_index", Executed: true, AuditNote: p.AuditNote,
	})
}

// callDropIndex 处理 db-postgres.dropIndex。
func callDropIndex(raw json.RawMessage, cfg Config, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p dropIndexParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	ic, db, schema, perr := normalizeWriteTarget(cfg, p.Instance, p.Database, p.Schema)
	if perr != nil {
		return nil, perr
	}
	if err := validateTableName(p.Name); err != nil {
		return nil, invalid(err.Error())
	}
	if perr := requireDDLConfirm(p.Confirm, p.ConfirmText, "DROP INDEX", p.AuditNote); perr != nil {
		return nil, perr
	}
	// 同 callCreateIndex：类型化 nil 会产出空帧，必须用 !isNilError 判定。
	if err := exec.DropIndex(ic, db, schema, p.Name); !isNilError(err) {
		return nil, classify(err)
	}
	return encode(IndexChangeResult{
		Instance: ic.Name, Database: db, Schema: schema, Name: p.Name,
		Operation: "drop_index", Executed: true, AuditNote: p.AuditNote,
	})
}
