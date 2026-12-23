# maintenance-bot 用户文档

本文面向安装并使用 `maintenance-bot` 的仓库用户，说明如何编写仓库内的规则配置。

## 配置文件

配置文件放在仓库默认分支的 `.github/maintenance-bot.yaml`。

- 每次 PR 相关事件、CI 事件、push 到默认分支和定时扫描时都会重新读取配置；
- 配置最大 64 KiB、最多 200 条规则、单条规则最多 100 个条件、逻辑嵌套深度最多 16；
- 配置解析失败时会记录日志并跳过该仓库的本次处理，不会执行一半规则；
- 配置文件不存在时该仓库会被跳过。

## 示例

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
      - commits-behind == 0
      - or:
          - approved-count >= 1
          - 'contains(labels, "ci:auto-merge")'
      - not:
          and:
            - "head =* renovate/lockfile-maintenance-*"
            - "created-at > 24h ago"
      - check[ci-checks] == success
    actions:
      queue:
        name: default
```

## 规则评估结果（Summary Check）

每次评估 PR 后，Bot 会在 PR 的当前 head commit 上创建或更新名为 `Summary` 的 GitHub check run，标题和详情页会列出：

- 每条规则是否匹配（`matched` / `not matched`）以及对应 action；
- 每个条件及其嵌套 `all of` / `any of` / `not` 子条件的满足情况（`[x]` / `[ ]`）；
- 带 `merge` / `queue` action 的规则下方会单独列出 `Implicit conditions` 小节，展示 Bot 在执行阶段强制检查的隐式条件（目前为 `not(conflict)`），无需在配置中重复编写。

同一个 head commit 的重复评估会更新同一个 check run，不会重复堆积同名 check run。可以在 PR 的 Checks 列表中打开 `Summary` 的 Details 查看为什么某条规则没有生效。

### 配置文件校验（Configuration Check）

如果 PR 修改了 `.github/maintenance-bot.yaml`（包括新增、修改或删除该文件），Bot 会对 PR head 上的新配置文件运行完整的配置解析和 schema 校验，并在该 PR 上创建或更新名为 `Configuration` 的 check run：

- 配置合法：conclusion 为 `success`；
- 配置不合法（YAML 语法错误、未知字段/action、条件语法错误、超过大小/规则数/条件数限制等）：conclusion 为 `failure`，详情页会显示解析错误信息，并且该 PR 不会入队或自动合并；
- 配置文件被删除：conclusion 为 `neutral`。

该检查使用与 Bot 运行时相同的配置解析器，因此只检查 YAML 是否合法并不够，还必须符合 maintenance-bot 的配置语法。即使默认分支还没有配置文件，首次添加配置文件的 PR 也会得到该检查。

### 合并队列状态（Merge Queue Check）

Bot 会在 PR 的当前 head commit 上创建或更新名为 `Merge Queue` 的 check run，用来说明队列状态和原因：

- `Queued`：已入队及当前队列位置；
- `Waiting for checks`：等待哪些 check；
- `Updating branch`：正在把 base 分支合并进 head，等待新 CI；
- `Waiting for mergeability`：等待 GitHub 确认可合并；
- `Removed from queue`：出队原因（冲突、draft、配置校验失败、分支 ruleset 缺少审批、check 失败、条件不满足、合并失败等）；
- `Not queued` / `Not merged`：规则匹配但被 draft、配置校验或分支 ruleset 审批要求阻止；
- `Merged`：已从队列或直接合并。

Bot 会读取仓库分支 ruleset 的要求并在合并前校验：

- 仓库设置和 ruleset 的合并方式：先读取仓库的 `allow_merge_commit` / `allow_squash_merge` / `allow_rebase_merge`，再与 ruleset 的 `allowed_merge_methods` 取交集；队列规则未显式设置 `merge_method` 时从允许的方法中选择（优先 merge > squash > rebase），显式配置了不被允许的方法时阻止合并；
- `required_approving_review_count`：审批数不足时阻止入队/合并；
- code owner review、required reviewers、`required_review_thread_resolution`：review thread 未全部解决或 review decision 未通过时阻止；
- `required_status_checks`：同名 check 有任意一个 success/neutral/skipped 即满足，失败或仍在等待时阻止；
- `require_extra_approval_for_unattributed_changes`：GitHub 返回 review decision 为 `REVIEW_REQUIRED` 时要求额外审批。

不满足时会在 `Merge Queue` check 中说明原因并阻止合并；require deployments/signatures/workflows 等无法在 Bot 侧完整判定的 ruleset 规则仍由 GitHub merge API 兜底，失败时出队并记录原因。

## 手动命令

在 PR 评论中发送以下命令（需要评论者是仓库 OWNER / MEMBER / COLLABORATOR）：

- `@maintenance-bot refresh`：重新扫描并评估当前 PR，然后继续处理队列；
- `@maintenance-bot dequeue`：把当前 PR 移出合并队列；
- `@maintenance-bot requeue`：移除当前 PR 的 `dequeued_label` 和失败记录并重新扫描评估，用于修复问题或确认 CI 恢复后重新入队。

App 需要订阅 `issue_comment` 事件。

## 条件语法

`conditions` 是列表，列表内所有条件隐式 AND。复杂逻辑可以用 YAML map 表示：

```yaml
conditions:
  - base == master
  - or:
      - approved-count >= 1
      - 'contains(labels, "ci:auto-merge")'
  - not:
      and:
        - "head =* renovate/lockfile-maintenance-*"
        - "created-at > 24h ago"
```

也可以使用更紧凑的函数式字符串（适合较短的嵌套条件）：

```yaml
conditions:
  - base == master
  - 'or(["approved-count >= 1", "contains(labels, ci:auto-merge)"])'
  - 'not(and(["head =* renovate/lockfile-maintenance-*", "created-at > 24h ago"]))'
```

- 支持 `not(expr)`、`and([...])`、`or([...])`，可以任意嵌套；
- 列表中的叶子条件可以加引号；含逗号、引号或转义字符时使用双引号字符串；
- 仍兼容 `not:` / `and:` / `or:` 的 YAML map 写法以及 `not conflict` 简写。

### 函数式条件

- `not(expr)`：对单个条件取反，例如 `not(head =* renovate/*)`、`not(title =~ "(?i).*\\[wip\\].*")`；
- `and([...])` / `or([...])`：对所有子条件做 AND / OR，可以嵌套，例如 `not(and(["head =* renovate/lockfile-maintenance-*", "created-at > 24h ago"]))`；
- 子条件可以是一个表达式字符串（通常用双引号包起来），也可以是嵌套的函数调用；
- 列表字段（`labels`、`approved-by`、`changes-requested-by`）使用函数式条件：
  - `contains(field, "value")`：列表包含该值，例如 `contains(labels, "ci:auto-merge")`；
  - `matches(field, "regex")`：列表中任意一项匹配 RE2 正则（整串匹配），例如 `matches(labels, "ci:.*")`；
  - `glob(field, "pattern")`：列表中任意一项匹配 glob（整串匹配），例如 `glob(labels, "ci:*")`；
  - 取反使用 `not(...)`，例如 `not(contains(labels, "ci:manual-merge"))`；
- 旧版的 `label ==` / `label !=` / `label =~` / `label =*` 以及 `approved-by`、`changes-requested-by` 的运算符写法已移除；
- `!~` 和 `!*` 已移除，取反统一使用 `not(...)`；标量字段的 `!=` 运算符保留。

### 运算符

| 运算符 | 含义 |
| --- | --- |
| `==` / `!=` | 相等 / 不等（用于标量字段） |
| `>` / `>=` / `<` / `<=` | 数值或时间比较 |
| `=~` | RE2 正则，**整串匹配**；`(?i)` 等内联 flag 可用 |
| `=*` | glob，整串匹配：`*` 匹配任意字符（含 `/`），`?` 匹配单字符 |

- 字符串值里含空格时加引号，例如 `title =~ "(?i).*\\[wip\\].*"`；
- 取反统一使用 `not(...)`，例如 `not(title =~ "...")`、`not(head =* renovate/*)`；不再支持 `!~` / `!*`；
- 以 `#` 开头的字段名在 YAML 中需要加引号；
- 正则使用 Go RE2 引擎，线性时间；`=~` 是整串匹配，做子串匹配需要自己写 `.*`；
- glob 也是整串匹配，`head =* renovate/lockfile-maintenance-*` 会匹配整个 head 分支名。

### 字段

| 字段 | 含义 |
| --- | --- |
| `base`、`head`、`author`、`title` | PR 字符串字段 |
| `head-repo` | PR 来源仓库的 `owner/repo`（fork PR 为 fork 仓库名，fork 已删除时为空）；使用与 `base`/`head` 相同的字符串运算符，可用于显式限制或匹配来源仓库 |
| `labels` | PR 标签集合；用 `contains(labels, "x")` 判断包含，`matches`/`glob` 匹配任意标签名 |
| `conflict`、`draft`、`merged`、`closed` | 布尔条件，直接写字段名；取反用 `not` |
| `commits-behind` | head 落后 base 的提交数 |
| `approved-by` | 当前批准 review 的用户名列表；只统计对当前 head commit 给出 `APPROVED` 且拥有仓库写权限（admin/maintain/write）的用户；用 `contains`/`matches`/`glob` 判断成员或匹配任意成员 |
| `approved-count` | 当前批准 review 的用户数（过滤规则同 `approved-by`） |
| `changes-requested-by` | 当前 request changes review 的用户名列表；用 `contains`/`matches`/`glob` 判断成员或匹配任意成员 |
| `changes-requested-count` | 当前 request changes review 的用户数 |
| `review-threads-unresolved` | 未解决的 review thread 数（通过 GraphQL 查询） |
| `created-at` | PR 创建时间，与 `now - duration` 的时间点比较；如 `created-at > 24h ago` 表示最近 24 小时内创建。支持 `d`/`h`/`m`/`s` 和 `HH:MM[:SS]` |
| `check[<name>]` | 指定 check run 或 commit status 的状态，如 `check[ci-checks] == success`；支持 `==` / `!=`，状态值见下文 |

#### check 状态说明

- 语法为 `check[<name>] == <state>` 或 `check[<name>] != <state>`；check 名称带空格或特殊字符时加引号，例如 `check["build (linux)"] == success`；
- 状态支持 `success`、`failure`、`neutral`、`skipped`、`pending`、`missing`；
- 同名 check run / commit status 的全部结果都会保留；`==` 的含义是“同名结果中有任意一个匹配该状态即满足”，`!=` 表示没有任何同名结果匹配该状态，与 Mergify 行为一致；
- commit status 的 context 如果没有同名 check run 会被合并进来；
- `success`、`neutral`、`skipped`、`pending`、`failure`（包括 `timed_out`、`cancelled`、`action_required`、`failure`、`error` 等）可以区分；
- 不存在的 check 视为 `missing`，`check[xxx] == success` 为 false。

> **安全提示**：`check[...]` 只按名称匹配，不校验产生该 check 的 workflow 或 GitHub App；同时 `== success` 采用“同名结果中任意一个成功即满足”的语义。PR 可以通过修改或新增 `.github/workflows/*` 来影响 check 结果，两个 workflow 发出同名 check 也可能互相抵消失败。因此依赖 `check[...]` 门禁自动合并时，请保持被引用 check 名称在全仓库唯一，并通过分支保护/ruleset、CODEOWNERS 或 GitHub Actions 的 fork workflow 审批设置限制不可信 PR 修改 CI 定义；Bot 不会额外拦截修改 workflow 文件的 PR。

#### created-at 说明

`created-at` 比较的是 PR 创建时间与相对时间点 `now - duration`，语义与 Mergify 一致：`created-at > 24h ago` 表示 PR 在最近 24 小时内创建（年龄小于 24 小时），`created-at <= 24h ago` 表示 PR 创建已满 24 小时（年龄大于等于 24 小时）。`created-at <= 48:00 ago` 表示创建已满 48 小时。

时间条件不依赖新的 PR 事件：有事件时会即时触发扫描；如果整个仓库连续 `SCAN_INTERVAL`（默认 2 小时）没有任何事件或扫描，服务会安排一次空闲仓库的全量扫描。因此例如 PR 创建满 48 小时后，即使期间没有任何 CI/评论事件，也会在仓库空闲后的扫描中被评估并执行对应 action。

## Action

### `label`

支持：

```yaml
actions:
  label:
    add:
      - ci:auto-merge
    remove:
      - waiting-approval
    toggle:
      - conflict
    remove_all: false
```

语义：

- 规则条件匹配时，执行 `add`、`remove`、`toggle` 的添加部分；`remove_all: true` 会移除当前 PR 所有标签；
- `toggle` 规则在条件**不匹配**时，会自动移除该规则 `toggle` 列表里的标签，用来维持“标签反映条件状态”；
- 标签不存在时 GitHub 的添加标签 API 会创建它（自动分配颜色）；
- 只有当前 PR 没有该标签时才调用添加，只有存在时才调用删除，避免重复 API 请求。

> 注意：避免两条规则分别反复 add/remove 同一个标签，否则每次变更都会重新触发评估，可能互相覆盖。

### `merge`

```yaml
actions:
  merge:
    method: squash   # merge / squash / rebase，默认 merge
```

条件匹配、PR 可合并（非 conflict、GitHub `mergeable == true`）时直接调用合并 API。由于没有经过队列，条件里通常应包含 `commits-behind == 0`。

### `queue`

```yaml
merge_queue:
  max_parallel_checks: 1
  queued_label: "ci:queued"
  dequeued_label: "ci:dequeued"

queue_rules:
  - name: default
    update_method: merge   # 目前只支持 merge
    # merge_method: squash

pull_request_rules:
  - name: automatic merge
    conditions:
      - base == master
      - approved-count >= 1
      - check[ci-checks] == success
    actions:
      queue:
        name: default
```

队列行为：

- 队列里可以同时有多个 PR，但同一队列同一时间只处理队头 PR；
- 规则匹配后 PR 入队，记录入队时的 head commit，并加上 `queued_label`、移除 `dequeued_label`；
- 队头处理流程：
  1. 若 PR 已关闭、是 draft、配置校验失败、或分支 ruleset 要求更多审批，出队/阻止合并；
  2. 若 PR 与 base 冲突，出队；
  3. 若 `commits-behind > 0`，调用 GitHub update-branch 把 base 合并进 head，等待新 head 的 CI；update-branch 失败也会出队并在 `Merge Queue` check 说明原因；
  4. 规则条件重新满足、PR mergeable 且满足仓库/ruleset 合并方式时，按规则配置或仓库与 ruleset 共同允许的 `merge_method` 合并，继续处理下一个 PR；
  5. 条件不再满足：如果规则引用的 check 还在 pending/missing，继续等（不会自动超时；可以用 `@maintenance-bot dequeue` 手动移出卡住的队头）；如果 check 失败或条件确定不满足，出队并处理下一个；
  6. merge API 失败时会出队并在 `Merge Queue` check 中显示具体错误，避免队头永久阻塞；
- 如果 Bot 用 update-branch 给 PR head 产生了 merge commit，随后 PR 在队列中失败或出队，Bot 会把 PR 分支 revert（force update ref）回该次更新前的 head commit，恢复到入队前的代码/审批状态；如果期间用户又推送了新 commit，则不会强行覆盖用户提交。回滚使用 GitHub Git refs API，需要 Contents write 权限，并且 PR 分支不能禁止 force push；fork PR 分支无法由 base 仓库 App 更新，不会回滚；
- 出队时移除 `queued_label`、加上 `dequeued_label`；PR 重新入队或出现新 commit（`synchronize` 事件）时移除 `dequeued_label`；
- 出队时会把当前 head SHA 和原因记录到数据库，空闲扫描不会在同一个 head SHA 上反复自动入队/失败；新的 commit、针对该 PR 的事件或 `@maintenance-bot requeue` 会清除记录并重试。

队列顺序与扫描：

- 队列顺序按“第一次发现该 PR 满足条件”的先后排列；同一批扫描中按扫描顺序入队；
- 与具体 PR 相关的事件（`pull_request`、`pull_request_review`、带关联 PR 的 `check_run completed`、`@maintenance-bot refresh` 等）只重新扫描对应 PR，然后继续处理队列，不会触发全仓库 open PR 扫描；
- `status` 事件和没有关联 PR 的 `check_run completed` 会按 commit SHA 查找关联的 open PR，只扫描这些 PR；找不到 PR 时忽略；
- push 到默认分支只更新默认分支 SHA 并比较配置文件内容：只有 `.github/maintenance-bot.yaml` 变化才全量重扫所有 open PR，只改代码时仅处理 merge queue；
- 全仓库 open PR 扫描只由空闲定时扫描、安装初始化以及手动不带 `--pr` 的 CLI 触发，按 PR 号从小到大处理；`check_run` 只处理 `completed` 动作；
- 扫描顺序会转换为数据库中的入队时间顺序写入 `queue_entries`，队列处理时每步都从数据库读取队头，重启不丢失且不依赖进程内状态。

当前限制：

- `max_parallel_checks` 只支持 `1`；
- `update_method` 只支持 `merge`。

### 多分支 backport

多分支维护仓库的 backport 由仓库自己的 GitHub Action（例如 `korthout/backport-action`）处理；`maintenance-bot` 负责 label、自动合并和队列。

## 常见配置模式

### 只给冲突 PR 打标签

```yaml
pull_request_rules:
  - name: label conflicts
    conditions:
      - conflict
    actions:
      label:
        toggle:
          - conflict
```

### 依赖升级 PR 自动打 auto-merge 标签

```yaml
pull_request_rules:
  - name: label dependency updates
    conditions:
      - or:
          - author == renovate[bot]
          - author == dependabot[bot]
      - 'contains(labels, "dependencies")'
      - 'not(contains(labels, "ci:manual-merge"))'
    actions:
      label:
        add:
          - ci:auto-merge
```

### 直接 squash 合并

```yaml
pull_request_rules:
  - name: automatic squash merge
    conditions:
      - base == master
      - commits-behind == 0
      - or:
          - approved-count >= 1
          - 'contains(labels, "ci:auto-merge")'
      - check[lint] == success
      - check[test] == success
    actions:
      merge:
        method: squash
```

## 配置文件位置

`maintenance-bot` 只读取默认分支上的 `.github/maintenance-bot.yaml`。配置中的 `pull_request_rules` 支持的条件和 action 以本文档为准。
