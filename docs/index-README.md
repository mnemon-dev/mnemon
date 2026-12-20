# Mnemon Index (`mnemon-index`)

`mnemon-index` is a standalone, pure-Go (`CGO_ENABLED=0`) local SQLite database engine (`index.db`) for indexing heterogeneous LLM agent sessions and Markdown/document directories with zero LLM calls.

- **88+ Agent Session Formats (`pkg/sessioninput`)**: Extracts user turns and assistant final replies across local coding agents and exported chat archives (Claude Code, Codex, Pi, OpenCode, Cursor, Goose, Antigravity, Gemini CLI, Kimi, ZCode, and more), preserving native message identities, rollout lineage, timestamps, and clean public text with host-injected context envelopes stripped.
- **Hybrid FTS5 + Trigram Full-Text Index (`pkg/index`)**: Indexes turns and local Markdown documents in a single WAL-mode SQLite database with mixed-script CJK/Latin search, SHA-based file move tracking, and workspace/session scoping.
- **Byte-Accurate Source Resolution & Read-Only SQL Guard**: Resolves indexed records back to exact byte/character spans (`resolve`) and executes bounded read-only SQL queries validated by `sqlguard` (blocking writes, `ATTACH`, `PRAGMA` mutations, filesystem functions, and connection-URI leakage).

> **Distribution channels**: `mnemon-index_<version>_<os>_<arch>` release archives and the `mnemon-dev/tap/mnemon-index` Homebrew cask distribute `mnemon-index` independently from classic `mnemon` (`@mnemon-dev/mnemon`) and `mnemon-horizon` (`mnemon-dev/tap/mnemon-horizon`).

---

## 1. Quickstart

```bash
# Discover local agent session roots and document stores
mnemon-index discover

# Sync local sessions and configured stores into index.db (default ~/.local/share/mnemon-index/index.db)
mnemon-index sync --db /tmp/demo-index.db

# Check index watermark and statistics
mnemon-index status --db /tmp/demo-index.db

# Lexical + trigram search (outputs structured JSON)
mnemon-index search --db /tmp/demo-index.db --q "SQLite WAL busy timeout" --limit 10

# Execute a guarded read-only SQL query against index.db
mnemon-index query --db /tmp/demo-index.db --sql "SELECT session_uid, agent, turn_count FROM sessions ORDER BY updated_at DESC LIMIT 5"

# Resolve a specific hit or locator to exact source text
mnemon-index resolve --db /tmp/demo-index.db --uid "<message-or-doc-uid>"
```

---

## 2. Subcommands

| Subcommand | Purpose |
|---|---|
| `sync` | Incrementally scan or watch (`--watch`) local agent sessions and document directories into `index.db` |
| `search` | Scoped FTS5 + trigram search (`--q`, `--cwd`, `--sessions`, `--scope all`, `--limit`) |
| `query` | Execute a `sqlguard`-verified read-only `SELECT` / `WITH` query returning JSON rows |
| `resolve` | Retrieve lossless source content or byte-range slices by record/message UID or locator |
| `discover` | Report detected local coding-agent session roots and session counts |
| `export` | Export parsed sessions or Markdown documents as canonical JSONL records |
| `ingest` | Ingest canonical JSONL record streams into `index.db` |
| `stores` | Manage additional local document directory roots tracked by `index.db` |
| `status` | Report schema version, sequence watermark, and indexed session/document counts |
| `archive` | Manage archived session visibility in ordinary search scopes |

All data commands emit structured JSON to `stdout` and JSON diagnostics (`{"error": "..."}`) to `stderr`.

---

## 3. Go Library Reuse

Both `github.com/mnemon-dev/mnemon/pkg/sessioninput` and `github.com/mnemon-dev/mnemon/pkg/index` are public Go packages with zero dependency on `internal/*` packages.

---

## 4. License

Apache-2.0 (`LICENSE`). Bundled third-party notices: `LICENSE.v8` and `LICENSE.memory-agent`.
