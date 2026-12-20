# Mnemon Horizon v1 对外接口契约规范（ABI Specification）

> [!IMPORTANT]
> 本文档定义 `mnemon-horizon`（开源记忆引擎独立二进制与 `/v1/*` HTTP 服务）的完整对外边界契约（ABI），涵盖**执行模式、鉴权与权限域、全量 HTTP v1 接口、CLI 命令树、环境变量、单文件 SQLite 磁盘布局与确定性错误码**。引擎不包含任何桌面 UI、客户端目录静默扫描或主观卡片分桶逻辑。

---

## 1. 架构形态与运行模式矩阵

`mnemon-horizon` 基于同一套核心引擎与单文件 SQLite WAL 数据库（`horizon.db`），同时支持**免守护进程本地直连（Serverless Embedded）**与**常驻 HTTP 服务（Daemon Serve）**两种访问方式，以及**有模型语义模式（Grounded）**与**零模型词法模式（Lexical-Only）**两档能力水位。

```mermaid
flowchart LR
    subgraph L0["L0 宿主与产品壳"]
        CLI["Agent / 脚本"]
        Shell["桌面壳 / Web 应用"]
    end

    subgraph L1["L1 开源索引与会话连接器 (mnemon-index)"]
        Conn["session · document\n(pkg/sessioninput · pkg/index)"]
    end

    subgraph L2["L2 Horizon 统一契约边界 (mnemon-horizon)"]
        LocalExec["进程内直连引擎\n(--local / 默认无 --url)"]
        HTTPServe["常驻 HTTP 服务\n(mnemon-horizon serve /v1/*)"]
    end

    subgraph L3["L3 单租户持久化器官 (users/<sha256(userId)>/)"]
        DB[("horizon.db\n(原文 + 自动章节切片 + 关系索引 + 时间线 + Views)")]
    end

    CLI --> Conn
    Shell --> Conn
    CLI -->|"默认直连 / --url"| LocalExec
    Shell -->|"REST /v1/* + SSE"| HTTPServe
    Conn -->|"标准 Record JSONL / Sync"| LocalExec
    Conn -->|"POST /v1/sources/sync"| HTTPServe
    LocalExec -->|"WAL + busy_timeout"| DB
    HTTPServe -->|"持有 .horizon-serve.lock"| DB
```

### 1.1 有模型 vs 零模型能力矩阵

| 能力面 | 零模型模式（无 API Key / 本地模型） | 有模型模式（配置任意 LLM Key 或本地端点） |
|---|---|---|
| `add` · `sources/*`（除 `consolidate`） | 100% 可用（即时落库、版本化切块、FTS5 建索引） | 100% 可用（支持后台自动或手动检查点整理） |
| `POST /v1/search` | 100% 可用（返回 `mode: "lexical-only"`，SQLite FTS5 BM25 + 自然语言疑问词剥离 + `recent` 指代收敛） | 100% 可用（返回 `mode: "grounded"`，Planner 联合规划 + Judge 相关性裁决 + `recent` 指代消解） |
| `workspace/{discover,timeline}` · `citations/resolve` | 100% 可用（固定 `0` 模型调用，直接读取已落盘脉络与原文切片） | 100% 可用（固定 `0` 模型调用） |
| `views/{read,list,versions,subscribe,subscriptions,ack-delivery,delete}` | 100% 可用（固定 `0` 模型调用，直接读取已发布的快照与消费游标） | 100% 可用（固定 `0` 模型调用） |
| `sources/consolidate` · `views/{build,refresh}` | 明确拒绝并返回 `400 model_not_configured` | 100% 可用（生成结构化时间线 `E` 与代数化视角快照 `View`） |

---

## 2. 全局协议约定与安全鉴权

### 2.1 请求/响应通用约定
- **严格驼峰命名（Strict `camelCase`）**：所有公开请求与响应 JSON 键统一采用 `camelCase`。服务端解码器强制启用 `DisallowUnknownFields()`，传入未知字段或历史 `snake_case`（如 `user_id`、`source_id`）或已废弃字段（如 `/v1/search` 中的 `question`）均直接返回 `400 Bad Request`。
- **请求体大小与字符集**：单次 HTTP JSON 请求体上限为 `16 MiB`，文本字段必须为合法 UTF-8。
- **链路追踪头**：所有 HTTP 响应均返回 `X-Request-Id`（若请求头已携带合法 `X-Request-Id` 则原样透传，否则由服务端生成）。
- **标准作用域对象 `Scope`**：
  ```json
  {
    "sourceIds": ["trip-notes", "work-docs"],
    "workspaceId": "optional-ws",
    "sessionId": "optional-session"
  }
  ```
  省略 `scope`（或 `sourceIds` 为空）表示在当前租户（`userId`）全量授权数据范围内执行。

### 2.2 三级鉴权凭证与权限域（Scopes）

| 凭证类型 | 传递方式 | 适用路由 | 租户与权限约束 |
|---|---|---|---|
| **服务主密钥（API Key）** | `Authorization: Bearer <key>`<br>`Authorization: Token <key>`<br>`X-Api-Key: <key>` | 全部数据面 `/v1/*` | 调用方须在请求体或 Query 中显式提供 `userId`；校验失败返回 `401` 及 `WWW-Authenticate: Bearer realm="horizon"`。 |
| **受限用户令牌（User Scoped Token）** | `Authorization: Bearer hz_u1_<tokenId>_<secret>` | 被授予对应权限域的数据面 `/v1/*` | 令牌强绑定单一 `userId` 与权限域子集（`sources`、`views`、`operations`）：请求可省略 `userId`（自动注入）；若传入不同 `userId` 返回 `403 forbidden`；缺失路由所需权限域返回 `403 insufficient_scope`；禁止访问任何 `/v1/admin/*`。 |
| **管理端令牌（Admin Token）** | `Authorization: Bearer <admin-token>`（长度 ≥ 32 字节） | `/v1/admin/*`、`/metrics` | 仅在启动时配置 `--admin-token-env` 后启用；校验失败返回 `401` 及 `WWW-Authenticate: Bearer realm="mnemon-admin"`。 |

### 2.3 幂等单飞与操作账本协议（`opId`）
所有会产生写入或触发模型计费的接口（`/v1/add`、`/v1/search`、`/v1/sources/{put,sync,attach-records,consolidate}`、`/v1/views/{build,register,refresh}`）均支持可选字段：
- `opId`（`string`，≤ 256 字节）：客户端生成的幂等操作 ID。
- `requestDigest`（`string`，可选）：请求载荷摘要（`sha256:<hex>`）。
- **单事务原子、全租户唯一与快照不可变保证**：`/v1/add` 批量写入（含首次隐式建 `Source` 与 `writeMode="replace"` 同批更新；默认追加模式下同批重复 ID 冲突写入前即拒绝）及所有存储写接口（含 `views/register` 的 `build:false` 虚拟视图登记）均在同一个 SQLite 事务内完成数据变更、来源统计（`source`）计算与 `write_receipts` 不可变快照落盘，任一步失败整批完整回滚；同一租户内单个 `opId` 在 `write_receipts` 与 `operations` 全局仅能标识一次操作（单次 `add(prepare="inline")` 的写回执与内联整理作为同一外部请求的关联阶段自动绑定），服务端按业务动作的有效写入参数（如 `/v1/add` 的 `sourceId`、`writeMode`、`ifVersion`、`prepare` 与规范化 `records`；`sourceName` / `name` 仅在来源缺失首次隐式建源时提供初始显示名提示，修改已有来源属性须经 `/v1/sources/register` 携带当前 `ifVersion`，若客户端需将初始名称纳入同号冲突校验可显式传入覆盖该字段的 `requestDigest`）核对摘要，跨路由复用或有效参数不一致一律返回 `409 op_conflict`（若旧版历史库已跨表重号，查询返回 `409 op_ambiguous` 并保留双表事实）；并发同载荷请求仅首个提交者返回 `replayed: false`，其余并发与后续重放均读取首次提交冻结的原始快照（保留原 `unchanged`、`revision`、`writeReceiptId` 与 `source` 计数，View 重放严格按原发布 `generation` 核验）；所有已提交 `opId` 均可通过 `/v1/operations/{opId}` 查询。

### 2.4 四类公开核心标识字典与“写入 → 引文定位 → 跨源挂载”闭环

为避免将“完整逻辑记录”与“底层证据切片”混用，调用方须区分以下四类公开身份：

| 标识名称 | 产生位置 | 适用接口与语义 |
|---|---|---|
| **`record.id`**（逻辑记录 ID） | 调用方在 `/v1/add`、`/v1/sources/{put,sync}` 传入（如 `"plan-v1"` 或 `"adr/004.md"`） | 标识 `Source` 内的完整无损原文；用于 `/v1/sources/{get,put,sync,delete}`。在引文响应中回显为 `sourceRecordId`。 |
| **`chunks[].id` / `chunkId`**（证据切片 ID） | 写入响应 `chunks[].id`、搜索响应 `searchItems[].id` / `citationSummaries`、时间线 `records[]` | 标识切分后的 `600` 字 / ATX 章节证据块；专用于 **`/v1/citations/resolve`（`chunkIds`）** 与 **`/v1/sources/attach-records`（`chunkIds`）**（向后兼容旧字段名 `recordIds`）。 |
| **`generation`**（单调递增代次） | `/v1/views/{build,refresh,read}` 返回（如 `1, 2, 3...`） | 区分同一 View 的历次发布（即使 `A₁ → B → A₂` 两次内容哈希 `version` 相同，`generation` 仍严格不同）；用于 `views/{read,subscribe,ack-delivery}` 与重放核验。 |
| **`opId` / `receiptId`**（请求与消费回执 ID） | 客户端传入 `opId`；服务端返回 `writeReceiptId` 或 `ack-delivery` 的 `receiptId` | `opId` 保障断线后确认“刚才那次写/算是否已完成”；`receiptId` 保障宿主重复确认同一窗口投递时游标幂等不倒退。 |

**最小端到端串联示例（写入 → 取切片 ID 溯源 → 跨源挂载）**：
```json
// 1. 写入完整逻辑记录 (record.id = "budget-fix")，从响应取得切片 ID chunks[0].id
// POST /v1/sources/put  {"userId":"u1", "opId":"op_put_1", "record":{"sourceId":"session-d", "id":"budget-fix", "content":"更正：西湖民宿预算上限改为 800 元/晚"}}
// -> 200 OK: {"id":"budget-fix", "version":"...", "chunks":[{"id":"document-...-1-00000", "hash":"..."}], "chunkCount":1}

// 2. 用 chunks[0].id 解析精确字节区间引文（传顶层 "budget-fix" 不会命中切片表）
// POST /v1/citations/resolve  {"userId":"u1", "chunkIds":["document-...-1-00000"], "expandContext":true}
// -> 200 OK: {"citations":[{"chunkId":"document-...-1-00000", "sourceId":"session-d", "sourceRecordId":"budget-fix", "startByte":0, "endByte":53, "snippet":"更正：西湖民宿预算上限改为 800 元/晚"}]}

// 3. 用同一个 chunks[0].id 将该更正切片挂载到目标源 "trip-notes"
// POST /v1/sources/attach-records  {"userId":"u1", "opId":"op_att_1", "targetSourceId":"trip-notes", "originSourceId":"session-d", "chunkIds":["document-...-1-00000"], "mandatory":true}
// -> 200 OK: {"attachments":[{"attachmentId":"att_...", "targetSourceId":"trip-notes", "originSourceId":"session-d", "chunkId":"document-...-1-00000", "mandatory":true}]}
```

---

## 3. HTTP v1 全量接口规范

### 3.1 健康探活与极简直用入口

#### `GET /` · `GET /health`
- **鉴权**：无
- **响应（`200 OK`）**：`{"status": "ok"}`

#### `GET /ready`
- **鉴权**：无
- **响应**：`200 OK`（后台调度器锁响应正常且预算库可读）或 `503 Service Unavailable`。

#### `POST /v1/add`（权限域：`sources`）
面向快速接入的统一标准 `Record` 写入入口（未指定 `sourceId` 时自动写入 `lite-default` 源；不再区分会话消息与普通文档）。
- **统一极简标准 `Record` 结构（零嵌套结构体，同时无损承载对话消息、Markdown 笔记与 ADR）**：
  ```json
  {
    "id": "adr/004-sqlite.md",
    "content": "---\ntitle: ADR 004 单文件库\ndate: 2026-11-30\naliases: [单库合并方案]\ntags: [sqlite]\nsupersedes: adr/001-legacy.md\n---\n\n# ADR 004\n\n## 最终决议\n收敛为单文件 [[horizon.db]]。\n",
    "role": "user",
    "title": "ADR 004 单文件 Horizon DB",
    "eventAt": "2026-11-30T10:00:00Z",
    "locator": "file:///repo/docs/adr/004-sqlite.md",
    "supersedes": ["adr/001-legacy.md"],
    "ifVersion": ""
  }
  ```
  - **原文 100% 字节级无损保留**：`content`（必填）永远原样存储（包含 YAML Frontmatter 等全部原始字节），绝不改写或拼接前缀。
  - **引擎内部自动结构感知（零协议膨胀）**：当 `role` 为空且 `content` 含合法 YAML Frontmatter 或 Markdown 语法时，存储层在内部自动完成：① 按代码块围栏外的 ATX 标题切分精确 UTF-8 字节区间并生成 `heading` 面包屑与 `#anchor`；② 提取未显式传入的 `title`、`eventAt`、`supersedes`；③ 将少量 Frontmatter `aliases`/`tags` 仅注入 BM25 词法索引（绝不混入实体共现图谱，避免高频泛标签超级节点污染）；④ 在快照索引层延迟解析正文 `[[wikilink]]` 点对点引用。
  - `role`（可选，`string`，`1..64` 字节，如 `"user"`、`"assistant"`）：仅对话记录需要，供整理层 `E` 与检索层 `G` 区分发言人角色。
  - `supersedes`（可选，`string[]`）：声明本记录在同 `Source` 内权威替代的旧 `recordId` 列表（被替代旧记录保留历史审计但检索自动降权；跨 `Source` 更正使用 `/v1/sources/attach-records`）。
- **请求体**：
  ```json
  {
    "userId": "u1",
    "sourceId": "trip-notes",
    "sourceName": "出行记录",
    "id": "plan-2026",
    "role": "user",
    "title": "杭州周末计划",
    "locator": "notes/plan.md",
    "eventAt": "2026-11-28T10:00:00Z",
    "content": "杭州周末西湖民宿预算 900 元/晚",
    "writeMode": "append",
    "ifVersion": "",
    "prepare": "defer",
    "opId": "op_optional_123"
  }
  ```
  *(正文输入四选一：顶层单条内联 `content`（配合 `id?`、`role?`、`title?`、`locator?`、`eventAt?`、`supersedes?`）、`record: Record`、`records: Record[]`、或每行为一个标准 `Record` 对象的 `jsonl` 字符串；`writeMode` 支持 `"append"` 默认或 `"replace"`；`prepare` 支持 `"defer"` 默认或 `"inline"`。)*
- **响应（`200 OK`）**：
  ```json
  {
    "sourceId": "trip-notes",
    "recordId": "plan-2026",
    "version": "rec-v1-...",
    "revision": "rev-sha256...",
    "written": 1,
    "mode": "full",
    "opId": "op_optional_123",
    "operation": { "opId": "op_optional_123", "state": "succeeded" }
  }
  ```

#### `POST /v1/search`（权限域：`views`）
**唯一的即时按需检索入口**（同时覆盖全库检索与限定 `sourceIds` 检索）。
- **请求体**：
  ```json
  {
    "userId": "u1",
    "query": "那就按上次定的预算订吧",
    "recent": [
      { "role": "user", "text": "周末去杭州住西湖边怎么样？" },
      { "role": "assistant", "text": "西湖边有不少安静的民宿。" }
    ],
    "sourceIds": ["trip-notes"],
    "topK": 10,
    "maxCharacters": 2400,
    "opId": "op_optional_456"
  }
  ```
  - `query`（必填，`1..16000` UTF-8 字节）：可直接传入自然语言原句、带指代的追问或关键词，无需调用方预先做 Query Rewrite。
  - `recent`（可选，最多 `10` 条，每条 `role` 为 `"user"` 或 `"assistant"`，`text` `1..8000` 字节）：近期对话上下文，用于指代消解。
- **响应（`200 OK`）**：
  ```json
  {
    "mode": "grounded",
    "content": "最终锁死西湖民宿 900 元/晚。",
    "items": [
      { "id": "rec-1", "content": "最终锁死西湖民宿 900 元/晚。", "score": 1, "createdAt": "2026/11/28" }
    ],
    "searchItems": [
      { "id": "rec-1", "content": "最终锁死西湖民宿 900 元/晚。", "score": 1, "createdAt": "2026/11/28" }
    ],
    "citationSummaries": {
      "rec-1": [
        { "id": "rec-1", "hash": "...", "sourceId": "trip-notes", "recordId": "d2", "role": "user", "title": "预算修订", "start": 0, "end": 42 }
      ]
    },
    "sources": {
      "rec-1": [{ "id": "rec-1", "hash": "..." }]
    },
    "noEvidence": false,
    "truncated": false,
    "stats": {
      "searches": 1,
      "plannerCalls": 0,
      "decisionCalls": 1,
      "candidates": 2,
      "degraded": []
    }
  }
  ```

---

### 3.2 原料层 `Sources`（权限域：`sources`，统一标准 `Record` 模型）

`mnemon-horizon` 在内核与公开 ABI 层完全抹平“会话（session）”与“文档（documents）”的概念分野：所有 `Source` 均为承载版本化标准 `Record` 的通用容器，源间派生血缘（如子 Agent、分叉、续写）统一通过可选 `parents` 描述，外部连接器类型等扩展属性统一存入 `meta`。

| 路由 | 请求体 / 参数 | 响应结构与关键语义 |
|---|---|---|
| `GET /v1/sources`<br>`POST /v1/sources/list` | `{userId, after?, limit?}`（`GET` 通过同名 Query 传递） | `{sources: Source[], nextCursor?}` |
| `POST /v1/sources/register` | `{userId, source: {id, name?, writes?: "replace"\|"append", consolidation?: "background"\|"manual"\|"off", parents?: [{sourceId, relation?}], meta?: object}, ifVersion?}` | 返回 `Source`：`{id, name, writes, consolidation, parents?, meta?, version, records, chunks, pending, ready, readyThrough?, updatedAt}`（不再接受历史 `kind` / `format` / `sessionParents` 字段） |
| `POST /v1/sources/status` | `{userId, sourceId}` | 返回单个 `Source` 实时水位状态 |
| `POST /v1/sources/put` | `{userId, record: {sourceId, id, role?, title?, content, locator?, eventAt?, supersedes?, ifVersion?}, opId?, requestDigest?}` | 单事务原子写入或按 `ifVersion` 乐观锁更新单条标准记录并持久化 `opId` 回执；返回 `SourceRecord`：`{sourceId, id, role?, title, content, locator?, eventAt?, supersedes?, version, generation, updatedAt, chunks: [{id, hash}], chunkCount}` |
| `POST /v1/sources/sync` | `{userId, sourceId, upserts?: PutRecord[], deletes?: [{id, ifVersion?}], opId?, requestDigest?}` | 单事务批量更新与删除源内标准记录并持久化 `opId` 回执，返回 `{source, upserted, deleted}` |
| `POST /v1/sources/get` | `{userId, sourceId, recordId}` | 返回完整 `SourceRecord` |
| `POST /v1/sources/records` | `{userId, sourceId, after?, limit?}` | 分页返回源内标准记录摘要列表 `{revision, records, next?}` |
| `POST /v1/sources/manifest` | `{userId, sourceId}` | 返回 `{revision, source, records}` 供外部连接器做增量同步锚点对账 |
| `POST /v1/sources/attach-records` | `{userId, targetSourceId, originSourceId?, chunkIds?, recordIds?, attachmentId?, mandatory?, supersedesId?, revokeAttachmentId?, opId?, requestDigest?}` | 单事务将关键更正证据切片（`chunkIds`，取自 `chunks[].id` 或 `searchItems[].id`）挂载到目标 `Source`，自动透传至订阅该源的 View `mandatoryDeltas` |
| `POST /v1/sources/consolidate` | `{userId, sourceId, throughRevision?, opId?, requestDigest?}` | 显式推进整理层结构化沉淀（含实体消歧与回补）；未配置模型时返回 `400 model_not_configured` |
| `POST /v1/sources/delete` | `{userId, sourceId, recordId?, ifVersion?}` | 指定 `recordId` 删除单条记录；省略 `recordId` 删除整个 `Source` |

---

### 3.3 客观整理脉络与溯源层 `Workspace & Citations`（权限域：`views`，固定 `0` 模型调用）

#### `POST /v1/workspace/discover`
- **请求体**：`{userId, query?, scope?, limit?}`
- **响应**：`{sources: DiscoverSourceItem[], views: ViewSummary[], hits: DiscoverHitItem[], stats: {modelCalls: 0}}`

#### `POST /v1/workspace/timeline`
返回异步整理层 `E` 产出的客观结构化记忆（不含任何 UI 视觉分桶；`directives` 仅暴露客观跨源统计 `distinctSourceCount` 与 `sourceIds`）。
- **请求体**：
  ```json
  {
    "userId": "u1",
    "scope": { "sourceIds": ["trip-notes"] },
    "summaryOnly": true,
    "hydrateRecords": false,
    "sort": "recent",
    "limit": 50,
    "directivesLimit": 50,
    "threadIds": ["t1"]
  }
  ```
- **响应**：
  ```json
  {
    "threads": [{ "position": 0, "id": "t1", "title": "杭州周末预算", "events": 2, "first": "2026/11/28", "last": "2026/11/28" }],
    "events": [{ "position": 0, "id": "e1", "thread": "t1", "date": "2026/11/28", "text": "西湖酒店预算调整为 1000 元", "entities": ["杭州"], "records": ["rec-1"] }],
    "facts": [{ "key": "杭州酒店预算", "value": "1000 元/晚", "date": "2026/11/28", "records": ["rec-1"], "conflict": false }],
    "directives": [{ "text": "出行预算变更必须保留历史溯源记录", "date": "2026/11/28", "distinctSourceCount": 1, "sourceIds": ["trip-notes"], "records": ["rec-1"] }],
    "rawRevision": "rev-...",
    "timelineToken": "tl-...",
    "attachmentVersion": 1,
    "totalThreads": 1,
    "totalEvents": 2,
    "totalFacts": 1,
    "totalDirectives": 1,
    "stats": { "modelCalls": 0 }
  }
  ```

#### `POST /v1/citations/resolve`
按证据切片 ID（`chunkIds`，取自 `chunks[].id`、`searchItems[].id` 或时间线 `records[]`；兼容旧字段名 `recordIds`）与可选历史 `revision` 零模型还原精确字节偏移原文及上下文相邻切片。
- **请求体**：
  ```json
  {
    "userId": "u1",
    "chunkIds": ["document-9f1a...-1-00000"],
    "revision": "",
    "scope": { "sourceIds": ["trip-notes"] },
    "expandContext": true,
    "neighborChunks": 1,
    "maxExpandChars": 4000
  }
  ```
- **响应**：
  ```json
  {
    "citations": [
      {
        "chunkId": "document-9f1a...-1-00000",
        "recordId": "document-9f1a...-1-00000",
        "hash": "...",
        "sourceId": "trip-notes",
        "sourceRecordId": "d1",
        "role": "user",
        "title": "预算修订",
        "heading": "杭州周末计划 > 预算修订",
        "anchor": "#预算修订",
        "locator": "notes/plan.md",
        "startByte": 0,
        "endByte": 68,
        "snippet": "更正：杭州周末西湖酒店预算下调为 1000 元/晚",
        "live": true,
        "replaced": false,
        "expandedContent": "...",
        "expandedRecordIds": ["rec-1"],
        "expandedChunks": 1,
        "truncated": false
      }
    ],
    "stats": { "modelCalls": 0 }
  }
  ```

---

### 3.4 持久化视角与订阅水位层 `Views`（权限域：`views`）

`View` 是将某个长期关注主题（`id + task + scope`）固化下来的版本化快照窗口：**写时（`build / refresh`）调模型计算并分配单调递增的代数 `generation`；读时（`read`）零模型毫秒级直出，并由消费者通过 `ack-delivery` 独立推进已读代数水位。**

| 路由 | 模型调用 | 请求体 / 参数 | 响应与契约说明 |
|---|---|---|---|
| `POST /v1/views/build` | 需要模型 | `{userId, id, task?, source?: "search", scope?, topK?, maxCandidates?, maxItems?, maxCharacters?, preset?, expectedRevision?, opId?, requestDigest?}` | 构建并发布新快照，返回 `RegisteredView`（含 `version`、`generation`、`revision`、`noEvidence`）；若 `task` 为空且 View 已存在，则等价于保持原 `ViewSpec` 执行刷新 |
| `POST /v1/views/register` | 可选 | 同上，支持 `build?: false` | 当 `build: false` 时仅注册 `ViewSpec` 定义（`unbuilt: true`，`0` 模型调用）；否则同步构建首版 |
| `POST /v1/views/refresh` | 需要模型 | `{userId, id, scope?, expectedRevision?, opId?, requestDigest?}` | 基于最新原料与附件水位重新构建快照，递增 `generation` |
| `POST /v1/views/read` | **0 模型** | `{userId, id, scope?, consumerId?, version?, generation?, cursor?, limit?}` | 返回 `ViewPage`（含 `generation`、`text`、`items`、`searchItems`、`citationSummaries`、`mandatoryDeltas`、`undeliveredDeltaIds`）；**纯只读绝不隐式推进消费游标**；当底层源已被替换删除或安全脱敏签名升级时返回 `409 view_stale` |
| `GET /v1/views`<br>`POST /v1/views/list` | **0 模型** | `{userId, scope?, allScopes?, after?, limit?}` | 返回 `{views: ViewSummary[], nextCursor?}`（含 `needsRefresh`、`fenceBlocked` 等状态标记） |
| `POST /v1/views/versions` | **0 模型** | `{userId, id, scope?}` | 返回该 View 保留的历史代数快照元数据列表 |
| `POST /v1/views/subscribe` | **0 模型** | `{userId, id \| viewId, consumerId, scope?, mode: "follow"\|"pin"\|"unfollow", pinnedVersion?, pinnedGeneration?}` | 设置消费者（如某个 Agent 会话或桌面窗口）对该 View 的订阅跟踪模式，返回 `ViewSubscription` |
| `POST /v1/views/subscriptions` | **0 模型** | `{userId, id?, consumerId?, scope?}` | 查询订阅关系与 `lastGeneration` 水位 |
| `POST /v1/views/ack-delivery` | **0 模型** | `{userId, id \| viewId, scope?, consumerId, windowId, version, generation}` | **必填 `generation > 0`**（缺失或 `<= 0` 直接返回 `400 invalid_view`）；记录幂等投递回执，且在 `follow` 模式下严格按 `generation` 单调前进（旧窗口迟到回执只记账、绝不回退游标） |
| `POST /v1/views/delete`<br>`DELETE /v1/views/{id}` | **0 模型** | `{userId, id, scope?, expectedRevision?}` | 删除 View；后续即使同名重建，代数 `generation` 亦通过持久序列表继续严格递增，杜绝新旧快照混淆 |

---

### 3.5 只读变更信号流 `Events` 与操作查询 `Operations`

#### `GET /v1/events`（权限域：`sources` 或 `views`）
- **Query 参数**：`userId`（使用主密钥时必填）、可重复 `sourceId`、可重复 `viewId`。
- **响应格式**：`Content-Type: text/event-stream`（SSE），无服务端历史重放队列；消费端慢于缓冲区上限（32 条）时主动断开连接，客户端重连后通过常规读接口核对版本号追平。
- **事件载荷（`EngineEvent`，不含敏感正文）**：
  ```json
  {
    "kind": "view_published",
    "at": "2026-11-30T06:00:00Z",
    "viewId": "trip-budget",
    "rawRevision": "rev-...",
    "viewVersion": "ver-...",
    "generation": 3
  }
  ```
  `kind` 枚举固定为三类：`source_updated`、`consolidated`、`view_published`。

#### `POST /v1/maintain`（权限域：`sources`）
- **模型调用**：**0 模型**（声明式证据校验写事务）。
- **说明**：在单个 SQLite 事务内执行结构化图谱（`View / Thread / Event / Fact / Directive`）的创建、更新、重归属或撤回，引擎逐项核验引用的原始 `Source / Record / Chunk` 证据存在性并保持持久身份稳定。

#### `GET /v1/operations/{opId}` · `POST /v1/operations/get`（权限域：`operations`）
- **请求**：`GET /v1/operations/{opId}?userId=u1&includeResult=true` 或 `POST {"userId": "u1", "opId": "...", "includeResult": true}`。
- **响应**：`OperationStatus`（`state` 取值 `"running"` | `"succeeded"` | `"failed"` | `"unknown"`，含已结算步骤 `steps` 与水位 `settledWatermarks`）。

---

### 3.6 管理与多租户令牌面 `Admin`（需 Admin Token）

仅当 `mnemon-horizon serve` 配置了 `--admin-token-env` 时启用（支持挂载在主端口 `/v1/admin/*` 或独立 `--admin-listen` 端口）：

| 方法与路径 | 说明 |
|---|---|
| `GET /v1/admin/status` | 返回服务运行指标：`startedAt`、`adds`、`searches`、`degraded`、`queue`、`breakers`、`budgets`、`openStores`、`providerKeys`（仅 SHA-256 指纹前 12 位，永不回显密钥明文） |
| `GET /metrics` | Prometheus 指标暴露（仅独立管理监听口提供） |
| `POST /v1/admin/tokens` | 签发租户受限令牌：`{userId, scopes: ["sources", "views", "operations"], label?}` → 单次返回明文 `hz_u1_<tokenId>_<secret>` |
| `GET /v1/admin/tokens` | 列出已签发令牌元数据（不含 secret，可按 `?userId=` 过滤） |
| `DELETE /v1/admin/tokens` | 吊销指定 `?tokenId=`，立即生效并强制切断该令牌正在监听的所有 `/v1/events` SSE 连接 |
| `GET /v1/admin/stores` · `logs` · `logs/export` · `events` | 查看活跃租户库计数、结构化运行日志与运维事件流 |
| `/v1/admin/{sources,views,operations}/*` | 管理员跨租户运维镜像路由 |

---

## 4. CLI `mnemon-horizon` 完整命令契约

> [!TIP]
> 独立二进制 `mnemon-horizon` 与传统 `mnemon` CLI 及独立索引库 `mnemon-index`（基于零引擎内部依赖的公共包 `pkg/sessioninput` 与 `pkg/index`）物理隔离：`mnemon-horizon` 只处理统一的极简标准 `Record` 与结构化证据图谱契约，而 88+ 种第三方 Agent 本地会话与文档的全文索引、字节定位及无损导出由 `mnemon-index` 独立完成。所有数据面子命令均向 `stdout` 输出纯 JSON（便于管道与 Agent 工具直接解析），错误信息输出至 `stderr`。

### 4.1 目标路由自动判定优先级与数据目录恢复所有权
1. 显式传入 `--local`、`--data-root` 或 `--memory-config`：强制进程内直连本地 `<data-root>` 下的 SQLite `horizon.db`。
2. 显式传入 `--url <http-url>` 或存在非空环境变量 `MNEMON_HORIZON_URL`：作为 HTTP 客户端请求对应 `serve` 实例。
3. 未指定上述参数，但当前环境变量持有非空 `HORIZON_API_KEY`（或 `--auth-key-env` 指定的变量）且默认本地地址 `http://127.0.0.1:8090/health` 在 `80ms` 内探活成功：自动路由至本地运行中的 `serve` 守护进程（共享内存热缓存与 SSE 事件推送）。
4. 其余默认情况：**直接进程内直连本地 SQLite `horizon.db`**（无需启动 `serve`，无需配置 `HORIZON_API_KEY`，`--user-id` 默认值为 `"default"`）。
5. **排他恢复权约束（`.horizon-serve.lock`）**：仅实际持有 `<data-root>/.horizon-serve.lock` 的进程具备孤儿操作恢复与遗留预算清算权。当常驻 `serve` 正在运行时，本地 `--local` 只读查询自动以无恢复副作用的观察者模式读取 WAL 快照（绝不篡改运行中的在途操作状态），而本地写入命令会明确提示通过运行中的 `serve` 发起；一旦 `serve` 退出释放文件锁，后续本地进程会自动接管孤儿恢复。

### 4.2 全局客户端参数（所有数据面命令通用）
- `--local`：强制使用本地进程内 SQLite 执行
- `--data-root <dir>`：本地数据根目录（默认读取 `MNEMON_HORIZON_DATA_ROOT` 或 `~/.local/share/mnemon-horizon`）
- `--memory-config <file>`：模型与策略配置文件路径（可选）
- `--url <http-url>`：远端 Horizon HTTP 服务地址
- `--auth-key-env <ENV_NAME>`：存放 Bearer Key 的环境变量名（默认 `HORIZON_API_KEY`）
- `--user-id <id>`：租户用户标识（本地与未指定时默认 `"default"`）
- `--state-dir <dir>`：本地客户端幂等预写日志目录（默认 `~/.local/state/mnemon/horizon`）
- `--timeout <duration>`：单次执行超时时间（默认 `5m`）

### 4.3 子命令全集

```text
mnemon-horizon
├── add [content]                              # 写入标准记录/文件/JSONL 流 (--source, --id, --role, --supersedes, --content, --file, --jsonl <str|->, --write-mode, --prepare, --op-id)
├── search [query]                             # 即时搜索 (-q/--query, --recent "[user|assistant:]...", --source, --top-k, --max-characters, --op-id)
├── timeline                                   # 零模型读取结构化时间线 (--source, --summary-only, --hydrate-records, --limit, --thread-id)
├── cite <chunk-id>...                         # 零模型原文溯源 (--revision, --expand, --neighbors, --max-chars)
├── source
│   ├── list                                   # 列出全部 Source
│   ├── register <source-id>                   # 注册 Source (--name, --writes replace|append, --consolidation, --parent <src[:rel]>, --meta <k=v>)
│   ├── put <source-id> <record-id> [content]  # 写入或替换单条标准记录 (--content, --role, --file, --title, --locator, --event-at, --supersedes, --if-version)
│   ├── sync <source-id> [file-or-dir]         # 递归同步目录或标准记录批次 (--batch-json <file|->, --op-id)
│   ├── attach <target-source> <chunk-id>...   # 挂载或撤回强制更正证据切片 (--origin-source, --mandatory, --supersedes, --revoke)
│   ├── get <source-id> [record-id]            # 读取 Source 状态或单条标准记录完整内容
│   ├── records <source-id>                    # 分页列出源内标准记录 (--after, --limit)
│   ├── consolidate <source-id>                # 显式触发结构化整理 E (--through-revision, --op-id)
│   ├── manifest <source-id>                   # 获取同步清单并更新本地 sync-anchors.json
│   └── delete <source-id> [record-id]         # 删除单条记录或整个 Source (--if-version)
├── view
│   ├── list                                   # 列出已注册 View (--source-id, --all-scopes, --after, --limit)
│   ├── build <view-id> [task]                 # 构建或刷新持久化 View (--source-id, --top-k, --max-characters, --expected-revision, --op-id)
│   ├── read <view-id>                         # 零模型读取 View 快照 (--source-id, --consumer, --version, --cursor, --limit)
│   ├── subscribe <view-id> <consumer-id>      # 订阅 View (--mode follow|pin, --source-id, --pinned-version, --pinned-generation)
│   ├── ack <view-id> <consumer-id>            # 确认消费代数水位 (--version 必填, --generation 必填, --window-id, --source-id)
│   └── delete <view-id>                       # 删除 View (--source-id, --expected-revision)
├── op
│   ├── last                                   # 查询本地预写日志中最近一笔操作的服务端/本地状态
│   └── get <op-id>                            # 查询指定 opId 状态 (--include-result)
├── storage
│   ├── verify --data-dir <dir>                # 零模型离线校验所有租户库是否为合规单文件 horizon.db
│   └── migrate --data-dir <dir>               # 零模型离线将历史三分库安全合并迁移为单文件 horizon.db
├── admin
│   ├── status                                 # 查询常驻服务运行指标 (--admin-url, --admin-token-env)
│   └── token [issue|list|revoke]              # 生成高熵随机令牌，或签发/查询/吊销 hz_u1_ 受限用户令牌
└── serve                                      # 启动常驻 HTTP 服务 (--listen, --data-root, --memory-config, --consolidate off|on-add|background, --mode full|lite, --auth-key-env, --admin-listen, --admin-token-env)
```

---

## 5. 环境变量、模型自动装配与磁盘存储契约

### 5.1 环境变量与默认路径

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `MNEMON_HORIZON_DATA_ROOT` | `~/.local/share/mnemon-horizon` | 引擎数据根目录 |
| `MNEMON_HORIZON_CONFIG` | `~/.config/mnemon-horizon/memory-config.json` | 可选策略与模型配置文件（文件不存在时自动使用内置默认策略骨架） |
| `MNEMON_HORIZON_STATE_DIR` | `~/.local/state/mnemon/horizon` | 客户端预写操作日志 `ops-journal.jsonl` 与增量同步锚点目录 |
| `MNEMON_HORIZON_URL` | 空（默认走本地直连） | 指定后 CLI 默认走远程 HTTP 模式 |
| `HORIZON_API_KEY` | 空 | `serve` 默认读取的主密钥变量名，也是 CLI HTTP 模式默认读取的鉴权变量 |
| `MNEMON_HORIZON_LOCAL_BASE_URL` | 空 | OpenAI 兼容本地模型端点（如 Ollama / vLLM `http://127.0.0.1:11434/v1`），免计费预算文件 |
| `DEEPSEEK_API_KEY` | 空 | 自动装配 `deepseek-chat` 作为 Planner / Consolidator / Judge |
| `OPENAI_API_KEY` | 空 | 自动装配 `gpt-4o-mini` 作为 Planner / Consolidator / Judge |
| `JEV_API_KEY` | 空 | 可选专用 Judge / Embedding 密钥 |

**模型解析优先级（由高到低）**：
1. `--memory-config` 或 `~/.config/mnemon-horizon/memory-config.json` 中显式声明的模型字段；
2. `MNEMON_HORIZON_LOCAL_BASE_URL`（本地 OpenAI 兼容端点）；
3. `DEEPSEEK_API_KEY`；
4. `OPENAI_API_KEY`；
5. 均未设置时自动进入**零模型模式（Model-Free `lexical-only`）**。一旦启用任何付费云端模型且未手动指定 `budgetFile`，系统自动在 `<data-root>/model-budget.db` 创建本地预算账本。

### 5.2 磁盘目录拓扑契约

```text
<data-root>/                                    # 默认 ~/.local/share/mnemon-horizon
├── .horizon-serve.lock                         # 仅 mnemon-horizon serve 运行时持有的单守护进程排他文件锁
├── model-budget.db                             # 使用付费模型时自动维护的本地预算账本
└── users/
    └── <sha256(userId)>/                       # 按 userId SHA-256 隔离的租户目录
        └── horizon.db                          # 唯一合法的租户 SQLite WAL 单文件数据库（含原文、FTS5、时间线、View 快照与回执）
```

> [!WARNING]
> 运行时严格只认单文件 `horizon.db`。若检测到历史遗留的三分库文件（`records.db` / `memory.db` / `memory-views.db`）且尚未生成合并后的 `horizon.db`，引擎会拒绝打开该租户库并返回明确错误，直至管理员显式运行一次离线 `mnemon-horizon storage migrate --data-dir <data-root>`。

---

## 6. 标准 HTTP 状态码与确定性错误码字典

错误响应统一采用 JSON 结构：`{"code": "<code>", "error": "<human-readable message>"}`（部分冲突状态附带结构化原因字段 `reason` 或 `operation`）。

| HTTP 状态码 | `code` 枚举值 | 触发条件与客户端处理建议 |
|---|---|---|
| `400 Bad Request` | `invalid_add` · `invalid_search` · `invalid_source` · `invalid_view` · `invalid_cursor` | JSON 语法错误、包含未知字段/`snake_case`、缺少必填参数（如 `/v1/search` 缺 `query`、`ack-delivery` 缺 `generation`）或参数越界。修正请求参数，切勿原样重试。 |
| `400 Bad Request` | `model_not_configured` | 当前处于零模型模式，但调用了必须依赖 LLM 的 `sources/consolidate` 或 `views/{build,refresh}`。配置任意模型环境变量后即可使用，或改用 `/v1/search` 词法检索。 |
| `401 Unauthorized` | `unauthorized` | 缺失或错误的 API Key / Admin Token / 已吊销的 `hz_u1_` 令牌（响应头带对应 `WWW-Authenticate`）。 |
| `403 Forbidden` | `forbidden` · `insufficient_scope` | `hz_u1_` 受限令牌尝试访问其他 `userId`、访问管理端路由，或缺少目标接口所需的 `sources` / `views` / `operations` 权限域。 |
| `404 Not Found` | `source_not_found` · `document_not_found` · `view_not_found` · `op_not_found` | 指定的 `sourceId`、`recordId`、`viewId`、`opId` 不存在，或请求了已下线的历史路由（如 `/v1/sources/search`、`/v1/sources/documents`、`/v1/sources/append`、`/admin/v1/*`）。 |
| `409 Conflict` | `version_conflict` | 乐观并发控制参数（`ifVersion` 或 `expectedRevision`）与当前最新水位不一致。重新读取最新 `version`/`revision` 后合并重试。 |
| `409 Conflict` | `view_stale` | 调用 `/v1/views/read` 时触发安全投递围栏（附 `reason`：如订阅的 `Source` 文档已被替换/删除，或脱敏策略版本升级）。调用 `POST /v1/views/refresh` 重新生成新代快照即可恢复。 |
| `409 Conflict` | `op_conflict` · `op_aborted` · `op_unknown` | 复用已有 `opId` 但载荷摘要不同，或前序同 `opId` 操作处于未知计费中止态。读取 `settledWatermarks` 后换用新 `opId` 发起请求。 |
| `413 Payload Too Large` | `invalid_source` · `invalid_view` | 请求体超过 `16 MiB` 上限。切分文档或分批调用 `/v1/sources/sync`。 |
| `429 Too Many Requests` | `budget_exceeded` | 模型调用触达配置预算上限。调高预算或切换本地模型。 |
| `503 Service Unavailable` | `snapshot_busy` · `server_busy` | 并发队列满、优雅停机排空中或高频写入导致只读快照重试超限（附 `Retry-After` 响应头）。按退避间隔安全重试。 |
