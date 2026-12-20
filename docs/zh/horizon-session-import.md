# 将本地 Agent 会话或文档导入 Horizon

[English](../horizon-session-import.md) · **中文**

`mnemon-index export` 从指定的原始文件读取会话。它从标准输入接收文件路径组成的 JSON 数组，输出会话对象数组。`mnemon-horizon write --jsonl` 要求每行一个记录对象。转换时保留原始消息的角色、正文、时间、定位符和会话顺序，方便后续回读与整理。

## 单个 Codex 会话示例

在 Bash 中准备好 `mnemon-index`、`mnemon-horizon` 和 Python 3，确保三个程序都在 `PATH` 内。可先运行 [Index 快速上手](index-README.md)，再设置 `export ROLLOUT="$sample/.codex/sessions/rollout-demo.jsonl"`。下面的检索词对应这个样本。使用自己的文件时，将 `ROLLOUT` 设为文件的绝对路径，并替换检索词。

<!-- test:quickstart -->
```bash
(
  set -eo pipefail
  root="$(mktemp -d)"
  python3 - "$ROLLOUT" <<'PY' > "$root/records.jsonl"
import hashlib
import json
import subprocess
import sys

def stable_id(uid):
    return hashlib.sha256(uid.encode("utf-8")).hexdigest()

export = subprocess.run(
    ["mnemon-index", "export", "--format", "codex"],
    input=json.dumps([sys.argv[1]]), stdout=subprocess.PIPE, text=True, check=True,
)
for session in json.loads(export.stdout):
    for message in session["Messages"] or []:
        if message["Role"] not in ("user", "assistant") or not message["DialogueText"].strip():
            continue
        uid = message["MessageUID"]
        record = {
            "id": stable_id(uid), "locator": uid,
            "role": message["Role"], "content": message["DialogueText"],
            "position": {"session": stable_id(session["SessionUID"]), "ordinal": message["Ordinal"]},
        }
        if message.get("CreatedAt"):
            record["eventAt"] = message["CreatedAt"]
        print(json.dumps(record, ensure_ascii=False))
PY
  demo_session() {
    env -i HOME="$root" PATH="$PATH" mnemon-horizon "$@" \
      --local --user-id demo --data-root "$root/data" --state-dir "$root/state"
  }
  demo_session write --source local-sessions --jsonl "$root/records.jsonl"
  demo_session search "SQLite WAL busy timeout" --source local-sessions
)
```

示例在临时目录中运行，样本会写入一条用户消息和一条助手最终回复。

- `id` 与 `position.session` 使用稳定标识的 SHA-256 十六进制值来满足标识符字符限制。`locator` 保存可用于 Index 回读的原始 `MessageUID`。要在 Index 中回读，需要先将同一文件同步到索引。
- `ordinal` 来自消息原始顺序。缺少明确轮次时省略 `turn`。只为角色明确的会话记录传入 `position`。
- 每批最多 500 条记录，还需满足请求大小限制。此示例面向小文件。大文件请按顺序拆批，持久化每批的回执，再继续写入。原始会话的分支、撤回和缺失文件需要调用方单独处理。
- 旧记录缺少位置时，向同一来源重送相同 ID、角色和正文，并补上 `position`。此操作只适用于尚未整理的记录。遇到冲突时先核对已有位置、版本及整理状态。详见 [升级指南](HORIZON_UPGRADING.md)。

## 单个 Markdown 文档

在 [Horizon 快速上手](horizon-README.md) 的 Bash 环境中，使用 `horizon_demo write --source arch-adr --id adr-001 --role document --file ./docs/adr/001.md` 导入选定文件。目录导入由调用方遍历文件，为每个文档提供稳定的 ID。

## 支持范围

`pkg/sessioninput` 的 Go 解析器支持 88 种以上的来源格式，包括本地编码会话、已同步到本机的 Codex Cloud 文件和已保存的网页对话。解析器直接读取本地文件，无需登录网站。

| 输入类型 | 常见来源 | 读取方式 |
| --- | --- | --- |
| 顺序事件、快照和补丁 | Claude Code、Codex、DSH、Pi、Copilot、Kimi、Cursor、Vibe | 按各自的消息类型、分支和已完成事件还原文本，支持 Zstandard 压缩的 JSONL |
| 本地数据库 | OpenCode、Goose、Cursor IDE、Antigravity、Hermes、Zed、Warp | 只读 SQLite，按对应表结构解码文本、压缩块或已知 Protobuf 字段 |
| 分散的工程或 IDE 文件 | OpenHands、CodeBuddy、Posit Assistant、VS Code Copilot | 通过会话索引、消息 ID 或事件路径找到组成同一会话的记录 |
| 网页会话的本地副本 | ChatGPT、Claude.ai、Grok Web、Gemini Apps | 读取导出 JSON、包含支持文件的 ZIP 或 Gemini Apps 的 Takeout 活动 HTML。输入来自用户已保存的文件 |

不同宿主对角色、分支和轮次结束状态的记录方式有差异。请先检查导出结果。[测试和样本来源](https://github.com/mnemon-dev/mnemon/blob/master/pkg/sessioninput/testdata/README.md)列出了各读取器的验证范围。
