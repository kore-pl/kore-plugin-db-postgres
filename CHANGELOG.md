# Changelog

## [Unreleased]

## [0.11.1] - 2026-12-24

- 抬 `requires_kore` 上界至 `<0.3.0`，兼容内核 0.2.0；按 RELEASE.md §1 因 `info.json` 改变 dist sha 做 patch bump。

## 0.11.0 (2026-12-06)

**软件包卸载**，`0.10.0 → 0.11.0`（feat = minor）。

- feat(包卸载): 新增 `package.uninstall`，经内核 root-action 执行 `apt-get remove -y` / `dnf remove -y`，**保留数据目录**（卸载软件不等于删库）
- feat(回读校验): 卸载后回读包版本，仍处于已安装状态即 `E_UPSTREAM`——不把「命令退出 0」当作已生效；未安装时 `E_NOTFOUND`，不执行任何动作
- chore(能力面): `info.json` 新增 `db-postgres.package.uninstall`（`system:admin`）与两条 root_actions `pkg-apt-remove` / `pkg-dnf-remove`；`info.json` / `manifest.json` 升至 0.11.0
- test: 覆盖成功卸载 / 未安装拒绝 / `package.install` 拒绝已安装三种路径

## 0.10.0 (2026-12-04)

**跨大版本升级**，`0.9.0 → 0.10.0`（feat = minor）。

- feat(集群升级): 新增 `cluster.upgradePlan`（只读）/ `cluster.upgrade`；执行 `pg_upgradecluster` 后用 `pg_lsclusters` 回读集群在线状态
- feat(失败回退): 升级失败时尽力 `pg_dropcluster` + `pg_ctlcluster` 回退，结果经 `rolled_back` / `rollback_detail` 如实返回
- feat(目标集群清理): 安装新主版本包通常会自动创建空的目标集群，`pg_upgradecluster` 会因此拒绝；`reset_target=true` 时先按受控形状删除目标集群再升级，未确认则阻断（commit `ca1b9f9`）
- chore: `info.json` / `manifest.json` 升至 0.10.0，新增 3 条 pg 工具 root_actions

## 0.9.0 (2026-12-04)

**软件包安装与主版本内升级**，`0.8.0 → 0.9.0`（feat = minor）。

- feat(包管理): 新增 `package.plan`（只读）/ `package.install` / `package.upgrade`
- feat(安装语义): 首次安装默认元包（apt `postgresql` / dnf `postgresql-server`）；`package.install` 遇已安装返回 `E_INVALID`，引导改用 upgrade
- feat(升级边界): 只允许升级已安装的版本化主版本包；元包或跨大版本返回 `E_UNSUPPORTED`，跨大版本指向 `cluster.upgrade`
- feat(回读校验): 执行走内核 root-action，执行后回读 dpkg/rpm 版本，未变化不伪造成功
- chore: `info.json` / `manifest.json` 升至 0.9.0，新增 6 条 root_actions

## 0.8.0 (2026-12-04)

**生命周期面补齐（对标校正）**，`0.7.1 → 0.8.0`（feat = minor）。

- feat(实例生命周期): 新增 `server.start` / `stop` / `restart` / `reload` / `enable` / `disable`。低权插件经内核 root-action 通道执行 `systemctl <verb> <unit>`，unit 由实例 `service` 字段或 `KORE_PG_SERVICE` 指定，未指定时按 `postgresql`/`postgres` 与版本化单元探测；受保护单元在插件侧与内核形状层双重拒绝
- feat(回读校验): 每个启停动作后回读 `systemctl is-active` / `is-enabled`，期望状态不符即 `E_UPSTREAM`
- feat(日志排查): 新增 `server.logs`（`journalctl -u <unit> -n <lines>`，只读，条数上限 1000）
- chore(定位校正): 数据内容方法（`query`/`tables`/行编辑/`explain` 等）保留为次级数据工作台，不参与软件生命周期对标；插件核心对象改为 PostgreSQL 软件与实例
- chore: 版本 `0.7.1 → 0.8.0`，`info.json` / `manifest.json` 同步；`requires_kore` 提升到 `>=0.1.15 <0.2.0`，新增 6 条 `systemctl-*` root_actions

## 0.7.1 (2026-12-01)

独立 verifier（[agent:db-e2e-verify]，见 `kore/.agents/verify/db-e2e-verify.md`）在真机上抓到
0.7.0 的 3 处缺陷，本轮按「先复现 → 再修 → 补回归 → 回退反证」逐条收口。**本版吸收前 owner
（[agent:dbpg-fix2]）中断时留在工作区、尚未提交的修复实现**，并补齐回归断言与发版。

- fix(indexddl): `createIndex`/`dropIndex` 成功时返回**空帧**（原始响应
  `{"type":"response","id":"i2","req_id":"r2"}`，无 `result` 无 `error`）。根因是执行面成功时返回
  `(*OpError)(nil)` 装进 `error` 接口形成类型化 nil，`indexddl.go:42/67` 用 `err != nil` 判断为真 →
  成功被当失败交给 `classify`，`classify` 又用 `isNilError` 判成 nil 返回 `(nil, nil)`。改为
  `!isNilError(err)`，与同仓 `admin.go` / `callExec` 同口径；真实错误仍照常映射为协议错误码。
- fix(indexes): `indexes.primary` **恒为 false**。旧实现用 `strings.Contains(indexdef, "PRIMARY KEY")`
  判断主键，但 PG 的 `pg_indexes.indexdef` 对主键写作 `CREATE UNIQUE INDEX orders_pkey ON …`，
  该字符串**从不出现**。改为 JOIN `pg_index` / `pg_class` 直取目录真值 `indisunique` / `indisprimary`
  （`::text` 后由 `parsePgBool` 显式解析，解析失败报 `E_INTERNAL` 而不是静默当 false），
  `unique` 同步改用 `indisunique` 而非文本推断。
- fix(instance): 表操作面（`tables`/`tableRows`/`insertRow`/`updateRow`/`deleteRow`/`describeTable`/
  `indexes`/`createIndex`/`dropIndex`/`explain`/`slowlogConfig`/`slowlogEntries`）与 `exec` 强制
  `instance` 必填，而 backup/restore 允许缺省回落 default —— 同一插件两套语义。统一走
  `resolveInstance`：显式名字优先 → default → 唯一实例 → 多实例才要求显式指定；未知实例名仍是
  `E_NOTFOUND`，多实例缺省仍是 `E_INVALID`（语义不放松）。
- test(regress): 新增 `internal/pgop/indexregress_test.go`，用**类型化 nil** 的假执行面复现空帧
  （`TestIndexDDLTypedNilReturnsResult`）、真错仍失败（`TestIndexDDLRealErrorStillFails`）、
  `primary` 取目录真值与 SQL 断言（`TestIndexesPrimaryFromCatalog`）、非法布尔值不静默
  （`TestIndexesBadBoolSurfacesError`）、instance 缺省回落与不放松（`TestTableOpsInstanceDefaultsToDefault`）。
- test(e2e): `tests/e2e/tableops_e2e_test.go` 原先对 createIndex/dropIndex 只做 `mustOK`（空帧也算过），
  正是缺陷漏网的原因。新增 `assertIndexChange`（强制 `result.operation` 精确匹配 + `executed:true` +
  result 非空）、`decodeIndexes`/`assertIndexFlags`（`orders_pkey` unique/primary=true、
  `idx_orders_name` false/false 两种真值）、以及省略 `instance` 回显 `default` 的用例。
- test(mutate): 反证已做——回退三处修复后断言逐条变红：`indexddl.go` 回退 → 单测
  「createIndex 返回空帧（无 result）」+ 真机 E2E STEP6 空帧；`tables.go` 回退 →
  「orders_pkey primary/unique=false/true」；`exec.go`+`tables.go` 回退 → `E_INVALID: 请填写必填参数 instance`。
  还原后全绿。
- test(verify): 真机 `postgres:16`（`kore-pg-test`，15432）E2E 4/4 PASS（backup/restore、只读链路、
  业务库选库、表操作全链路），fault 默认 7 PASS + 5 门控 SKIP、`KORE_REAL_FAULT=1` 真跑 12/12 PASS。

## 0.7.0 (2026-12-01)

- fix(tableops): 收口前 owner（task-194）未提交实现的 7 处真实缺陷，均先用真实
  PostgreSQL 16 复现再修，并逐条补回归：
  - `createIndex`/`dropIndex` 固定连维护库 `postgres`，对业务库建索引报
    `relation ... does not exist`（跨库 DDL）；改为把调用方 `database` 一路带到执行面，并要求显式 schema。
  - 三种行写操作的 `affected` 恒为 0：psql 在 `--csv` 下对无 `RETURNING` 的 DML 不产生输出行，
    旧实现读 `RowCount` 永远是 0；改为 `<dml> RETURNING 1` 的 CTE + `count(*)` 精确计数。
  - 全 `is_null` 的 INSERT 生成 `EXECUTE kore_stmt()`（空括号是 syntax error）；零参数改为 `EXECUTE kore_stmt`。
  - `describeTable` 的 `columns` 恒为空：psql 把 boolean 渲染成 `t`/`f`，反序列化进 Go `bool` 失败后
    整行被 `continue` 静默丢弃；改为 SQL 侧 `::text` + 显式 `t/f/true/false` 解析，解析失败报错不静默。
  - `describeTable` 的外键目标错取本表：`foreign_schema`/`foreign_table` 用了本表别名，
    实测 `ord2_cid_fkey` 返回 `ord2`（应为 `customers`）；改用 `fcl`/`fns` 别名。
  - `slowlogConfig.current_ms` 丢单位：`'2min'` 解析成 2、`'1h'` 解析成 1；改为按 PG 时间单位表换算。
  - `tableRows` 的 `page`/`page_size` 默认值从未生效（`_ = defaultSize` 死代码），省略即报错；
    改为 0 表示省略走默认值（与 db-mysql 同口径），仅真正越界才拒绝。
- test(e2e): 新增 `tests/e2e/tableops_e2e_test.go` 真机全链路（建临时库 → 建表 → insertRow →
  tableRows 分页/where → updateRow 回读 → createIndex → explain 真实计划 → dropIndex → deleteRow → 导出），
  以及 7 处缺陷各自的单元回归（含变异验证：回退修复后断言必红）。
- test(fault): 真实故障套件 12 项在 `KORE_REAL_FAULT=1` 下全部真跑通过（0 skip）。


- feat(tableops): 补齐 P0-1/2/3/5 后端能力，新增 12 个方法：`tables`（显式/多 schema）、
  `tableRows`（结构化 where/order + page/page_size + count）、`insertRow`/`updateRow`/`deleteRow`
  （按主键参数化 DML）、`describeTable`、`indexes`、`createIndex`/`dropIndex`、
  `explain`（仅 SELECT/EXPLAIN/WITH 前缀）、`slowlogConfig`/`slowlogEntries`（pg_stat_statements 可用状态 + ms 单位）。
- security: 标识符白名单 + quoteIdentifier 双防线；pg_catalog / information_schema / pg_* 系统 schema 禁写；
  where/order 结构化表达（不接受裸 SQL 片段）；值全部走 `$n` 参数化 PREPARE/EXECUTE；分页上限 500/100。
- auth: 所有新增写方法要求 `system:admin` + `confirm=true` + `audit_note`；DDL 额外要求 `confirm_text`
  短语；`info.json` 新增 `methods` 完整清单与 `method_capabilities` 分级。
- chore(release): 版本 bump 0.6.1 → 0.7.0（新增能力，minor）；README / manifest / dist 同步。

## 0.6.1 (2026-11-30)

- test(boundary): 新增 `tests/boundary/` 五个文件（公共夹具 + 异常输入 / 权限 / 资源耗尽 / 并发四类边界），
  覆盖方法名域与 params 形状、只读 SQL 白名单（多语句 / WITH 藏写 / SELECT INTO / 加锁读 / 副作用函数 /
  反斜杠元命令 / COPY PROGRAM）、写入两级确认（data 与 ddl 分级、confirm_text 短语）、标识符 1..63 字节、
  query/exec 行数上限、镜像口令 1024 字节、grant 权限白名单与 8 项上限、系统库与保留角色保护、
  无 system:admin 时写方法全量 E_UNAUTHORIZED；含 `t.Parallel`、`go func`、`sync.WaitGroup` 并发证据。
- chore(depth_level): `basic` → `production`，补齐 G-20 判据①要求的边界用例（fault 已达标）。
- chore(release): 版本 bump 0.6.0 → 0.6.1（仅测试与深度等级，patch）。

## 0.6.0 (2026-11-27)

- feat: **补齐业务库选库能力**（此前 `defaultDatabase=postgres` 让所有 query/exec 固定在维护库，
  用户管理业务库 myapp 时看不到也写不进——PG 无跨库限定名、sqlguard 又拒 `\connect`/多语句，
  与 db-mysql 的选库能力形成真实对标差距）。`db-postgres.query` / `db-postgres.exec` 新增可选
  `database` 入参：非空须过 `ValidateDatabaseName` 白名单（`^[a-zA-Z0-9_]{1,63}$`），再经
  `targetFor/dockerTarget` 构造 `psql -d <database>` 目标；空串/缺省回落维护库 postgres，老调用不变。
  psql 元命令禁令 / 多语句拒绝 / 两级确认 / 64 KiB 与副作用函数白名单全部不变；
  **query 仍为 system:read、exec 仍为 system:admin，不放宽能力**。
  instances/status/databases/slowlog 是实例级元数据，仍走维护库、不接 database 参数。
- fix(web): 数据库页点库后，PG 的只读控制台 / 表列表 / 表结构查询与 SQL 写入面板都带
  `database=S.selectedDb`（`web/db.js` + `web/db-postgres.js`），表列表与结构 SQL 追加
  `table_catalog` / `table_schema` 过滤到所选库；写入面板用实时 getter 跟随点选，不新增一级控件。
- security: database 参数在方法层 + 执行面双重校验白名单，非法库名（引号/分号/空白/选项前缀/
  超长）返回 E_INVALID 且不触达 psql argv；口令仍只走 PGPASSWORD / stdin 首行，不进 argv。
- test: 新增 query/exec 的 database 透传 / 缺省回落 / 注入拒绝单测，client 目标构造与
  psql `-d myapp` argv 断言，E2E 补 `TestRealPostgresBusinessDb`（业务库读写 + 缺省回落 + 非法名）；
  capability/methods 期望表保持 query=read / exec=admin 不变。
- chore(release): 版本 bump 0.5.0 → 0.6.0（新增能力，minor）；dist 重打 + 索引四处同步重签。

## 0.5.0 (2026-11-27)

- feat: **新增受控写方法 `db-postgres.exec`**（与 db-mysql.exec 对称，补齐 PG 侧对标缺口）——
  写入两级确认 + 白名单 + 结构化结果：data 级（INSERT/UPDATE/DELETE/MERGE）勾 confirm=true 即可；
  ddl 级（DROP/TRUNCATE/ALTER/CREATE/RENAME/GRANT/REVOKE/REINDEX/CLUSTER/VACUUM/ANALYZE/SET/RESET/COMMENT）
  还须手打首两个关键字作为 confirm_text；单条语句 / 64 KiB / NUL / 反斜杠 psql 元命令 / 嵌套块注释
  清洗 / COPY ... PROGRAM 侧信道 / pg_sleep·dblink·pg_read_file 等副作用函数全部 fail-closed 拒绝；
  首关键字白名单按 PG 方言调整（无 REPLACE / 有 MERGE、REINDEX / CLUSTER / VACUUM）。
  写语句经 psql stdin 执行（不进 argv/ps），`RETURNING` 的行进 ExecResult.Columns/Rows，
  `row_count` = 返回行数。方法级能力 exec=system:admin，query 仍为 system:read（不放开只读操作员写权），
  内核 invoke 审计按 admin 类自动覆盖；不接内核 confirm-token（两级确认够用）。
- test: 新增 `internal/pgop/writeguard.go` 单测（正常写 / 拒多语句 / DDL 确认短语 / COPY PROGRAM /
  副作用函数 / 注入）+ `capability_test.go` 期望表 + callExec 无 admin→E_UNAUTHORIZED 断言；
  fault 执行面注入补 exec 方法，main_test/methods_test 期望表同步。
- chore(release): 版本 bump 0.4.2 → 0.5.0（新增方法面，minor）；前端 db.js 的 SQL 写入折叠面板
  对 PostgreSQL 开放（按需注入新增的 web/db-postgres.js，预设按 PG 语法含 RETURNING），首屏预算不变。

## 0.4.2 (2026-11-26)

- fix(ux): 按 G-33 A3 清理 28 条 `invalid()` 错误文案（call.go / identifiers.go / query.go / sqlguard.go / methods.go），
  统一改成「白话现象 + 请/需要 + 具体动作」并保留字段名与动态错误尾段；同步更新 sqlguard_test 里的文案断言
- chore(release): 版本 bump 0.4.1 → 0.4.2（文案进入二进制，dist sha 变更，patch bump）

## 0.4.1 (2026-11-25)

- docs(l10n): 新增 zh/en/es/fr/de/ru/pt 七语 locale 与 docs/DETAIL 文档，README 顶部加语言切换行（无日语、无 ja 文件）
- docs(oss): 补齐 .github/dependabot.yml（npm + github-actions weekly）、.github/CODEOWNERS、SECURITY.en.md 忠实译文
- docs(wiki): 落盘六页 wiki 源文档；CONTRIBUTING 补 Git Flow 分支模型与 SSH 签名约定；README 增加中文 star 提示

## 0.4.0 (2026-11-25)

- feat: **补齐 PG 备份/恢复（竞品清单条目 8，与 db-mysql 的 export/import 对齐）**——新增 5 个方法：
  `db-postgres.backup`（pg_dump：custom 归档 / 纯文本 SQL、库级或表级、可选仅结构、压缩级别 1-9 或 0 不压缩、
  缺省文件名 `<库>-<时间戳>.dump|.sql.gz`）、`db-postgres.restore`（custom 走 pg_restore with
  --clean --if-exists --single-transaction --no-owner --no-privileges；纯文本走 psql 且 stdin 首尾包 BEGIN/COMMIT
  保证原子性；**强制 confirm=true**，恢复前**自动快照**目标库（`<库>-prerestore-<时间戳>.dump`，可显式关闭），
  目标库不存在时可勾选自动建库）、`db-postgres.backupList` / `backupDelete` / `backupDownload`
  （分块 base64 4 MiB，前端拼 Blob 另存）
- feat(web): 数据库页 PostgreSQL 侧启用「备份 / 恢复备份 / 备份文件」入口（`web/db.js` + `web/db-l2.js`）：
  库行「备份」、工具栏「恢复备份」、备份文件弹窗（列表 / 下载 / 恢复 / 删除），删除与恢复都要再走一层确认；
  MySQL 侧原导出/导入行为不变
- security: **零 shell 注入面**——pg_dump / pg_restore / psql 全部固定 argv，库名只作最后的位置参数、表名只经
  `--table=`，口令只经 PGPASSWORD（psql 模式）或 stdin 首行（docker exec 模式），不进 argv / ps / 日志；
  备份路径必须落在 `KORE_DB_EXPORT_DIR`（缺省 `<state>/exports`，与 db-mysql 共用同一根）内，
  词法 + 符号链接二次归属校验，失败不留半份文件
- fix(ux): 备份列表按文件头识别并跳过 mysqldump 产物——同一目录下 MySQL 的 .sql 不会出现在 PG 备份列表里，
  避免用户点到一份恢复必然失败的备份
- chore(release): 版本 bump 0.3.5 → 0.4.0（新增方法面，minor）

## 0.3.5 (2026-11-24)

- fix: **P0 SIGSEGV**——`db-postgres.grant` / `changePassword` 成功路径把 `(*OpError)(nil)` 装箱进 `error` 接口（类型化 nil），
  `err != nil` 误判为真后 `classify` 解引用 nil 指针崩溃（r20-e2edb 真机 E2E 抓到 HTTP 502 / 4 次 panic）；
  源头改为返回裸 nil，方法层用 `isNilError` 统一识别类型化 nil，`classify` / `errorText` / `execError` 全部加 nil 目标判空
- fix: 修一类不修一点——`isNilError` 用 reflect 通用检测任意 nil 指针/接口装箱，六个写方法的执行面结果判断、
  全部 `errors.As` 调用点（5 处）同步加固，堵住同类类型化 nil 崩溃
- test: 新增 `internal/pgop/typednil_test.go` 回归闸门——显式构造类型化 nil 模拟崩溃现场，
  断言 grant/changePassword 不 panic 且返回正确结果、classify/errorText 对类型化 nil 兜底；
  修复前测试稳定 SIGSEGV、修复后全绿（红→绿闭环）。另补 A/B 副作用闸门：真实非 nil *OpError
  仍被正常映射、参数校验失败仍在 exec 前拒绝，证明 isNilError 加固未吞掉正常错误路径
- chore(release): 版本 bump 0.3.4 → 0.3.5（运行时行为修复，G-17 发版纪律）

## 0.3.4 (2026-11-24)

- chore(depth_level): `production` → `basic`，依据 `PLUGIN-CATALOG.md` §6.1 升级判据——升 `production` 要求
  ①边界用例覆盖（异常输入 / 并发 / 权限不足 / 资源耗尽各 ≥1 例并进 CI）与 ②故障注入通过**两条都满足**；
  本仓 `tests/fault/` 五类故障注入真实 PASS（②达成），但 `tests/boundary/` 不存在、并发用例
  （`t.Parallel`）0 命中、权限不足边界用例 0 命中（现有 2 处 `permission` 断言是 e2e 对配置文件
  0600 权限位的校验，不是权限不足用例）→ 0.3.1 的 `production` 属单维度达标的**过度声明**，
  索引的 `basic` 才是正确值
- chore: **不是降级缺陷**——零代码变更，方法 / 能力 / 故障矩阵均未改；边界用例与高级配置延到 v1.1
- chore(release): 版本 bump 0.3.3 → 0.3.4（`info.json` 在 dist 包体内，改元数据必须 bump，RELEASE §1）

## 0.3.3 (2026-11-23)

- feat: 优先采用内核注入凭据（ADR-0026 / §3.5 #8）——默认实例若存在 `PGPASSWORD` 环境变量（内核按凭据授权注入），
  直接使用且**不再读取插件 config 口令**；缺失才回落既有 config（`password` / `password_env`），向后兼容
- feat: `db-postgres.instances` 新增只读诊断 `credential_source ∈ kernel_env|plugin_config|none`（只报来源，不含口令）
- security: 口令仍只经子进程环境 / 容器 stdin 传递（不进 argv / 日志 / 响应 / 落盘）；多实例的非默认实例不被默认实例的内核凭据覆盖

## 0.3.2 (2026-11-23)

- feat: 慢查询分析 `db-postgres.slowlog`（只读，`system:read`）——从 `pg_stat_statements` 按 `queryid` 聚合，
  返回 SQL 摘要、执行次数、总/平均/最大耗时（ms）与累计行数；支持 `instance`（必填）、`schema`（可选，PG 下映射为
  数据库名过滤）、`min_ms`（0–3600000）、`limit`（1–100，缺省 20，按总耗时倒序）
- security: 不读 `log_min_duration_statement` 日志文件（需宿主文件权限、路径不可移植），不接受调用方 SQL；
  扩展未安装/未预加载/无权限时返回 `available:false` + hint 空态，不编造数据、不报错
- chore: `method_capabilities` 增加 `db-postgres.slowlog: system:read`；`tests/fault` 故障矩阵同步为 11 个方法

## 0.3.1 (2026-11-23)

### Changed

- 提升为 `production` 深度等级（故障注入测试已覆盖）

## 0.3.0 (2026-11-23)

- feat: 补齐「能干活」的六个管理方法——`db-postgres.createDatabase` / `dropDatabase` / `createUser` / `dropUser` / `grant` / `changePassword`；建库与建用户已存在时回 `created=false`（不报错、不改口令），删库与删用户不存在回 `E_NOTFOUND`
- feat: `grant` 只做库级权限白名单（`CONNECT` / `CREATE` / `TEMP`(`TEMPORARY`) / `ALL`，可选 `with_grant_option`）；表级/schema 级授权与 `REVOKE` 不在 v1 面
- feat: `changePassword` 用 `ALTER ROLE ... WITH PASSWORD`，回包只有 `{changed,user}`；`createUser` 可选 `can_create_db` / `can_create_role`，不提供超级用户创建
- security: 写方法要求 `system:admin`（插件侧 `requireAdmin` 纵深防御 + 内核 `method_capabilities` 授权）；`dropDatabase` / `dropUser` 必须 `confirm=true`
- security: 系统库 `postgres` / `template0` / `template1` 与保留账号（`pg_` 前缀、`postgres`）在任何参数下都拒绝；删用户时执行面再查 `pg_roles.rolsuper`，超级用户与当前连接账号一律拒绝
- security: 库名/用户名走白名单 `^[a-zA-Z0-9_]{1,63}$` + PostgreSQL `"..."` 标识符包裹（内部 `"` 双写），绝不字符串拼接；口令走 `'...'` 字面量（只双写单引号，不动反斜杠）
- security: 含口令的 DDL 改走 stdin 通道（psql 无 `-c` 时读 stdin；docker 回退先 `read` 走口令行），口令不进 argv / ps / docker 命令行 / 日志；错误文本继续按口令脱敏
- feat: `info.json` 声明 `method_capabilities` 12 条（5 个只读 + 7 个管理，含 `config.get`=read / `config.set`=admin），只读方法不再按 admin 授权与写审计
- test: 方法层防线（能力门控 / confirm / 系统库 / 保留账号 / 注入拒绝 / 权限白名单 / 口令不回显）+ 标识符与 SQL 构造 + 写方法故障注入（4 类 × 10 方法）+ `info.json` capability 一致性表驱动

## 0.2.1 (2026-11-23)

- fix: `db-postgres.instances` 空态引导——`count=0` 时返回 `hint`「尚未配置 PostgreSQL 连接。请在插件设置里填写 host/port/user/password，或用 KORE_PG_HOST 等环境变量」；有配置但全部不可达时返回「配置了 N 个实例但均不可达，请检查 host/port 与网络」；只要有可达实例则不带 `hint`（调用始终 200，空列表不是错误）
- test: 三种空态/可达场景的单测覆盖（空实例 / 全部不可达 / 至少一个可达不带 hint）
- docs: README 方法表补 `hint` 字段与语义

## 0.2.0 (2026-11-23)

- feat: 去掉骨架占位（`noopExecutor`）——`db-postgres.instances/databases/query/status` 四个方法真实连接 PostgreSQL：`instances` 逐实例 `SELECT version()` 返回 `{name,host,port,reachable,version,error}`；`databases` 用 `pg_database_size` 返回库名 + 真实字节数；`query` 执行只读 SQL（默认 100 行 / 上限 1000 行、单格 8 KiB、总行数据 8 MiB）；`status` 从 `pg_stat_database` / `pg_stat_activity` 取版本、连接数、库数、运行时长、缓存命中率
- feat: 新增配置契约 `db-postgres.config.get` / `db-postgres.config.set`（`<KORE_STATE_DIR>/config.json`，0600 原子写）——默认实例 `host/port/user/password/password_env/databases_include_system`，优先级 config.json > 环境变量 > 默认值，保存后同一进程下一次调用即生效
- feat: 默认实例密码可由界面填写并保存在本机 0600 配置文件；`config.get` 只回 `***`，`config.set` 收到 `***` 保留原值；`password_env`（默认 `KORE_PG_PASSWORD`）继续兼容且被直接密码覆盖；未配置密码不再报错（本机 trust/peer 是合法配置）
- feat: 执行通道两级回退——本机有 `psql` 就用 `psql` 子进程（`KORE_PG_BIN` 可指定绝对路径）；没有 `psql` 时自动发现运行中的 postgres 容器并用 `docker exec <容器> psql`（`KORE_PG_DOCKER_CONTAINER` 可固定容器、`KORE_PG_DOCKER_BIN` 可指定 docker 路径），两者都没有才返回 `E_UNSUPPORTED` + 可操作 hint
- feat: docker 回退自动做端口映射（宿主机发布端口 15432 → 容器内 127.0.0.1:5432），映射不上时给出「容器只监听 5432、请把端口改成发布端口」的明确 `E_INVALID`
- security: 密码不进 argv/ps——psql 走 `PGPASSWORD` 环境变量（最小子进程环境），docker 回退走 `sh -c 'read -r pw; export PGPASSWORD="$pw"'` 的 stdin 通道；响应与错误文本永不含口令，stderr 先脱敏再截断
- security: SQL 只读白名单（`SELECT`/`SHOW`/`EXPLAIN`/`WITH` 开头）+ 拒绝多语句（字面量/注释/美元引号之外出现分号即拒）+ `EXPLAIN` 内层只允许 `SELECT/WITH/VALUES/TABLE`（`EXPLAIN ANALYZE <写语句>` 会真的执行）+ 拒绝 `SELECT ... INTO`、加锁读 `FOR UPDATE/SHARE`、`pg_sleep`/`pg_read_file`/`lo_import`/`set_config`/`nextval` 等副作用函数、psql 反斜杠元命令与可执行注释
- security: 标识符白名单——库名 `^[a-zA-Z0-9_]{1,63}$`，实例名/主机/用户名各自正则且拒绝 `-` 开头（防 argv 选项注入）；多实例配置拒绝未知字段（避免 `password` 明文被静默忽略）
- refactor: 移除骨架期占位方法 `db-postgres.connections` 与 `KORE_PG_SCOPE`（无真实用途）；方法面收敛为 4 个业务方法 + 配置契约
- test: 单测覆盖 SQL 白名单（`DROP TABLE x`、`SELECT 1; DROP TABLE x`、`WITH ... DELETE`、`EXPLAIN ANALYZE DELETE` 全部被拒）、标识符正则、密码不进 argv（psql 与 docker exec 双通道）、NULL 与空串区分、行/单元格/总字节三重截断、配置优先级与掩码、非法值不落盘
- test: `tests/fault/` 四类故障（kill/timeout/disk/cgroup）覆盖全部 4 个方法；`tests/e2e/` 真实 postgres:16-alpine 端到端（配置契约 → 探测 → 库列表 → 只读查询 → 容器外造表读取 → 写操作拒绝 → 1000 行/8 KiB 上限 → status 指标 → 密码不外泄）
- docs: README 补方法表、配置契约、执行通道与安全边界、真实 E2E 命令与已知边界

## 0.1.1 (2026-11-23)

- refactor: 方法名统一为 db-postgres.<action>，对齐协议域校验
- build: 位级可复现打包（stage chmod + tar --mode 归一、size_bytes 收敛），二进制改嵌 manifest.json，消除同版本 sha 漂移

## 0.1.0 (2026-11-22)

- feat: 新建 db-postgres 插件骨架，复用 kore.plugin.v1 握手与会话循环
- feat: db-postgres.instances / db-postgres.connections 方法级参数校验与结构化结果，逻辑名白名单 + 作用域约束，不真连接数据库、不内置 psql
- refactor: 方法名按协议统一为 `<plugin-id>.<action>`（原 `pg.*` → `db-postgres.*`），移除裸动词与旧域前缀兼容
- feat: 基础级故障注入测试（kill -9 / 握手超时），直接拉起真实二进制验证故障隔离
- build: 确定性打包（--sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner + gzip -9n），size_bytes 回填偏差 ≤10%
