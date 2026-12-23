# maintenance-bot 部署与运维文档

本文面向部署和运营 `maintenance-bot` 的人员。

## 1. 注册 GitHub App

在 GitHub 的 [Developer settings](https://github.com/settings/apps/new) 创建一个 GitHub App（一个进程只对应一个 GitHub App；多个 App 请分别部署）。

以下用 `https://<host>` 表示部署后 GitHub 可以访问的公网基址（必须是外网可达的 HTTPS 地址；服务固定使用 `/`、`/setup`、`/webhook` 路径，反向代理不要把路径前缀重写掉）。

### 创建页面字段

| 页面字段 | 填写值 | 说明 |
| --- | --- | --- |
| GitHub App name | `maintenance-bot`（任意） | 页面会根据名称生成 slug；如果名称不同，记得把环境变量 `GITHUB_APP_SLUG` 改成实际 slug |
| Homepage URL | `https://<host>/` | 服务的首页，显示安装按钮 |
| Identifying and authorizing users -> Redirect URI | `https://<host>/oauth` | GitHub 创建页面要求至少填写一个 Redirect URI（留空会报 `at least one callback URL is required`）。dashboard 复用 GitHub App 自带的 OAuth 用户授权登录，回调固定走 `/oauth`（默认部署地址为 `https://maintenance-bot.trim21.me/oauth`，可用 `DASHBOARD_OAUTH_REDIRECT_URL` 覆盖）。不需要另建 OAuth App；不要启用 `Enable Device Flow` |
| Allow wildcard matching | 不勾选 | 不使用 OAuth Redirect URI 通配 |
| Expire user authorization tokens | 不勾选 | 服务端不持久化用户 access token；不勾选可避免不必要的 token 过期设置 |
| Post installation -> Setup URL | `https://<host>/setup` | 安装完成后展示安装结果和下一步提示 |
| Redirect on update | 勾选（推荐） | 安装仓库增减/权限更新后重新回到 `/setup` 页面 |
| Webhook -> Active | 勾选 | 启用 webhook |
| Webhook URL | `https://<host>/webhook` | GitHub 事件推送地址 |
| Webhook Secret | 随机字符串 | 必须与环境变量 `GITHUB_WEBHOOK_SECRET` 完全一致；建议用 `openssl rand -hex 32` 之类的方式生成 |
| Where can this GitHub App be installed? | 按需选择 | 只给自己用选 `Only on this account`；允许其他用户/组织安装选 `Any account` |

`/setup` 会读取 GitHub 附加的 `installation_id` 并展示安装结果；`/oauth` 用于 dashboard 的 GitHub OAuth 回调。README、首页或其他渠道可以直接放 GitHub App 安装链接 `https://github.com/apps/<GITHUB_APP_SLUG>/installations/new` 引导用户到 GitHub 完成安装。

### 权限

至少授予：

| 权限 | 级别 | 用途 |
| --- | --- | --- |
| Contents | Read and write | 读取默认分支配置、自动创建迁移分支、写入/删除配置文件并打开迁移 PR；队列回滚 update-branch 产生的 merge commit 时还需要更新 PR 分支 ref（不需要自动迁移/回滚时可仅授予 Read，但分支回滚会失败） |
| Pull requests | Read and write | 读取/更新 PR、合并 PR、调用 update-branch |
| Issues | Read and write | 给 PR 添加/删除 label（GitHub label API 属于 Issues 权限） |
| Checks | Read and write | 读取 check run 状态并创建/更新 Summary、Configuration、Merge Queue check run |
| Commit statuses | Read | 读取 commit status |
| Metadata | Read | GitHub App 必需基础权限 |

如果需要让 Bot 前置校验分支 ruleset（allowed merge methods、required approving review count、code owner / required reviewers、review thread resolution、required status checks、extra approval for unattributed changes），还需要授予读取仓库分支规则 API 的权限（GitHub App 的 Repository permissions 中开启 `Administration: Read` 通常涵盖该 API；不同账户的可用权限以 GitHub 页面为准）。没有该权限或 API 返回 403/404 时，Bot 会记录日志并降级为只按配置条件和 GitHub 合并 API 行为处理。

统计审批（`approved-by` / `approved-count` 以及 ruleset 的 `required_approving_review_count`）时，Bot 还会通过 `GET /repos/{owner}/{repo}/collaborators/{username}/permission` 校验每个批准者是否拥有仓库写权限（`admin` / `maintain` / `write`），只统计针对当前 head commit 的批准。该接口通常也需要 `Administration: Read`；如果缺少权限或接口返回非 404 错误，读取 PR 状态会失败并按任务重试处理，不会把未经校验的批准计入。

### Webhook 与事件

在创建页面的 `Subscribe to events` 中至少勾选下面这些事件（括号内是 webhook payload 的 `X-GitHub-Event` 名称）：

- `Pull request`（`pull_request`）
- `Pull request review`（`pull_request_review`）
- `Check run`（`check_run`；如果列表里没有这一项，先确认 Repository permissions -> `Checks` 已设置为 `Read and write`）
- `Status`（`status`）
- `Push`（`push`）
- `Issue comment`（`issue_comment`，用于 `@maintenance-bot refresh` / `@maintenance-bot dequeue` / `@maintenance-bot requeue` 手动命令）

`installation` 和 `installation_repositories` 是 GitHub App 安装生命周期事件；如果事件列表中没有提供对应勾选项，GitHub 仍会向 App 投递安装相关事件，无需额外订阅（如果页面提供选项则一并勾选）。

事件由 GitHub 自动推送到 App 的 webhook URL，不需要为每个仓库单独创建 webhook。安装创建或新增仓库时，Bot 会通过 installation API 拉取仓库列表写入 `repos` 表并触发 rescan；卸载或移除仓库时清理对应 `repos`、队列、配置缓存和 check run 记录。即使没有收到安装事件，仓库第一次发生其他订阅事件时也会被写入 `repos` 表。

### 创建后保存凭据

1. 在 App 的 **General** 页面记录 **App ID**，填到环境变量 `GITHUB_APP_ID`；
2. 在 **Private keys** 区域点击 **Generate a private key**，下载 `.pem` 文件，挂载进容器并通过 `GITHUB_APP_PRIVATE_KEY_FILE` 指定路径（推荐，例如 `/run/secrets/github-app.pem`）；也可以把 PEM 内容或 base64 编码后的 PEM 放到 `GITHUB_APP_PRIVATE_KEY`；
3. 记录 App URL 中的 slug（`https://github.com/apps/<slug>`），填到 `GITHUB_APP_SLUG`；
4. 将上面填写的 **Webhook Secret** 放到 `GITHUB_WEBHOOK_SECRET`；
5. 在 **General** 页面复制 **Client ID** 填到 `GITHUB_CLIENT_ID`（代码默认值为 `Iv23liLCej2V68rcJYXk`），并生成 **Client secret** 填到 `GITHUB_CLIENT_SECRET`；只有配置了 `GITHUB_CLIENT_SECRET` 才会启用 dashboard；
6. 到 App 的 **Install App** 页面把 App 安装到目标仓库（或在服务首页点击安装按钮）；
7. 确认服务公网能通过 HTTPS 访问 `/healthz`，并且 GitHub 的 webhook 投递（App 的 **Advanced** 页面）没有非 2xx 响应。

### 多用户 / 多 installation

- 同一个 GitHub App 可以被多个用户/组织安装，每个 installation 有独立的 `installation_id`；
- 每个事件都带 `installation.id`，服务按 installation 换取并缓存短期 token，不同 installation 的权限互相隔离；
- `repos` 表记录仓库对应的 `installation_id`，读取配置、抓取 PR 状态和定时扫描都使用该 installation token；
- 同一进程只需要配置一套 App 凭据；多个 GitHub App 建议分开部署；
- dashboard 按登录 GitHub 用户的 login 与仓库 `owner` 匹配做数据隔离：用户只能看到 owner 为自己的仓库及其队列、阻塞原因、jobs 和 PR 规则调试结果。

## 2. 构建与镜像

本项目的 Dockerfile 不在镜像内编译二进制：CI 在 runner 上用 Go 工具链编译静态二进制，再把二进制复制进镜像。

本地构建镜像示例：

```sh
mkdir -p dist/linux-amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags='-s -w' \
  -o dist/linux-amd64/maintenance-bot .
docker build -t maintenance-bot:local .
```

- CI（`.github/workflows/ci.yaml`）包含 lint、test、go build、二进制构建和 `docker build`；
- Docker 工作流（`.github/workflows/docker.yml`）在 push 到 `master` 或 `v*` tag 时构建并推送 `ghcr.io/<owner>/<repo>`，tag 为 `latest`/版本号以及 `sha-<commit>`；
- 基础镜像使用 `gcr.io/distroless/static-debian13`（固定 digest）。

## 3. 运行

```sh
DATABASE_URL=data/maintenance-bot.v2.db \
GITHUB_APP_ID=123456 \
GITHUB_APP_PRIVATE_KEY_FILE=/path/to/private-key.pem \
GITHUB_WEBHOOK_SECRET=... \
GITHUB_APP_SLUG=maintenance-bot \
./maintenance-bot
```

Docker 运行示例：

```sh
docker run -d --name maintenance-bot \
  -p 8080:8080 \
  -v maintenance-bot-data:/data \
  -v "$PWD/private-key.pem:/run/secrets/github-app.pem:ro" \
  -e GITHUB_APP_ID=... \
  -e GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/github-app.pem \
  -e GITHUB_WEBHOOK_SECRET=... \
  -e GITHUB_APP_SLUG=maintenance-bot \
  -e DATABASE_URL=/data/maintenance-bot.v2.db \
  ghcr.io/trim21/maintenance-bot:latest
```

> 镜像默认工作目录为 `/`，默认 `DATABASE_URL=data/maintenance-bot.v2.db` 会写入 `/data/maintenance-bot.v2.db`，与 `VOLUME /data` 对应。也可以显式传入绝对路径。

### 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ADDR` | `:8080` | HTTP 监听地址 |
| `GITHUB_APP_ID` | 必填 | GitHub App ID |
| `GITHUB_APP_PRIVATE_KEY_FILE` | 与 `GITHUB_APP_PRIVATE_KEY` 二选一 | PEM 私钥文件路径（容器内路径，推荐只读挂载） |
| `GITHUB_APP_PRIVATE_KEY` | 与 `GITHUB_APP_PRIVATE_KEY_FILE` 二选一 | PEM 私钥内容，或 base64 编码后的 PEM；两者都未设置时启动失败 |
| `GITHUB_WEBHOOK_SECRET` | 必填 | Webhook secret |
| `DATABASE_URL` | `data/maintenance-bot.v2.db` | SQLite 文件路径；`postgres://...` 或 `postgresql://...` 使用 PostgreSQL |
| `CONCURRENCY` | `4` | worker 并发数 |
| `SCAN_INTERVAL` | `2h` | 仓库空闲多久后触发全量重扫；`0` 关闭。有 webhook 事件时即时触发扫描，只有连续无事件的空闲仓库才会在后台定时检查时被重扫（后台每分钟只查询数据库，不请求 GitHub API），用于发现时间条件、等待中的队列 PR，同时刷新默认分支 SHA 并清理旧 check run / delivery 记录 |
| `AUTO_MIGRATE` | `true` | 自动检测仍使用 `.github/mergify.yml` 的仓库并创建迁移 PR；设为 `false` 关闭 |
| `MIGRATION_START` | `2026-12-20` | 自动迁移的起始周日（UTC）；按仓库名哈希分配到后续每个周日批次 |
| `MIGRATION_WEEKS` | `20` | 自动迁移窗口的周数；默认从 `2026-12-20` 起 20 周内完成 |
| `CONFIG_PATH` | `.github/maintenance-bot.yaml` | 仓库内配置文件路径 |
| `GITHUB_APP_SLUG` | `maintenance-bot` | 首页安装链接使用的 GitHub App slug |
| `GITHUB_CLIENT_ID` | `Iv23liLCej2V68rcJYXk` | GitHub App 的 OAuth Client ID |
| `GITHUB_CLIENT_SECRET` | 未设置时禁用 dashboard | GitHub App 的 OAuth Client secret |
| `DASHBOARD_OAUTH_REDIRECT_URL` | `https://maintenance-bot.trim21.me/oauth` | dashboard OAuth 回调地址，必须与 GitHub App 的 Redirect URI 一致 |
| `DASHBOARD_SESSION_SECRET` | 回退到 `GITHUB_CLIENT_SECRET` | dashboard session cookie 的 HMAC 签名密钥 |
| `GITHUB_TOKEN` / `GH_TOKEN` | 仅 CLI 模式必填 | CLI 模式使用的个人 GitHub token |

### Dashboard

配置 `GITHUB_CLIENT_SECRET` 后服务会注册只读 dashboard：

- `/dashboard`：当前 GitHub 用户 owner 的仓库与迁移状态、合并队列、队列阻塞原因、jobs 与失败信息；
- `/dashboard/pr?repo=owner/name&pr=123`：只读评估该 PR 的规则和条件匹配明细，不修改 label、不合并、不创建 check run；
- `/dashboard/login`：跳转 GitHub App OAuth 登录；`/oauth` 为回调地址；`/dashboard/logout` 清除登录状态。

未登录访问会跳转到 `/dashboard/login`；访问非本人 owner 的仓库会返回 403。session cookie 有效期为 7 天，设置了 `HttpOnly` 和 `SameSite=Lax`，在 HTTPS 或反向代理传入 `X-Forwarded-Proto: https` 时带 `Secure`。

## CLI 模式（使用个人 GitHub token）

除了作为 GitHub App 运行 webhook 服务，也可以直接用你自己（仓库 owner）的 GitHub token 在本地或 CI 里运行一次规则，不需要创建/安装 GitHub App，也不需要 webhook。

```sh
go build -o maintenance-bot .
GITHUB_TOKEN=github_pat_xxx ./maintenance-bot run --repo owner/repo --pr 123
```

- `--repo owner/repo`：必填，目标仓库；
- `--pr N`：只处理这个 PR；省略时重扫该仓库所有 open PR；
- `--config`：仓库内配置文件路径，默认 `.github/maintenance-bot.yaml`；
- token 从 `GITHUB_TOKEN` 读取，没有时回退到 `GH_TOKEN`；
- 复用同一套规则引擎、队列和 SQLite/PostgreSQL 存储（`DATABASE_URL`、`CONFIG_PATH` 等环境变量同样生效）；
- token 权限需要与 GitHub App 等价：读取 contents、读写 pull requests、读写 issues（label）、读取/写入 checks（创建 Summary check run）和读取 commit statuses。经典 token 需要 `repo` scope，细粒度 token 需要相应仓库权限；
- CLI 模式只运行当前这次处理（例如某条 PR 的规则评估、label 操作、入队/合并）；CI 变化后的后续合并可以再次执行同一条命令或配合外部调度。

### 从 `.github/mergify.yml` 自动迁移

使用个人 token 可以把现有仓库的 `.github/mergify.yml` 转换成 `.github/maintenance-bot.yaml`，并在迁移 PR 中删除旧的 `.github/mergify.yml`：

```sh
GITHUB_TOKEN=github_pat_xxx ./maintenance-bot migrate --repo owner/repo
```

- `--repo owner/repo`：必填，目标仓库；
- `--branch`：迁移 PR 使用的分支名，默认 `ci/maintenance-bot-migrate-config`；
- `--dry-run`：只在标准输出打印转换后的 YAML，不创建分支和 PR；
- 转换器支持现有 Mergify 的常见条件/action 语法（`=`、`!=`、`>`/`>=`/`<`/`<=`、`*=`、`~=`、`-` 取反、`and`/`or`/`not`、`#` 计数属性、label/merge/queue/backport action）；列表字段（`label`、`approved-reviews-by`、`changes-requested-reviews-by`）的条件会转换成 `contains`/`matches`/`glob` 函数式条件；
- 转换后的内容会在创建 PR 前用新的配置解析器校验；校验不通过时命令会失败并报告错误；
- 如果目标仓库默认分支已经存在 `.github/maintenance-bot.yaml` 或迁移分支已存在，命令会报错退出。

Webhook 服务运行期间，PR 修改 `.github/maintenance-bot.yaml` 时还会自动创建 `Configuration` check run 校验新配置的合法性（需要 Checks 权限为 Read and write）；校验会检查完整的配置 schema 和条件语法，而不仅仅是 YAML 是否合法。

### Webhook 模式的自动迁移

服务启动后会在后台定期检查已安装仓库：默认分支存在 `.github/mergify.yml`、不存在 `.github/maintenance-bot.yaml` 且尚未创建过迁移 PR 时，自动创建迁移分支和 PR（删除旧 `.github/mergify.yml`，新增转换并校验过的 `.github/maintenance-bot.yaml`）。迁移 PR 不会自动添加 `ci:auto-merge`。

- 调度按 `sha256(owner/repo + ":4323") % MIGRATION_WEEKS` 分配周偏移，从 `MIGRATION_START`（默认 `2026-12-20`）起每个周日批次到期，并在周日内的确定性小时槽位触发；默认 20 周窗口覆盖 2026-12-20 至 2027-05-02，早于 Mergify 下线时间。默认 20 周调度在哈希函数内为少量已知仓库使用固定盐值，使当前待迁移集合保持约 3~4 个/周；新仓库仍走基础加盐哈希。未尝试过的仓库不持久化到期时间，每次都按仓库名实时计算；`migration_next_attempt_at` 仅用于失败重试、创建租约或打开 PR 的刷新时间。
- 迁移分支优先使用 `ci/maintenance-bot-migrate-config`；如果与仓库已有分支 ref 冲突，回退到 `maintenance-bot/migrate-config`。
- 迁移 PR 状态记录在 `repos.migration_*` 列：`not_created`、`creating`、`open`、`merged`、`closed`、`failed`、`skipped`。`open` 会定期通过 GitHub API 刷新；用户关闭的 PR 记录为 `closed`，不会自动重建；配置转换等永久错误记录为 `failed`；权限不足或临时 GitHub 错误会保留为未创建并按小时重试，补足权限后自动继续。
- 需要 GitHub App 的 `Contents: Read and write` 权限；缺少写权限时迁移状态会变为 `failed` 并在 `migration_error` 中记录原因。

## 4. 数据库

启动时自动建表（SQLite 和 PostgreSQL 通用）：

- `deliveries`：webhook delivery ID 去重；
- `repos`：见过的仓库、owner、name、`installation_id`、默认分支名、默认分支最新 commit SHA、更新时间，以及自动迁移状态/PR 信息/重试时间等 `migration_*` 字段；
- `jobs`：持久化任务队列（webhook/安装/手动命令/rescan；含 payload、status、attempts、available_at、lease_until、last_error）；HTTP webhook 和 worker 通过它解耦，worker 崩溃或重启后会自动恢复未完成任务；
- `queue_entries`：PR 入队记录（repo、queue_name、pr_number、入队时 head_sha、Bot update-branch 的回滚目标 rollback_sha 和产生的 merge_head_sha、enqueued_at）；
- `repo_configs`：按 `(repo, commit_sha, path)` 缓存的默认分支配置文件内容；
- `check_runs`：记录每个 `(repo, head_sha, check_name)` 对应的 check run ID，用于重复评估时更新已有 check run；
- `queue_blocks`：记录 PR 出队/失败时的 head SHA 和原因，避免同一 head SHA 反复入队失败；
- `repo_locks`：数据库级仓库租约锁，多实例部署时串行处理同一仓库。

配置文件按默认分支 commit SHA 缓存：首次遇到仓库时读取一次分支 head 写入 `repos.default_branch_sha`，之后 push 到默认分支会更新该 SHA 并重新获取配置；SHA 不变时直接使用内存/数据库缓存，不重复请求 GitHub Contents API。

时间列使用数据库原生时间类型：PostgreSQL 使用 `timestamptz`，SQLite 使用 `datetime`（驱动层统一按 UTC 读写，避免 SQLite 无时区类型带来的比较/排序问题），Go 侧均为 `time.Time`。

SQLite 默认单连接（WAL、busy_timeout），适合单实例部署；默认使用 `data/maintenance-bot.v2.db`。PostgreSQL 若仍是旧 schema，启动会直接报错，需要删库重建。PostgreSQL 直接使用 DSN，支持多实例并发；同一仓库的 work 通过 `repo_locks` 数据库租约串行化。

## 5. 健康检查与日志

- `GET /healthz` 返回 `200 ok`，可用于探活；
- 日志使用 `rs/zerolog` 输出结构化 JSON/文本日志；
- 常见日志关键字：
  - `config not found, skip`：仓库没有配置文件，正常跳过；
  - `parse config ...`：配置解析失败，需要检查 `.github/maintenance-bot.yaml`；
  - `pull request enqueued` / `pull request dequeued`：队列状态变化；
  - `rescan pull request failed` / `job failed`：GitHub API 调用或任务失败；
  - `update pull request branch failed` / `queue merge failed` / `direct merge failed`：合并或更新分支失败。

## 6. 安全与限额

- `check[...]` 条件只按 check 名称匹配，不校验 check 的来源 workflow 或 App，且同名结果任意一个 `success` 即满足；Bot 不会因为 PR 修改或新增 `.github/workflows/*` 而额外拦截。依赖 check 门禁自动合并时，需要由仓库通过分支保护/ruleset、CODEOWNERS 或 GitHub Actions 的 fork workflow 审批设置保护 CI 定义，并保证被引用的 check 名称在全仓库唯一；
- 配置来自租户仓库，按不可信输入处理：
  - 配置大小上限 64 KiB、规则数上限 200、单规则条件数上限 100、嵌套深度上限 16；
  - 条件只解析成受控的 `Condition` 树；
  - 正则和 glob 在解析时编译成 RE2（线性时间），不会出现回溯爆炸；
  - check runs/statuses/reviews/review threads/变更文件/仓库列表都按 GitHub 分页响应翻到底，不再截断；
- webhook 请求有 5 MiB body 限制，并校验 `X-Hub-Signature-256` HMAC；
- dashboard 使用 GitHub App OAuth 确认访问者身份，OAuth state 与 session cookie 都经过校验/HMAC 签名；所有数据按仓库 owner 过滤，PR 调试为只读操作；
- 同一仓库的任务通过数据库仓库锁串行执行，避免并发合并/改标签冲突；锁有 10 分钟 TTL，进程异常退出后会自动过期；
- 后台 job worker 与 HTTP server 目前在同一进程启动，但两者只通过数据库 `jobs` 表交接；后续可以直接拆成独立 worker 进程。worker 运行时会续租 job lease，失败按 15 秒起指数退避重试（最长 30 分钟），trigger 式重放依赖幂等收敛；
- webhook 处理使用单个数据库事务写入 delivery、repo 与 job，事务失败返回 500 让 GitHub 重试；成功返回 200 前任务已经持久化，不会因进程重启丢失；
- 同一个事件 delivery ID 在数据库中只处理一次。

## 7. 常见问题

- **webhook 返回 401**：`GITHUB_WEBHOOK_SECRET` 与 GitHub App 设置不一致，或代理修改了请求体。
- **安装后仓库还没被扫描**：确认 `installation` / `installation_repositories` 事件已订阅；Bot 会同步 installation 的仓库列表并触发 rescan。如果事件丢失，收到该仓库的任意订阅事件后也会写入 `repos` 表。
- **合并总是失败**：检查 App 权限（Pull requests write、Issues write）、仓库分支保护规则、GitHub API 返回错误日志。
- **SQLite 权限错误**：确保容器/进程对 `DATABASE_URL` 所在目录有写权限（Docker 挂载 `/data` 时使用 `/data/maintenance-bot.v2.db`）。
- **没有收到 webhook**：确认 GitHub App 的 Webhook URL 可从公网访问、已勾选所需事件、App 已安装到对应仓库。
