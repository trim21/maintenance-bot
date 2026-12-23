# maintenance-bot

轻量级 Go GitHub App Bot，用来管理 PR 自动化：

- 按仓库配置自动打 / 删 / 切换 label；
- 按条件自动合并 PR（merge / squash / rebase）；
- 自己实现的串行 merge queue（不依赖 GitHub 原生 merge queue）；
- 内置 `/dashboard` 只读页面，用 GitHub App OAuth 登录后按仓库 owner 查看队列、jobs 和 PR 规则调试。

## 文档导航

- **[用户文档](docs/user-guide.md)**：在仓库里写 `.github/maintenance-bot.yaml` 规则，包括条件语法、字段、action 和队列行为。
- **[部署与运维文档](docs/operator-guide.md)**：注册 GitHub App（逐项填写字段、Redirect URI、Setup URL、Webhook、权限与事件）、环境变量、SQLite/PostgreSQL、Docker 部署和排查。
- **[开发文档](docs/developer-guide.md)**：代码结构、事件处理流程、规则引擎接口、队列状态机、测试和扩展方式。

## 快速开始

1. 注册 GitHub App：Homepage URL 填 `https://<host>/`，`Redirect URI` 必填 `https://<host>/setup`（不勾选 OAuth 用户授权），Setup URL 填 `https://<host>/setup` 并勾选 Redirect on update，Webhook URL 填 `https://<host>/webhook`、Secret 与 `GITHUB_WEBHOOK_SECRET` 一致；按部署文档授予权限并订阅所需事件。
2. 部署服务，配置 `GITHUB_APP_ID`、`GITHUB_APP_PRIVATE_KEY_FILE`（挂载私钥 PEM 文件，或用 `GITHUB_APP_PRIVATE_KEY`）、`GITHUB_WEBHOOK_SECRET`（详见部署文档）。
3. 用户访问首页 `/` 或直接打开 `https://github.com/apps/<GITHUB_APP_SLUG>/installations/new` 在 GitHub 上安装 App。
4. 在目标仓库添加 `.github/maintenance-bot.yaml`，规则写法见用户文档。PR 上会显示 `Summary`、`Configuration`（配置变更时）和 `Merge Queue` check run；维护者可在 PR 评论中发送 `@maintenance-bot refresh` 或 `@maintenance-bot dequeue`。

## 使用个人 Token 运行 CLI

如果不想安装 GitHub App，可以用自己的 GitHub token 直接对某个仓库或 PR 运行一次规则：

```sh
go build -o maintenance-bot .
GITHUB_TOKEN=github_pat_xxx ./maintenance-bot run --repo trim21/transmission-rpc --pr 689
```

省略 `--pr` 会重扫该仓库所有 open PR。也可以把旧 `.github/mergify.yml` 自动迁移成 `.github/maintenance-bot.yaml` 并创建 PR：

```sh
GITHUB_TOKEN=github_pat_xxx ./maintenance-bot migrate --repo trim21/transmission-rpc
```

加 `--dry-run` 只打印转换结果。详见[部署与运维文档](docs/operator-guide.md#cli-模式使用个人-github-token)。

## 开发

```sh
go test ./...
go test -race ./...
go test -cover ./...
go vet ./...
golangci-lint run
```

更详细的架构与扩展说明见 [开发文档](docs/developer-guide.md)。

## License

MIT
