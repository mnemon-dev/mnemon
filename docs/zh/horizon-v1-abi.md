# Mnemon Horizon v1 HTTP 与 CLI 接口

[English](../horizon-v1-abi.md) · **中文**

本页对应独立的 `mnemon-horizon` 二进制。`mnemon` 的经典记忆库和 `mnemon-index` 的本地索引分别使用自己的命令与数据目录。

## 运行方式

| 场景 | 用法 |
|---|---|
| 直接访问本机数据 | 数据命令使用 `--local --user-id demo --data-root /absolute/path`。`--state-dir` 指定客户端操作日志目录。 |
| 启动服务 | `mnemon-horizon serve --listen 127.0.0.1:8090 --data-root /absolute/path --auth-key-env HORIZON_API_KEY` |
| 访问服务 | 使用 `--url http://127.0.0.1:8090` 和 `--auth-key-env` 指向的凭证环境变量。`--local` 与 `--url` 互斥。 |
| 手动维护 | 由服务所有者以 `--consolidate off` 启动服务，再提交带原文证据的 `/v1/maintain` 请求。 |
| 内置整理 | 配置模型后显式调用 `/v1/consolidate`，或选择 `--consolidate on-add` 或 `background`。 |

从 `--memory-config`、默认配置文件 `~/.config/mnemon-horizon/memory-config.json` 或环境变量加载模型设置。`OPENAI_API_KEY`、`DEEPSEEK_API_KEY` 和 `MNEMON_HORIZON_LOCAL_BASE_URL` 都可能启用模型。`--local` 仅决定执行位置，`--consolidate off` 仅关闭自动整理。需要零模型验证时使用快速上手中的空白环境。

## 数据面

请求使用 UTF-8 JSON，`Content-Type: application/json`。在 `Authorization` 请求头中传入 `Bearer <token>`。服务主密钥允许指定租户，POST 请求体或 GET 查询参数提供 `userId`。受限令牌绑定租户，只能使用获授权的范围。管理员令牌独立配置。

| 路由 | 权限 | 主要参数和结果 |
|---|---|---|
| `GET /`、`GET /health`、`GET /ready` | 探活 | 可达性与服务就绪状态 |
| `POST /v1/write` | `sources` | 向 `sourceId` 原子写入记录，返回记录、版本、分块引用及操作 ID |
| `POST /v1/consolidate` | `sources` | 指定 `sourceId` 或 `sourceIds`，对待处理记录运行内置整理 |
| `POST /v1/search` | `views` | 传入 `query`，可用 `sourceIds`、`topK`、`maxCharacters` 和 `recent` 限定检索，返回内容和引文 |
| `POST /v1/resolve` | `views` | 按 `chunkIds` 回读引文，可传 `expandContext`、`neighborChunks` 和 `maxExpandChars` |
| `POST /v1/maintain` | 仅所有者，自动整理关闭 | 提交 `opId` 和 `plan`，以待处理原文为证据维护脉络 |
| `POST /v1/compose` | `views` | 以 `action` 和 `id` 组合、读取或删除引用式 View |
| `GET /v1/operations/{opId}`、`POST /v1/operations/get` | `operations` | 使用操作 ID 查询状态和结果 |
| `GET /v1/events` | `views` | SSE 事件流，按令牌的租户和权限过滤 |

早期预览接口 `/v1/add`、`/v1/sources/*`、`/v1/workspace/*`、`/v1/views/*` 和 `/v1/citations/resolve` 已移除。`--mode full` 和 `--mode lite` 使用上表的路由。切换模式不会恢复旧路由。

## 记录与证据

一次写入可用顶层 `content`、嵌套 `record`、`records` 数组或 `jsonl` 字符串，选择其中一种。请求体限制为 4 MiB，批次最多 500 条。单条记录可包含 `id`、`content`、`role`、`locator`、`title`、`eventAt` 和 `supersedes`。时间用 RFC 3339 表示。可为 `record` 或 `records` 中的内容提供 `contentHash`，使用 SHA-256 十六进制值或前 32 个十六进制字符。

给会话消息补充 `position` 时，使用嵌套记录或 JSONL。角色须为 `user` 或 `assistant`。`session` 和可选的 `turn` 使用 1 到 128 个英文字母、数字、点、下划线或短横线。`ordinal` 为非负整数。示例以 `POST /v1/write` 开始。

```json
{
  "userId": "demo",
  "opId": "write-demo-1",
  "sourceId": "discussion",
  "record": {
    "id": "m2",
    "role": "assistant",
    "content": "SQLite.",
    "position": {"session": "demo", "ordinal": 2}
  }
}
```

同一来源内使用稳定的记录 ID。完全相同的重送可复用已有记录。给原文相同、仍待整理的旧消息补录位置时使用新的 `opId`，保留原有记录和分块 ID。已知位置出现冲突会拒绝写入。修改原文时显式传入 `writeMode: "replace"`，并可用 `ifVersion` 检查预期版本。

### 手动维护脉络

使用相同租户和来源，将下列请求发送到 `POST /v1/maintain`。示例的 `hash` 是 `SQLite.` 这 7 个字节的完整 SHA-256，末尾没有换行。`[start, end)` 按原文 UTF-8 字节计数。`document` 对应写入时的记录 ID。

```json
{
  "userId": "demo",
  "opId": "maintain-demo-1",
  "plan": {
    "evidence": [{
      "source": "discussion", "document": "m2",
      "hash": "47e8c06e9042e1ccfd2fa3de5e934219929a4fe3ed058417a871442c73b9490d",
      "start": 0, "end": 7
    }],
    "changes": [{
      "kind": "event", "thread": "new:1", "title": "Storage",
      "text": "Selected SQLite.", "evidence": [0]
    }]
  }
}
```

- `changes[].evidence` 使用从 0 开始的证据序号。所有证据都必须有引用。证据与变更各限 1 到 128 条，整个请求最多 256 KiB。
- 用 `event` 和非空标题建立 `new:` 别名。响应中的 `threads` 将别名映射到实际脉络 ID。延续脉络时使用已分配的 ID 与现有标题。
- 另支持 `fact` 和 `directive`。`fact` 需要 `key`，可标记 `conflict` 或 `withdrawn`。服务端核验原文覆盖范围并分配持久标识。
- 受限令牌即使具有 `sources` 权限也无法执行维护。权限或自动整理模式不满足条件时会返回 HTTP 403 和 `maintenance_disabled`。

### 组合 View

`POST /v1/compose` 接受以 `question-` 开头的 `id`。创建时传入 `action: "compose"`、`task` 和 `evidence` 数组。每个引用指定已关联的 `thread`、`chunk`、该记录内容哈希的前 32 个十六进制字符 `hash`，还可提供位于分块内的原文字节区间 `start` 与 `end`。服务端校验关联和区间，拒绝重复引用。

`action: "read"` 返回当前组合及其 `revision`。更新时传入该版本与完整引用集合。删除时传入 `action: "delete"` 和当前版本。发生版本冲突后重新读取，再决定是否重试。

## 操作与恢复

为支持 `opId` 的操作分配稳定 ID。网络中断时先按 ID 查询结果。相同请求的重试沿用原 ID，修改请求内容时分配新 ID。HTTP 400 时检查字段和范围，401 或 403 时检查凭证和权限，409 时核对请求、版本、位置和原文状态。

CLI 数据命令包括 `write`、`consolidate`、`search`、`resolve`、`op last` 和 `op get`。维护和组合使用 HTTP 接口。`mnemon-horizon admin token` 可生成凭证，`admin token issue|list|revoke` 管理受限令牌。管理接口使用独立的 `--admin-token-env`，可通过 `--admin-listen` 配置单独监听地址。请勿在命令行参数、日志或仓库中保存令牌。

租户数据位于数据根目录的 `users` 子目录中。参见[存储升级与回滚](HORIZON_UPGRADING.md)了解离线校验与迁移。
