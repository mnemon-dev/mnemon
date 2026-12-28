# Mnemon Index (`mnemon-index`)

**English** · [中文](zh/index-README.md)

Index local agent sessions and Markdown directories in SQLite (`index.db`), search with FTS5 and trigrams, and resolve matches to their original text. These operations run locally without model calls. The standalone binary is distributed as `mnemon-index_<version>_<os>_<arch>` and via the `mnemon-dev/tap/mnemon-index` Homebrew cask.

Run `mnemon-index --version` to check the installed build. See [1.x compatibility](COMPATIBILITY.md) for the public CLI, SQL views and Go packages.

## Quickstart

Run this Bash example from the directory containing `mnemon-index`. It creates a sample session and an isolated index in a temporary directory. The explicit `--home` keeps the scan within the example.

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

Expect two messages in `codex:demo`. The last command uses the `message_uid` from the search result. It should return `status: verified`, `hashVerified: true` and the original question.

## Verify a saved reference

Save `messageUid` and `contentSha256` from a verified `resolve` result together. Pass the exact value back to `--sha256` (in Go, `ResolveRequest.ExpectedSHA256`). The session index can return a shortened digest. Computing a full SHA-256 of the quote can give a different value.

This optional example continues in the same shell and uses Python 3. Keep the resulting file for later checks.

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

Check both `status` and `hashVerified` before using the quote. A successful command can still report `modified` or `missing`.

For a full message in a local Codex JSONL rollout, `resolve` checks the message ID, role and text in order. Reordering lines or swapping text between messages returns `modified` even before the next `sync`. For messages without IDs, the index records their positions when they share a line. An older index can report `modified` if it cannot distinguish anonymous messages on the same line.

## Command guide

| Command | Input and behavior |
|---|---|
| `discover` | List detected agent session roots. Review these before scanning your own home directory. |
| `sync` | Update the index from the selected sessions and document roots. Use `--watch` for continuous updates. |
| `search` | Supply `--query` and a scope. Use `--limit` to bound the results. |
| `query` | Run a bounded, read-only SQL query against a scoped index. |
| `resolve` | Look up the source by UID and check the returned verification status. |
| `export` | Pass `--format` and a JSON array of file paths on stdin to produce a JSON array of sessions. `--changes` takes a separate input object with sources and optional checkpoints. |
| `ingest` | Read a JSON batch object from stdin. |
| `stores` | Manage additional local document roots. |
| `status` | Inspect index statistics and watermarks. |
| `archive` | Manage session visibility in normal search scopes. |

For `search` and `query`, choose `--cwd /path/to/project`, `--sessions codex:demo` or `--scope all`. Use the last option only when you intend to search across the index.

The Go packages `github.com/mnemon-dev/mnemon/pkg/sessioninput` and `github.com/mnemon-dev/mnemon/pkg/index` expose the parser and index separately. For a session-to-record conversion example, see the [Horizon import guide](horizon-session-import.md).

## License

Apache-2.0 (`LICENSE`). Bundled third-party notices are in `LICENSE.v8` and `LICENSE.memory-agent`.
