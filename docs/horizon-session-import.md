# 将本地 Agent 会话与已整理文档导入 Horizon

在 Codex 里讨论过的发布日期、在 Claude Code 里更正过的客户要求，以及团队维护的 ADR / Obsidian Markdown 知识库，均通过同一套**零嵌套结构体的极简标准 `Record`**（`{id, content, role?, title?, eventAt?, locator?, supersedes?}`）无损映射为 Horizon `Source`：

- **Agent 会话（`mnemon-index` · `pkg/sessioninput`）**：提取 88+ 种宿主格式的已确认公开对话（用户提问与助手最终回复），保留结构化发言人 `role`（`"user"` / `"assistant"`）、剥离宿主注入信封后的纯净正文 `content`、精确消息定位符 `locator` 与会话派生血缘 `parents`。
- **已整理 Markdown / 知识库（`mnemon-horizon source sync` · `mnemon-index`）**：100% 字节级原样保留文件原文（含 YAML Frontmatter），解析同目录相对 `supersedes` 引用；引擎 `store` 在入库时自动识别代码块围栏外的 ATX 标题面包屑切块（输出精确字节区间与 `#anchor` 溯源）、将 Frontmatter `title`/`aliases`/`tags` 仅注入 BM25 词法索引（不污染实体图谱），并在快照索引层自动延迟解析 `[[wikilink]]` 点对点关联。

## 盘点、导出、索引与同步（`mnemon-index` 与 `mnemon-horizon`）

```sh
# 1. 本地 Agent 会话发现、同步索引与 JSONL 导出（88+ 种格式）
mnemon-index discover
mnemon-index sync --db ./index.db
mnemon-index export --db ./index.db | mnemon-horizon add --source local-sessions --jsonl -

# 2. 已整理 Markdown 笔记库 / ADR 目录同步到 Horizon
mnemon-horizon source sync arch-adr ./docs/adr --local
```

`mnemon-index` 基于零引擎内部依赖的公共开源包 `pkg/sessioninput` 与 `pkg/index` 构建，与 `mnemon-horizon` 核心引擎物理隔离。先用 `mnemon-index discover` 查看本机检测到的宿主目录与会话数量，再用 `mnemon-index sync` 建立本地只读全文索引或通过 `export` 输出标准记录流管道输入 `mnemon-horizon add --jsonl -`。

对于本地 Markdown / ADR 目录，也可直接使用 `mnemon-horizon source sync <source-id> <dir>` 通过 `/v1/sources/sync`（或默认免守护进程 `--local`）幂等写入标准 `Source`。

解析和写入均为零模型调用。Source 使用 `manual` 整理策略。需要 E 整理时，使用回执中的 `sourceId` 执行 `mnemon-horizon source consolidate <source-id>`。将两次导入回执中的 Source ID 分别填入下面的环境变量，即可构建同一个 View。

```sh
mnemon-horizon view build release-plan "用户最后确认的发布日期及理由是什么？" \
  --source-id "$CODEX_SOURCE_ID" --source-id "$CLAUDE_SOURCE_ID"
```

E 整理和 View 构建按服务的模型配置执行。每次读取已保存 View 可使用 `mnemon-horizon view read release-plan`。

## 支持范围

覆盖 AgentsView **v0.51.0+ 的 88+ 个来源格式**。其中包含本地编码会话、Codex Cloud 已落盘同步文件，以及 ChatGPT、Claude.ai、Gemini Apps 和 Grok Web 的本地导出或已保存会话。运行时使用 `pkg/sessioninput` 纯 Go 解析器，无需安装外部工具或登录网站。

| 输入类型 | 常见来源 | 读取方式 |
| --- | --- | --- |
| 顺序事件、快照和补丁 | Claude Code、Codex、DSH、Pi、Copilot、Kimi、Cursor、Vibe | 按各自的消息类型、分支和已完成事件还原文本，支持 Zstandard 压缩的 JSONL |
| 本地数据库 | OpenCode、Goose、Cursor IDE、Antigravity、Hermes、Zed、Warp | 只读 SQLite，按对应表结构解码文本、压缩块或已知 Protobuf 字段 |
| 分散的工程或 IDE 文件 | OpenHands、CodeBuddy、Posit Assistant、VS Code Copilot | 通过会话索引、消息 ID 或事件路径找到组成同一会话的记录 |
| 网页会话的本地副本 | ChatGPT、Claude.ai、Grok Web、Gemini Apps | 读取导出 JSON、包含支持文件的 ZIP 或 Gemini Apps 的 Takeout 活动 HTML。输入来自用户已保存的文件 |

### 会话边界

- Claude 的主会话、子 Agent 和可识别的分叉各自拥有 Source。Codex 同时查找活动和归档根目录，在确认父会话后剔除子记录中重放的父历史。选定范围缺少判定归属所需的父记录时，会显示诊断。
- OpenClaw 和 QClaw 使用 Agent 和会话的复合标识，能区分不同 Agent 恰好同名的会话。主 Agent 沿用既有 Source ID。DSH 同一目录有多个日志代际时，选择最新受支持的一代，并校验展开后的事件序号。
- Freebuff 由 Codebuff 读取器根据本地运行记录识别。内嵌的子 Agent、Cline 同名队友的多次独立运行、Grok 单独保存的派生关系，均可保留各自身份。`parents` 只描述来源血缘关系，View 实际使用的成员仍由用户选择。

| 盘点状态 | 用户可用的内容 |
| --- | --- |
| `ready` | 有已确认的公开对话，同一会话还可有待定消息 |
| `pending` | 当前只读到等待完成的消息 |
| `withdrawals_only` | 只读到明确撤回的消息，可同步已有记录的撤回 |
| `no_public_text` | 有会话身份，当前记录中没有符合导入规则的正文 |
| `encrypted_identity_only` | 有原生会话标识，当前仅有不可解码的加密文件 |
| `incomplete` | 当前记录存在读取错误。可在 `diagnostics` 中定位文件和原因 |

另外检查 `unidentified_artifacts` 与 `auxiliary_artifacts`。前者列出发现后尚无法归入会话的文件，后者列出已识别的元数据和旧代际文件。用户可以先处理有诊断的文件，或显式选择已核验的输入导入。

## 记录在什么时候生效

- 能识别原生会话 ID 时，同一格式下的同一会话使用稳定的 Source ID。消息按说话人和原生消息 ID 定位。无原生标识的格式使用文件位置或消息序号，因此移动文件或在无标识的历史中间插入记录可能改变对应关系。
- 有明确轮次的格式等到轮次结束。只有归档消息的格式依据该格式的可见正文与完成标志。等待中的消息只显示数量。工具结果、宿主注入字段及可识别的私有推理不进入标准记录。自由文本中由用户自行粘贴的代码保留，文本使用 Horizon 的现有脱敏规则。
- 同样的消息重复导入保留原记录版本。原生 ID 相同的内容更正使用带版本检查的替换。支持明确撤回或分支证据的格式可以移除旧消息。缺少一个文件、某个成员，或本次只选了一段历史，均不足以删除服务端其他记录。截断的 JSONL 可以预览已校验的前缀，存在解析诊断时拒绝提交。
- Warp 等来源有时只持久化用户请求和完成标记。Gemini Takeout 的部分活动也只提供可归属的用户提问。此时采纳能确定作者的文本。各宿主对角色、分支和结束状态的保真度不同。
- 会话同步按显式选择的本地输入执行，所有解析与索引写入均为零模型调用。

离线兼容测试按来源分别断言了预期文本和结构化说话人角色，服务测试验证了实际写入、重导、更正、撤回与 JSONL 管道。验证范围为这些原生样本和补充用例。新版本存储布局需要相应样本复验。[测试和样本来源](../pkg/sessioninput/testdata/README.md)
