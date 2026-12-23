# maintenance-bot 开发文档

本文面向修改 `maintenance-bot` 代码的开发者。

## 代码结构

```text
main.go                    启动入口：加载配置、数据库、GitHub App Client、HTTP Server
internal/
  rules/                   自包含的规则引擎
    config.go              YAML 配置解析、校验、队列规则
    condition.go           Condition 接口树、条件解析与求值
    state.go               PRState 快照与 CheckState
    condition_test.go      条件引擎测试
    config_test.go         配置解析测试
  bot/                     GitHub 集成与运行逻辑
    config.go              环境变量配置
    github.go              REST/GraphQL 拉取 PRState、label、merge、update branch
    checks.go              check run upsert（Summary/Configuration/Merge Queue）与配置校验
    ruleset.go             读取分支 ruleset 要求、解析 allowed merge method
    engine.go              规则执行、label/merge/queue 状态机、rescan、队列状态 check
    dashboard.go           dashboard 数据视图与 PR 规则调试 handler
    dashboard_auth.go      GitHub App OAuth 登录、回调与 HMAC session
    dashboard_templates.go go:embed 加载模板、模板函数与条件树渲染
    templates/             dashboard HTML 模板与 style.css
    server.go              HTTP 路由、webhook 验签/去重、issue_comment 命令、持久化 webhook 事务与 rescan 合并
    worker.go              数据库 job worker：claim、lease、重试、启动恢复
    token.go               CLI 模式 token 客户端
    cli.go                 CLI 参数解析
    migrate.go             `migrate` 子命令：读取旧配置、创建迁移 PR
    server_test.go         webhook/worker/页面测试
    migrate_test.go        迁移 CLI 与 PR 创建测试
    config_check_test.go   配置校验 check run 测试
    checks_test.go         check run 创建/更新测试
    ruleset_test.go        分支 ruleset 与 merge method 测试
    commands_test.go       PR 评论命令测试
    process_test.go        无默认配置时 PR 配置校验测试
  migrate/                 旧 `.github/mergify.yml` 到新配置的转换器
    migrate.go             旧语法解析、字段/条件/action 映射、转换结果校验
    migrate_test.go        转换器测试
  store/                   数据库层（SQLite / PostgreSQL，ent）
    store.go               Open/DSN 解析、repo、queue、delivery、queue block、lock 操作
    json.go                兼容旧 job payload 中 Repo 的 Unix 秒时间字段
    dashboard.go           dashboard 只读查询：按 owner 过滤 repos/queue/blocks、列出 jobs
    jobs.go                持久化 job 队列、AcceptWebhook 事务、rescan 合并/补扫、claim/lease/retry
    ent/schema/            ent schema 定义；ent/ 下为生成代码
    jobs_test.go           持久化 job 与事务恢复测试
    store_test.go          存储、时区往返与旧 payload 解码测试
```

## 事件处理流程

1. **Webhook 入口**（`server.go`）
   - 读取 body（上限 5 MiB），用 `X-Hub-Signature-256` 校验 HMAC；
   - 解析通用 envelope，取得 `installation.id`、`repository.{full_name,owner,name,default_branch}`；
   - 忽略非订阅事件和非默认分支 push；
   - 在一个数据库事务中通过 `AcceptWebhook` 原子完成：写入 `X-GitHub-Delivery` 到 `deliveries` 去重、`repos` upsert、插入 `jobs` 行；只有事务 commit 成功后才返回 200，失败返回 500 让 GitHub 重试；
   - `installation` / `installation_repositories` 事件入队安装同步/清理任务：`created`/新增仓库调用 `Apps.ListRepos` 同步 `repos` 并对其入队 rescan，`deleted`/移除仓库删除对应仓库及队列/配置缓存/check run 记录；
   - `issue_comment` 事件解析 `@maintenance-bot refresh` / `@maintenance-bot dequeue` / `@maintenance-bot requeue`，只接受 `OWNER` / `MEMBER` / `COLLABORATOR` 且忽略 Bot 用户；`refresh` 只以评论所在 PR 为扫描目标入队 rescan，`dequeue` / `requeue` 分别入队 `DequeuePR` / `RequeuePR` 任务；
   - 其他事件写 `repos` upsert 并插入 `jobs`：PR 相关事件只附带目标 PR（`pull_request synchronize` 额外标记新 commit），`status` 和无关联 PR 的 `check_run` 附带 commit SHA 目标（worker 再解析成关联 open PR），push 到默认分支附带 `InvalidateConfig` 和 `PreviousDefaultBranchSHA`；`check_run` 只处理 `completed` 动作；任何事件都不会隐式转成全仓库扫描；
   - 纯 rescan job 使用 `repo#rescan` 作为 dedup key，并通过回调合并 payload：已有 pending job 时合并到 `payload`，已有 running job 时合并到 `pending_payload`，不创建重复 job；不同 PR/SHA 事件按目标并集合并并各自保留最早发现时间，不会退化为全仓库扫描；全量重扫只有显式的 `FullRescan` job（空闲定时扫描、installation 初始化、CLI 不带 `--pr`）或 push 修改配置文件时才会触发。`dequeue`/`requeue`/installation 等 job 不做合并。

2. **持久化 worker**（`worker.go`）
   - worker 从 `jobs` 表用原子 claim 领取任务，status 为 `running`，lease 2 分钟并定期续租；任务成功时若存在 `pending_payload` 则把补扫 payload 提升为 `payload`、重置为 pending（attempts=0、清空 lease/last_error、立即可用），否则删除记录；失败把 status 重置为 `pending`、记录 `last_error` 并按指数退避设置 `available_at`（15 秒起，最大 30 分钟）；
   - 仓库锁竞争（`ErrRepoLocked`）属于预期内的调度等待，只按 2 秒快速重排，不写入 `last_error`，也不占用失败退避；
   - 进程重启后会立即 claim 之前 pending 或 lease 已过期的 running job，实现崩溃恢复；
   - `Dispatcher` 仍保留在 `server.go` 中作为独立的内存队列组件（单元测试覆盖其去重/rerun 语义），HTTP server 与 worker 之间不再共享内存任务状态；
   - worker 执行前按 repo 名从 `repos` 表重新加载仓库基础信息，避免使用过期的 payload 快照。

3. **仓库级 Rescan**（`engine.go`）
   - 获取该仓库 installation 的 REST/GraphQL client；
   - 读取并缓存 `.github/maintenance-bot.yaml`：按仓库默认分支 commit SHA 缓存（内存 + `repo_configs` 表），push 到默认分支会更新 `repos.default_branch_sha` 并使缓存失效；SHA 不变时不会重复请求 Contents API；临时请求错误（如 GitHub 502）不会写入缓存，后续 job 重试会重新请求；
   - 若 job 带目标 PR，只处理这些 PR（并清除这些 PR 的旧 failed block）；带 commit SHA 目标时先通过 `commits/{sha}/pulls` 解析关联的 open PR，解析不到则忽略；只有显式 `FullRescan` 才列出所有 open PR（按 PR 号升序）全量处理；push 到默认分支时比较新旧 SHA 的配置文件内容，未变化则只处理队列、变化才升级为全量重扫；
   - 队列扫描不请求全仓库 PR 列表；全量扫描中每个 PR 使用按扫描顺序递增的 `enqueued_at` 写入 `queue_entries`（同一批次内先扫描的 PR 先入队，重启后队列顺序仍来自数据库）；入队时间来自持久化 job 的发现时间，重放不会因为执行延迟而改变发现顺序；多个目标事件合并时各自保留自己的发现时间；
   - PR 级/队首级错误不再被吞掉：错误返回给 job worker 触发重试；临时 GitHub 错误（5xx/429/408/网络超时）重试，永久错误出队并记录原因；
   - 逐个执行 `processPR(..., runQueues=false)`：
     - 重新拉取 PR 最新状态；
     - 构建 `PRState`；
     - 如果默认分支没有配置，仍会为该 PR 的 `.github/maintenance-bot.yaml` 修改运行配置校验（不评估规则）；
     - 求值所有规则（`rules.EvaluateRules` 生成结果树）；
     - 如果 PR 修改了 `.github/maintenance-bot.yaml`，用 `rules.ParseConfig` 校验 head 上的新配置文件并更新 `Configuration` check run；配置非法时阻止入队/合并；
     - 创建/更新名为 `Summary` 的 check run，把每条规则和每个条件的匹配情况写进 check 详情页；
     - 读取仓库 `allow_merge_commit` / `allow_squash_merge` / `allow_rebase_merge`，并直接请求分支 rules API 原始 JSON，解析 `allowed_merge_methods` / `required_approving_review_count` / code owner / required reviewers / review thread resolution / required status checks / `require_extra_approval_for_unattributed_changes`（两者合并方式取交集；带 30 秒内存缓存，权限不足时降级）；
     - 执行 label action；
     - draft、配置非法或 ruleset 要求不满足时阻止入队/合并（已入队的会移除并更新 `Merge Queue` check）；否则入队 queue 或直接 merge，并更新 `Merge Queue` check 状态；
     - 若 `queue_blocks` 存在同一 head SHA 的失败记录，则跳过自动重新入队并在 `Merge Queue` check 显示 `Blocked`，直到新 commit、该 PR 的事件或手动 `requeue`；
   - PR/状态/检查事件只评估目标 PR，空闲扫描/installation 初始化（以及 push 修改配置时的升级）才会评估所有 open PR；评估完后统一执行 `processQueues`，确保符合条件的 PR 已入队再处理队头。

4. **定时扫描与 push**
   - `RunScanner` 每分钟查询 `repos` 中 `updated_at <= now - SCAN_INTERVAL`（默认 2 小时）的空闲仓库，enqueue 带 `RefreshDefaultBranch` 的 rescan；webhook 事件会保证仓库 `updated_at` 刷新，活跃仓库由事件即时触发扫描，只有空闲仓库才走定时兜底；`Rescan` 开始时刷新 `updated_at`，避免空闲仓库被每分钟重复入队；
   - job 执行前先通过 `GetBranch` 刷新默认分支 head SHA（变化时使配置缓存失效），保证时间类条件（如 `created-at > 48h ago`）和错过 webhook 的配置更新也会被扫描到；
   - 定时扫描同时调用 `CleanupDeliveries`（24 小时）和 `CleanupCheckRuns`（7 天）清理旧记录；
   - push 到默认分支会更新默认分支 SHA 并失效配置缓存；只有 `.github/maintenance-bot.yaml` 内容变化才全量重扫，只改代码时仅处理 merge queue；
   - `installation` / `installation_repositories` 事件用于安装/卸载或仓库增删时的同步与清理。

## CLI 模式

`main.go` 支持 `run` 子命令，用个人 GitHub token 针对一个仓库/PR 执行一次规则：

```sh
maintenance-bot run --repo owner/name --pr 123
```

- `internal/bot/token.go` 提供 `NewTokenClients(token)`（REST + GraphQL）和 `NewTokenEngine`；
- `Engine` 在有 `tokenClient` 时直接复用该客户端，不创建 installation token；
- CLI 逻辑位于 `main.go` 的 `runCLI`，参数解析在 `internal/bot/cli.go`；
- 仓库信息通过 `Repositories.Get` 获取默认分支后写入 `repos` 表，然后调用 `Engine.ProcessPR` 或 `Engine.Rescan`。

### 迁移子命令

`main.go` 支持 `migrate` 子命令，用个人 GitHub token 将默认分支上的 `.github/mergify.yml` 转换为 `.github/maintenance-bot.yaml` 并创建 PR：

```sh
maintenance-bot migrate --repo owner/name [--branch ci/maintenance-bot-migrate-config] [--dry-run]
```

- `internal/migrate/migrate.go` 定义旧配置结构（yaml KnownFields 严格解析），把旧字段、运算符、逻辑组合和 action 映射成新配置结构，输出前调用 `rules.ParseConfig` 校验；
- `internal/bot/migrate.go` 负责检查目标文件/分支是否已存在、读取旧配置、创建迁移分支、提交新配置文件、删除旧 `.github/mergify.yml` 并创建 PR；`--dry-run` 只返回转换结果；
- 测试覆盖典型配置、正则/锚点转换、未知字段/action 报错、dry-run 以及创建 PR 的 GitHub API 调用流程。

## Dashboard

- 复用 GitHub App 自带的 OAuth：`/dashboard/login` 生成 state cookie 并跳转 GitHub authorize，`/oauth` 用 code 换取 user token、调用 `/user` 得到 login 后签发 HMAC session cookie；不需要独立 OAuth App；
- `GITHUB_CLIENT_SECRET` 未配置时不注册 dashboard 路由（返回 404）；
- 所有数据按登录 login 与仓库 `owner` 大小写不敏感匹配过滤：repos/queue/blocks 在 store 查询中按 owner 过滤，jobs 解析 payload 中的 `Repo` 后过滤；
- `/dashboard/pr` 调用 `Engine.DebugPR` 复用 `loadConfig` + `fetchPRState` + `rules.EvaluateRules`，只读取和评估规则，不执行任何 GitHub 写操作；访问非本人仓库返回 403。

## 规则引擎（`internal/rules`）

### Condition 接口

```go
type Condition interface {
    Evaluate(st *PRState) bool
    String() string
}
```

- `AndCondition` / `OrCondition` 持有 `[]Condition`，按顺序短路；
- `NotCondition` 包装单个子条件；
- 叶子节点：
  - `boolCondition`：`conflict` / `draft` / `merged` / `closed`；
  - `comparisonCondition`：数值计数、字符串字段、`created-at` 的比较/正则/glob；
  - `membershipCondition`：列表字段（`labels`、`approved-by`、`changes-requested-by`）的 `contains`/`matches`/`glob` 函数式条件；
  - `checkCondition`：check 状态判断。
- YAML 解析流程：`ParseConditionList` 把列表作为隐式 AND；map 的 `and`/`or`/`not` 递归构造成组合节点；字符串条件由 `parseConditionString` 解析成叶子节点。
- 运算符语义：
  - `==`/`!=`：字符串或数值相等；
  - `>`/`>=`/`<`/`<=`：数值比较或 `created-at` 的时间点比较（与 `now - duration` 比较；`created-at > 24h ago` 表示 PR 在最近 24h 内创建）；
  - `=~`：Go RE2 正则，编译时包成 `^(?:...)$` 实现整串匹配；
  - `=*`：glob 编译成锚定正则（`*`→`.*`、`?`→`.`、其余 quote）；
  - 列表字段不使用运算符：`contains(field, "value")` 判断成员，`matches(field, "regex")` / `glob(field, "pattern")` 对任意成员做整串正则 / glob 匹配，由 `parseMembershipCondition` 解析成 `membershipCondition`；
  - 取反使用函数式 `not(...)` 语法，解析成 `NotCondition`；不再支持 `!~` / `!*`，标量字段的 `!=` 仍保留；
  - 函数式字符串 `not(expr)` / `and([...])` / `or([...])` / `contains(...)` / `matches(...)` / `glob(...)` 由 `parseConditionString` 解析，`Condition.String()` 输出对应的函数式字符串；
- `PRState` 是不可变快照，求值期间不会调用 GitHub API；所有 check、review、review thread 数据在求值前一次性抓取。

### 配置解析

- `ParseConfig` 限制配置大小、规则数、条件数，校验 queue 名称和 merge/update method；
- `Config.NeedsReviewThreads()` 决定是否额外查询 GraphQL review threads。

### PRState 构建（`internal/bot/github.go`）

- `fetchPRState`：
  - 获取 PR 详情；`Mergeable == nil` 时等待 500ms 重试一次；
  - `HeadRepo` 来自 `pr.Head.Repo.FullName`，供 `head-repo` 条件使用；
  - `CompareCommits(baseSHA, headSHA)` 得到 `BehindBy` 作为 `CommitsBehind`；
  - `ListReviews` 翻完所有分页后按用户取最新非 `COMMENTED` 状态，得到批准者列表 `ApprovedBy` 和 request changes 者列表 `ChangesRequestedBy`；只有最新 `APPROVED` review 的 `commit_id` 等于当前 head SHA 且批准者通过 `GetPermissionLevel` 校验拥有写权限（admin/maintain/write）才计入 `ApprovedBy`；计数条件直接比较列表长度；
  - `ListCheckRunsForRef`（翻完所有分页）保留每个 name 的所有 check run 状态；再合并 `ListStatuses`（翻完所有分页，每个 context 最新一条，已被 check run 覆盖的同名 context 不重复加入）；
  - `PRState.AllChecks` 保存同名多状态；`check[<name>] == <state>` 条件按“同名结果中任意一个匹配即满足”求值，`!=` 表示所有同名结果都不匹配该状态，与 Mergify 行为一致；
  - 配置需要时通过 GitHub GraphQL 查询 `reviewThreads` 未解决数量（翻完所有分页）。

## 自动迁移（`migration.go` / `store`）

- `RunMigrationScheduler` 每分钟调用 `RunMigrationTick`，按 `sha256(owner/repo + ":4323") % MIGRATION_WEEKS` 实时计算确定性的周日迁移时间（`MIGRATION_START` 起，默认 `2026-12-20`、20 周，UTC 小时槽位分散）；默认 20 周调度通过 `migrationNameSalts` 在哈希函数内为 4 个已知仓库使用固定盐值，使当前集合分布为 3~4 个/周。未尝试过的仓库不写入调度时间，`migration_next_attempt_at` 只保存重试/租约/PR 刷新时间。
- 到期仓库在仓库锁内通过 App installation token 创建迁移分支、转换/校验配置、删除旧 `.github/mergify.yml` 并创建 PR；分支优先 `ci/maintenance-bot-migrate-config`，冲突时回退 `maintenance-bot/migrate-config`。
- 状态保存在 `repos.migration_*`：`not_created` / `creating` / `open` / `merged` / `closed` / `failed` / `skipped`；`open` 定期刷新，`merged`/`closed`/`failed`/`skipped` 为终态，用户关闭的 PR 不会自动重建，配置转换等永久错误进入 `failed`，权限/临时 GitHub 错误回到 `not_created` 并按 1 小时重试。
- 存储层使用 ent 管理 schema；所有时间列是 ent `field.Time`：PostgreSQL 映射为 `timestamptz`，SQLite 由 modernc 驱动以 `_timezone=UTC&_time_format=sqlite` 归一化为 UTC `datetime`。应用层直接读写 `time.Time`，不要求调用方手动转 UTC，读取只保证时间点一致。
- 默认 SQLite 路径为 `data/maintenance-bot.v2.db`；PostgreSQL 遇到旧 schema 会直接报错，不做自动迁移。
- 修改 schema 后重新生成 ent 代码：`go run entgo.io/ent/cmd/ent generate --target ./internal/store/ent --feature sql/upsert --feature sql/lock --feature sql/modifier --feature sql/execquery ./internal/store/ent/schema`。

## Action 执行与队列状态机（`engine.go`）

- 所有规则先在同一个 `PRState` 快照上求值，得到 `matched` 结果；
- label action：
  - 匹配规则：`remove_all` → `remove` → `add` → `toggle` 添加；
  - 不匹配规则：移除该规则 `toggle` 列表中的标签；
  - 每次 API 调用后更新内存 labels，避免重复操作；
- 匹配的规则里若存在 queue action：入队并维护 `queued_label`/`dequeued_label`；
  如果同时没有 queue action 而存在 merge action：检查 `Mergeable` 后调用 merge API（带 head SHA 防并发改动）；
- `processQueues` 对每个队列调用 `processQueue`：
  - 按 `queue_entries` 的 `enqueued_at ASC, pr_number ASC` 取队头；入队时把当前 PR head SHA 写入 `queue_entries.head_sha`；
  - 重新抓取队头 PR 的最新状态，并重新运行配置校验（非法则出队）、读取 ruleset 审批要求（不足则出队）；
  - 查找该队列的匹配规则：
    - closed/draft/冲突 → 出队；
    - `CommitsBehind > 0` → 先记录 `rollback_sha = 当前 head`（已有记录则保留最早的回滚目标）和清空 `merge_head_sha`，再 `UpdateBranch` 把 base 合并进 head，然后返回等待新 CI；失败则出队并更新 `Merge Queue` check；
    - mergeable 且条件满足 → 解析队列规则 `merge_method`（为空时使用仓库设置与 branch ruleset 交集允许的方法）并合并；合并成功清理 `queued_label`，永久合并失败出队并记录原因，临时 GitHub 错误保留队列项并返回错误让 worker 重试；
    - 条件不满足：若引用的 check 有 failure → 出队；若 pending/missing → 更新 `Merge Queue` check 并等待；否则（确定不满足）→ 出队；
  - 下一轮扫描会同步 `merge_head_sha`：如果当前 head 等于 `rollback_sha` 则不更新；如果不同则记录为 Bot update-branch 产生的 merge commit；如果后续又有用户新 commit，会清除 rollback 状态；
  - 出队/移除前如果存在 Bot 产生的 merge commit 且当前 head 仍等于 `merge_head_sha`，通过 Git refs API force update PR 分支回 `rollback_sha`，并把 `state.HeadSHA` 更新为回滚后的 head（后续 `queue_blocks` 和 `Merge Queue` check 也按回滚后的 head 记录）；fork PR 不回滚；
  - 出队时删除队列表记录、移除 `queued_label`、添加 `dequeued_label`，并更新 `Merge Queue` check 的原因；只有确定性失败（draft、配置非法、ruleset 不满足、check 失败、merge method 不合法、永久 4xx）写入 `queue_blocks`；冲突、时间/条件不满足、临时 5xx/网络错误不写永久 block，下一次扫描可重新尝试；
  - 每轮最多迭代 50 次，避免异常情况下无限循环。
- 仓库级并发保护使用数据库表 `repo_locks`（10 分钟 TTL 的租约，进程崩溃后自动过期），多实例部署时同一仓库同一时间只有一个 worker 处理；`store == nil` 的单元测试回退到进程内互斥锁；
- 所有 check run（Summary / Configuration / Merge Queue）通过 `check_runs` 表记录的单 `(repo, head_sha, name)` ID 做 upsert：首次创建，后续同一 head commit 使用 `UpdateCheckRun` 更新，不重复创建。

## 测试与检查

```sh
go test ./...
go test -race ./...
go test -cover ./...
go vet ./...
golangci-lint run
```

- `internal/rules` 是规则引擎的核心测试覆盖区域（当前约 90%），覆盖运算符、嵌套逻辑、glob/正则、check 状态、列表/计数条件、时间条件、配置校验和限制（`ParseConfig` 使用 yaml KnownFields 严格解析，未知字段/action 会报错）；
- `internal/migrate` 测试旧配置转换、锚点/正则/取反、转换结果通过 `rules.ParseConfig` 校验以及错误情况；
- `internal/bot` 测试覆盖 webhook 验签、delivery 去重、事件入队（check_run 仅 completed）、rescan 合并与扫描期间补扫、Dispatcher 去重/rerun、持久化 job worker 重试/完成、首页与 setup 页面、配置缓存、配置校验 check run、check run upsert、分支 ruleset 要求（merge method/审批/review thread/required status checks/required reviewers/extra approval）、`refresh`/`dequeue`/`requeue` 评论命令、默认分支无配置时的 PR 配置校验、默认分支 SHA 刷新和迁移 PR 创建；`internal/store` 测试覆盖 AcceptWebhook 原子事务/去重回滚、pending/running job 合并与补扫、job claim/lease/retry/recovery、queue block、仓库锁、空闲仓库查询和清理；
- `internal/store` 测试覆盖 SQLite schema、repo/queue/delivery/config cache/check run 记录读写、跨时区时间点往返和旧 job payload 解码。

## 修改指南

### 新增条件字段

1. 在 `PRState` 增加字段并在 `fetchPRState` 中填充（注意分页/API 上限）；
2. 在 `parseConditionString` 的字段 switch 中增加解析校验；
3. 在对应 `Evaluate` 分支实现比较；
4. 在 `docs/user-guide.md` 增加字段说明，并在 `condition_test.go` 补充用例。

### 新增 action

1. 在 `Actions` 结构体和 YAML 解析中增加字段；
2. 在 `engine.go` 中拿到 `matched` 结果后执行；注意幂等/去重与标签、队列状态的交互；
3. 增加测试并更新用户/开发文档。

### 队列排序

队列当前按 `queue_entries.enqueued_at ASC, pr_number ASC` 排序。调整排序时修改：
- 入队时间写入或新增排序字段；
- `store.ListQueueEntries` 的 `ORDER BY`；
- 用户/运维文档说明。
