# maintenance-bot

一个用 Go 实现的轻量 GitHub PR 自动化 Bot，用来替代现有仓库里的 Mergify：

- 按仓库内配置文件自动打/删/切换 label；
- 按条件自动合并 PR（`merge` / `squash` / `rebase`）；
- 自己实现的串行 merge queue（不依赖 GitHub 原生 merge queue）；
- GitHub App 安装鉴权，支持多组织/多仓库；
- 存储支持 SQLite 和 PostgreSQL。

## 工作流程

```
GitHub webhook ──▶ 验签 + delivery 去重 ──▶ 按仓库入队 rescan ──▶ 扫描仓库所有 open PR
                                                                       │
                                                     构造 PRState context
                                                                       │
                                                      Condition 接口树求值 (true/false)
                                                                       │
                                             执行 action：label / merge / queue
                                                                       │
                                             所有 PR 评估完后处理队列：update branch → 等 CI → merge
```

- 触发事件：`pull_request`、`pull_request_review`、`check_run`、`status`、push 到默认分支（也会触发 `SCAN_INTERVAL` 定时扫描兜底）。
- 收到事件后不是只处理单个 PR，而是扫描该仓库当前所有 open PR：一次 CI 事件或 review 可能让多个 PR 同时满足入队条件，必须从最新状态里发现它们。扫描时先把所有 PR 评估/入队，最后再统一处理队列。
- 每次处理都重新通过 GitHub API 拉取 PR 最新状态，不信任 webhook payload 里可能过期的数据。
- `Condition` 是统一接口：`and` / `or` / `not` 组合节点持有子条件列表并短路求值；比较、正则、glob、check 状态、`conflict` 等都是叶子节点。

## 配置文件

路径：`.github/maintenance-bot.yml`（与现有 `.github/mergify.yml` 不同名，方便和 Mergify 并行共存，后续再统一迁移）。

示例：

```yaml
merge_queue:
  max_parallel_checks: 1
  queued_label: "ci:queued"
  dequeued_label: "ci:dequeued"

queue_rules:
  - name: default
    update_method: merge
    # merge_method: squash   # 默认 merge

pull_request_rules:
  - name: label conflicts
    conditions:
      - conflict
    actions:
      label:
        toggle:
          - conflict

  - name: automatic merge
    conditions:
      - base == master
      - "#commits-behind == 0"
      - or:
          - "#approved-reviews-by >= 1"
          - label == ci:auto-merge
      - not:
          and:
            - "head =* renovate/lockfile-maintenance-*"
            - "created-at > 24h ago"
      - check-success == ci-checks
    actions:
      queue:
        name: default
```

### 条件语法

- 顶层 `conditions` 是隐式 AND 列表。
- 逻辑组合用 YAML map：`and: [...]`、`or: [...]`、`not: ...`；字符串条件前也可写 `not `（如 `not conflict`）。
- 运算符：

| 运算符 | 含义 |
| --- | --- |
| `==` / `!=` | 相等 / 不等 |
| `>` / `>=` / `<` / `<=` | 数值或时间比较 |
| `=~` / `!~` | RE2 正则，**整串匹配**（`(?i)` 等内联 flag 可用） |
| `=*` / `!*` | glob，整串匹配：`*` 匹配任意字符（含 `/`），`?` 匹配单字符 |

- 字段：

| 字段 | 值 |
| --- | --- |
| `base`、`head`、`author`、`title` | PR 字符串字段 |
| `label` | PR 是否带某标签（`==`/`!=` 判断存在；`=~`/`=*` 匹配任意标签名） |
| `conflict`、`draft`、`merged`、`closed` | 布尔条件，直接写字段名或 `not: conflict` |
| `#commits-behind` | head 落后 base 的提交数 |
| `#approved-reviews-by` | 当前批准 review 的作者数 |
| `#changes-requested-reviews-by` | 当前 request changes review 的作者数 |
| `#review-threads-unresolved` | 未解决的 review thread 数（通过 GraphQL 查询） |
| `created-at` | 相对创建时间，如 `created-at > 24h ago`（表示年龄超过 24 小时）；支持 `d`/`h`/`m`/`s` 及 `HH:MM[:SS]` |
| `check-success` / `check-failure` / `check-neutral` / `check-skipped` / `check-pending` | 指定 check run 或 commit status 的状态 |

注意：以 `#` 开头的字段在 YAML 中需要加引号，`label == ci:auto-merge` 等值不含特殊空格时可不加引号。

### Action

- **label**：`add`、`remove`、`toggle`、`remove_all`。
  - 规则条件匹配时执行 `add`/`remove`/`toggle` 的添加部分；
  - `toggle` 规则条件不匹配时会移除对应标签（保持标签状态与条件一致）。
- **merge**：`method: merge|squash|rebase`（默认 `merge`）。条件匹配、PR mergeable 时直接调用合并 API。
- **queue**：`name: <queue_rules 中的队列名>`。把 PR 加入对应串行队列，并维护 `ci:queued`/`ci:dequeued`。
- **backport**：目前仅解析并记录 warning，尚未实现 cherry-pick/建 PR；可以先迁移到 GitHub Actions 或后续补充。

### 队列语义

- 队列里可以同时有多个 PR，但每个队列严格串行：同一时间只有一个队头 PR 在做 update branch / 等 CI / 合并（`max_parallel_checks` 只支持 `1`）。
- **开放问题：队列顺序尚未最终确定**。当前临时实现按入队时间升序、再按 PR 号升序（`queue_entries.enqueued_at ASC, pr_number ASC`），后续再决定最终排序规则。
- 规则条件匹配后入队并加 `queued_label`；入队时移除 `dequeued_label`，新 commit（`synchronize`）也会移除 `dequeued_label`。
- 队头 PR：
  - 与 base 冲突 → 出队；
  - 落后 base → 调用 update-branch（`update_method: merge`），等待新 head 的 checks；
  - 条件满足且 mergeable → 按 `merge_method` 合并，然后继续下一个；
  - 条件不再满足：受影响 check 仍在 pending/missing 时继续等；check 失败或条件确定不满足时出队。
- 出队时移除 `queued_label`、加上 `dequeued_label`。队列状态保存在数据库中，重启不丢。

## 安装与引导

- 首页 `GET /` 提供 “Install on GitHub” 按钮，链接到 `https://github.com/apps/<GITHUB_APP_SLUG>/installations/new`。
- 安装完成后 GitHub 会跳转到 App 设置里的 Setup URL；本项目提供 `GET /setup` 页面展示安装结果和下一步配置提示，Setup URL 配置为 `https://<host>/setup` 即可。
- Webhook URL 配置为 `https://<host>/webhook`。README 也可以直接放安装链接引导用户到 GitHub 完成安装，无需额外后台或 OAuth 登录。

## 运行与配置

```sh
go build -o maintenance-bot .
DATABASE_URL=data/maintenance-bot.db \
GITHUB_APP_ID=... \
GITHUB_APP_PRIVATE_KEY="$(cat private-key.pem)" \
GITHUB_WEBHOOK_SECRET=... \
./maintenance-bot
```

环境变量：

| 变量 | 默认 | 说明 |
| --- | --- | --- |
| `ADDR` | `:8080` | HTTP 监听地址 |
| `GITHUB_APP_ID` | 必填 | GitHub App ID |
| `GITHUB_APP_PRIVATE_KEY` | 必填 | PEM 私钥，或 base64 编码后的 PEM |
| `GITHUB_WEBHOOK_SECRET` | 必填 | Webhook secret |
| `DATABASE_URL` | `data/maintenance-bot.db` | SQLite 文件路径；`postgres://...`/`postgresql://...` 使用 PostgreSQL |
| `CONCURRENCY` | `4` | 并发 worker 数 |
| `SCAN_INTERVAL` | `5m` | 定时重扫间隔，`0` 关闭 |
| `CONFIG_PATH` | `.github/maintenance-bot.yml` | 仓库内配置文件路径 |
| `GITHUB_APP_SLUG` | `maintenance-bot` | 首页安装链接使用的 GitHub App slug |

GitHub App 需要：

- 权限：Contents（read，读取配置）、Pull requests（write）、Issues（write，写 label）、Checks（read）、Commit statuses（read）、Metadata（read）；
- 订阅事件：`pull_request`、`pull_request_review`、`check_run`、`status`、`push`；
- 添加 webhook URL：`https://<host>/webhook`（使用上面的 `GITHUB_WEBHOOK_SECRET`）。

## 安全限制

配置文件来自仓库内容，按不可信输入处理：

- 配置最大 64 KiB、最多 200 条规则、每条最多 100 个条件、逻辑嵌套深度最多 16；
- 不支持原生 Go template / 任意代码表达式，条件只解析为受控的 `Condition` 树；
- 正则和 glob 在配置解析时编译并缓存，底层是 Go RE2，线性时间；
- 单次 PR 状态抓取对 check runs / statuses / reviews / threads 均有分页上限；
- 每个仓库的操作串行执行，同一仓库的 webhook 事件在 worker 内去重/合并重跑。

## 开发

```sh
go test ./...
go test -race ./...
go test -cover ./...
go vet ./...
```

规则引擎（`internal/rules`）有较完整的单测覆盖：条件运算符、嵌套逻辑、glob/正则、check 状态、时间条件、配置解析与限制校验等。

## 已知限制 / TODO

- `backport` action 未实现。
- 自动迁移 PR 功能（把旧 `.github/rules.yml` 转成 `.github/maintenance-bot.yml`）尚未实现。
- 队列仅实现 `update_method: merge`，不支持 rebase 更新；`max_parallel_checks > 1` 不支持。
- 仅处理 `pull_request`/`pull_request_review`/`check_run`/`status`/push 事件，没有实现评论命令、`comment`/`close` 等 Workflow Automation 动作。
