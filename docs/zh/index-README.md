# Mnemon Index（`mnemon-index`）

[English](../index-README.md) · **中文**

将本地 Agent 会话和 Markdown 目录编入 SQLite 索引（`index.db`）。可使用 FTS5 和三字符片段（trigram）检索查找内容，并按消息标识回读原文。整个过程在本地完成，无需调用模型。可从 `mnemon-index_<version>_<os>_<arch>` 发行包或 Homebrew 的 `mnemon-dev/tap/mnemon-index` 安装。

运行 `mnemon-index --version` 查看已安装的版本。命令行接口、SQL 视图和 Go 包的兼容范围见 [1.x 兼容性](COMPATIBILITY.md)。

## 快速上手

进入 `mnemon-index` 所在目录，在 Bash 中运行下列命令。示例在临时目录中创建一份测试会话和独立索引，通过 `--home` 将扫描限制在样本目录内。

<!-- test:quickstart -->
```bash
sample="$(mktemp -d)"
mkdir -p "$sample/.codex/sessions"
cat > "$sample/.codex/sessions/rollout-demo.jsonl" <<'JSONL'
{"type":"session_meta","timestamp":"2026-12-04T10:00:00Z","payload":{"id":"demo","cwd":"/sample/project"}}
{"type":"event_msg","timestamp":"2026-12-04T10:01:00Z","payload":{"type":"task_started"}}
{"type":"event_msg","timestamp":"2026-12-04T10:01:05Z","payload":{"type":"user_message","id":"m1","message":"SQLite WAL busy timeout"}}
{"type":"event_msg","timestamp":"2026-12-04T10:01:10Z","payload":{"type":"agent_message","id":"m2","message":"Use 5 seconds."}}
{"type":"event_msg","timestamp":"2026-12-04T10:01:15Z","payload":{"type":"task_complete"}}
JSONL

db="$sample/index.db"
./mnemon-index sync --agent codex --home "$sample" --db "$db"
./mnemon-index search --db "$db" --scope all --query "SQLite WAL busy timeout" --limit 10
./mnemon-index query --db "$db" --scope all \
  --sql "SELECT session_uid, agent, message_count FROM sessions ORDER BY updated_at DESC LIMIT 5"
./mnemon-index resolve --db "$db" --uid "session://codex/demo#user/m1"
```

正常情况下，`codex:demo` 包含两条消息。最后一条命令使用检索结果中的 `message_uid` 回读原文。预期返回 `status: verified`、`hashVerified: true` 和用户的原始问题。

## 校验已保存的引用

将通过校验的 `resolve` 结果中的 `messageUid` 和 `contentSha256` 一起保存。回读时将校验值原样传给 `--sha256`，在 Go 中使用 `ResolveRequest.ExpectedSHA256`。会话索引可能返回截短的摘要，对引文自行计算完整 SHA-256 可能得到不同的值。

以下可选示例需要 Python 3。在同一个终端中继续运行，保留生成的文件供后续校验。

<!-- test:quickstart -->
```bash
ref="$sample/reference.txt"
./mnemon-index resolve --db "$db" --uid "session://codex/demo#user/m1" | python3 -c '
import json, sys
hit = json.load(sys.stdin)
if hit["status"] != "verified" or not hit["hashVerified"]:
    sys.exit(1)
print(hit["messageUid"])
print(hit["contentSha256"])
' > "$ref"

{
  IFS= read -r uid
  IFS= read -r digest
} < "$ref"
./mnemon-index resolve --db "$db" --uid "${uid:?}" --sha256 "${digest:?}"
```

使用引文前请同时检查 `status` 和 `hashVerified`。即使命令执行成功，也可能返回 `modified` 或 `missing`。

回读本地 Codex JSONL 文件中的完整消息时，`resolve` 会核对消息 ID、角色和正文顺序。即使尚未再次运行 `sync`，调换行序或交换两条消息的正文也会返回 `modified`。同一行包含多条消息时，索引会记录无 ID 消息在行内的位置。旧索引如果无法区分同一行里的无 ID 消息，可能返回 `modified`。

## 命令速查

| 命令 | 输入和行为 |
|---|---|
| `discover` | 列出检测到的会话根目录。扫描个人目录前可先核对这些路径。 |
| `sync` | 从指定的会话和文档目录更新索引。`--watch` 可持续跟踪变化。 |
| `search` | 使用 `--query` 和检索范围查找内容，用 `--limit` 控制结果数量。 |
| `query` | 在指定范围内执行有结果上限的只读 SQL 查询。 |
| `resolve` | 按 UID 回读原文。使用结果前先检查校验状态。 |
| `export` | 指定 `--format`，从标准输入读取文件路径组成的 JSON 数组，输出会话对象数组。`--changes` 另用一个包含来源和可选检查点的输入对象。 |
| `ingest` | 从标准输入读取一个 JSON 批次对象。 |
| `stores` | 管理附加的本地文档根目录。 |
| `status` | 查看索引统计和更新进度。 |
| `archive` | 管理已归档会话在常规检索范围内的可见性。 |

使用 `search` 和 `query` 时，可指定工作目录 `--cwd /path/to/project` 或会话 `--sessions codex:demo`。需要跨整个索引检索时，再使用 `--scope all`。

Go 包 `github.com/mnemon-dev/mnemon/pkg/sessioninput` 与 `github.com/mnemon-dev/mnemon/pkg/index` 分别提供解析和索引能力。要将会话消息转换为 Horizon 记录，请参阅[会话导入指南](horizon-session-import.md)。

## 许可证

使用 Apache-2.0 许可证（`LICENSE`）。第三方声明见 `LICENSE.v8` 和 `LICENSE.memory-agent`。
