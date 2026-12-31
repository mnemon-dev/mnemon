# 开发与部署

[English](../DEPLOYMENT.md) · **中文**

## 本地开发

前置要求：

- Go 1.24.6 或 1.24 系列的更高版本
- Node.js 22 或更高版本（用于 npm 包测试）
- `make`
- `jq`，仅在运行可选的 CLI E2E/集成测试套件时需要

常用命令：

```bash
make deps
make build-all         # mnemon、mnemon-index 和 mnemon-horizon
make test              # 确定性 CI 测试套件
make test-integration  # CLI 端到端测试、完整 Go 测试套件和竞态检查
make install
```

手动测试时使用项目本地的数据目录：

```bash
MNEMON_DATA_DIR=.mnemon-dev ./bin/mnemon store create default
MNEMON_DATA_DIR=.mnemon-dev ./bin/mnemon remember --no-diff "Local development memory" --cat fact --imp 3
MNEMON_DATA_DIR=.mnemon-dev ./bin/mnemon recall "development memory"
```

## 容器开发

创建本地环境文件：

```bash
cp .env.example .env
```

在 Go 开发镜像内启动 shell：

```bash
make compose-dev
```

在容器内：

```bash
make build
make test
```

## 容器部署

构建运行时镜像：

```bash
make docker-build
```

运行一条命令，并将持久化数据挂载到 `/mnemon`：

```bash
docker run --rm \
  -v mnemon-data:/mnemon \
  --env-file .env \
  mnemon-dev/mnemon:dev status
```

或者使用 Docker Compose：

```bash
cp .env.example .env
make compose-up
docker compose run --rm mnemon recall "query"
make compose-down
```

## 可选嵌入向量

Mnemon 不依赖嵌入向量也能工作。Compose 的 embeddings profile 提供默认的
基于 Ollama 的向量搜索配置：

```bash
docker compose --profile embeddings up -d ollama
docker compose exec ollama ollama pull nomic-embed-text
docker compose run --rm mnemon embed "hello"
```

相关的环境变量有：

- `MNEMON_EMBED_ENDPOINT`
- `MNEMON_EMBED_MODEL`
- `MNEMON_EMBED_PROTOCOL`
- `MNEMON_EMBED_API_KEY`
- `MNEMON_EMBED_DIMENSIONS`

对于宿主机上的 Ollama，在 Docker Desktop 上将
`MNEMON_EMBED_ENDPOINT=http://host.docker.internal:11434`；在 Linux
部署中则使用宿主机的网关地址。

也可以选择外部的 OpenAI 兼容服务器，端点以 `/v1` 结尾，例如
`MNEMON_EMBED_ENDPOINT=http://host.docker.internal:18000/v1`。将
`MNEMON_EMBED_MODEL` 设置为该服务器提供的模型，需要认证时再设置
`MNEMON_EMBED_API_KEY`。只要服务器不在可信的本地网络内，就应使用 HTTPS。

## 发布部署

带 tag 的发布由 `.github/workflows/release.yml` 处理。GoReleaser 为
`mnemon`、`mnemon-index` 和 `mnemon-horizon` 发布各自的归档文件和
Homebrew cask。npm 任务只暂存六个原生 `mnemon` 二进制文件，校验宿主机
启动器，然后发布 `@mnemon-dev/mnemon`。

长期存在的仓库 secret：

- `HOMEBREW_TAP_TOKEN`，仅在发布 Homebrew tap 时需要

首次发布 npm 包之前，先预留 `@mnemon-dev` npm scope，并添加一个可以
引导发布公开包 `@mnemon-dev/mnemon` 的细粒度 `NPM_TOKEN` 仓库 secret。
在那次首次带 tag 发布之后：

1. 在 npm 上将 `mnemon-dev/mnemon` 和 `release.yml` 配置为该包的
   GitHub Actions [trusted publisher](https://docs.npmjs.com/trusted-publishers/)，
   允许直接执行 `npm publish`。
2. 运行下一次带 tag 发布，并确认 npm 已记录 GitHub Actions 为其
   trusted publisher。
3. 删除 `NPM_TOKEN` 仓库 secret，并吊销引导用的 token。

npm 发布任务使用 Node.js 24，只申请无 token 可信发布所需的 OIDC 权限。
npm 会自动将每次发布与 workflow 绑定并记录 provenance；`--provenance`
也覆盖那一次性的 token 引导发布。

一个 tag 是唯一的版本来源。对于 `v1.0.0`，workflow 会发布六个平台版本，
例如 `1.0.0-darwin-arm64`，然后最后发布 `1.0.0` CLI meta-package。
该 meta-package 通过 npm alias 固定每个平台的版本。稳定 tag 会推进
`latest`；预发布 tag 会推进 `next`。最后发布 meta-package 可以避免
npm 用户看到不完整的发布。

发布是可安全重试的：已经发布的不可变版本会被跳过，因此失败的
`npm-release` 任务可以直接重跑，无需重新构建或重新发布 GitHub release。

在不发布的情况下创建本地 snapshot 构建：

```bash
make release-snapshot
```

npm 暂存工具消费 GoReleaser 的 `dist/artifacts.json`；它们不维护第二套
构建矩阵。可以用以下命令单独验证它们：

```bash
npm test --prefix npm/cli
```
