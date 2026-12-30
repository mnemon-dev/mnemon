<p align="center">
  <img src="docs/logo/logo.svg" width="160" height="160" alt="Mnemon Logo" />
</p>

<h1 align="center">Mnemon</h1>

<p align="center"><strong>English</strong> · <a href="docs/zh/README.md">中文</a></p>

<p align="center">
  <a href="https://www.npmjs.com/package/@mnemon-dev/mnemon"><img alt="npm version" src="https://img.shields.io/npm/v/@mnemon-dev/mnemon?label=npm" /></a>
  <a href="https://www.npmjs.com/package/@mnemon-dev/mnemon"><img alt="npm downloads" src="https://img.shields.io/npm/dt/@mnemon-dev/mnemon?label=npm%20downloads" /></a>
  <a href="https://github.com/mnemon-dev/mnemon/releases/latest"><img alt="GitHub release" src="https://img.shields.io/github/v/release/mnemon-dev/mnemon" /></a>
  <a href="https://github.com/mnemon-dev/mnemon/releases"><img alt="GitHub release downloads" src="https://img.shields.io/github/downloads/mnemon-dev/mnemon/total?label=GitHub%20downloads" /></a>
  <a href="https://github.com/mnemon-dev/mnemon/stargazers"><img alt="GitHub stars" src="https://img.shields.io/github/stars/mnemon-dev/mnemon?label=stars" /></a>
  <a href="https://go.dev/"><img alt="Go 1.24+" src="https://img.shields.io/badge/Go-1.24%2B-00ADD8?logo=go&amp;logoColor=white" /></a>
  <a href="https://github.com/mnemon-dev/mnemon/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/mnemon-dev/mnemon/actions/workflows/ci.yml/badge.svg" /></a>
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/License-Apache--2.0-blue.svg" /></a>
</p>

<p align="center"><strong>Memory infrastructure for AI agents</strong></p>

<p align="center">
  <a href="https://agentmemoryleaderboard.ai/results/cycle-2/?lang=en#industry-textual">
    <img src="docs/assets/aml-textual-memory-cycle-2-2026.png" width="350" alt="Mnemon placed sixth with a score of 61.65 in the closed-source Textual Memory track of the 2026 Cycle 2 Agent Memory Leaderboard" />
  </a>
</p>

---

Mnemon helps agents remember decisions across sessions, find the conversation behind a decision and follow how it changed. Choose the tools you need. Each runs independently.

| Tool | Use it to |
|---|---|
| [Memory](docs/USAGE.md) · `mnemon` | Save, link and recall knowledge across sessions. Explore the memory graph in a local web browser. |
| [Index](docs/index-README.md) · `mnemon-index` | Search local sessions and documents with full-text search or read-only SQL. Verify a result against the original text. |
| [Horizon](docs/horizon-README.md) · `mnemon-horizon` | Organize versioned records into events, facts, threads and Views with citations. Use the local CLI or HTTP API. |

**Upgrading Memory from 0.2.17?** Keep your existing `mnemon.db`. No migration is required. See [1.x compatibility and removed preview commands](docs/COMPATIBILITY.md).

> **Claude Max / Pro subscriber?** Mnemon works entirely through your existing subscription — no separate API key required. Your LLM subscription *is* the intelligence layer. Two commands and you're done.

### Why Mnemon?

Most memory tools embed their own LLM inside the pipeline. Mnemon takes a different approach: **your host LLM is the supervisor.** The binary handles deterministic computation (storage, graph indexing, search, decay); the LLM makes judgment calls (what to remember, how to link, when to forget). No middleman, no extra inference cost.

| Pattern | LLM Role | Representative |
|---|---|---|
| **LLM-Embedded** | Executor inside the pipeline | Mem0, Letta |
| **File Injection** | None — reads file at session start | Claude Code Memory |
| **MCP Server** | Tool provider via MCP protocol | claude-mem |
| **LLM-Supervised** | External supervisor of a standalone binary | **Mnemon** |

Mnemon also addresses a gap in the protocol stack. MCP standardizes how LLMs discover and invoke tools. ODBC/JDBC standardizes how applications access databases. But how LLMs interact with databases using memory semantics — this layer has no protocol. Mnemon's three primitives — `remember`, `link`, `recall` — form an intent-native protocol: command names map to the LLM's cognitive vocabulary (`remember` not INSERT, `recall` not SELECT), and output is structured JSON with signal transparency rather than raw database rows.

<p align="center">
  <img src="docs/diagrams/llm-supervised-concept.jpg" width="720" alt="LLM-Supervised Architecture — three patterns compared, with Mnemon hooks, protocol boundary, and deterministic memory engine" />
  <br />
  <sub>The LLM-Supervised pattern: hooks drive the lifecycle, the host LLM makes judgment calls, the binary handles deterministic computation.</sub>
</p>

Memory has a **compound interest effect** — the longer it accumulates, the greater its value. LLM engines iterate constantly, skill files cost nearly nothing to write, but memory is a private asset that grows with the user. It is the only component in the agent ecosystem worth deep investment.

<p align="center">
  <img src="docs/diagrams/10-knowledge-graph.jpg" width="720" alt="Knowledge Graph — 87 insights connected by temporal, entity, semantic, and causal edges" />
  <br />
  <sub>A real knowledge graph built by Mnemon — 87 insights, 2150 edges across four graph types.</sub>
</p>

See [Design & Architecture](docs/DESIGN.md) for details.

## Web knowledge workspace

Browse the knowledge accumulated by your agents in a standalone local website:

```sh
mnemon web
# Open http://127.0.0.1:8484
```

Explore a searchable memory library, readable memory pages, a relationship graph,
entities, and recorded activity. Select a memory store in the sidebar while agents
continue writing through the existing CLI. Browsing preserves memory content,
access counts, retention weights, and the CLI's active-store selection.

Use `mnemon web --store <name> --port 8485` to choose the initial store and port.
The interface ships inside the Mnemon executable and uses bundled local assets.
See the [web workspace guide](docs/development/web-workspace.md) for usage,
live-read behavior, and frontend development.

## Quick Start

### Install

**Memory via npm** (recommended for macOS, Linux and Windows with Node.js 22+)

```bash
npm install --global @mnemon-dev/mnemon
```

Upgrade the npm-managed CLI at any time:

```bash
mnemon update
```

The npm package installs the native `mnemon` binary for your OS and CPU. Node.js runs the launcher and package manager. [Index and Horizon](#standalone-database-engines) are available separately.

**Alternative installers**:

```bash
brew install --cask mnemon-dev/tap/mnemon
go install github.com/mnemon-dev/mnemon@latest
```

Homebrew, `go install`, source builds, and other Node package managers must
continue to use their original installation method. To migrate one of these
installations, run the npm install command once and ensure the npm global bin
directory precedes the old executable on `PATH`; subsequent `mnemon update`
calls are npm-managed.

Windows, macOS, and Linux support the full Memory CLI.

**Build all three tools from source** (macOS / Linux / Windows)

```bash
git clone https://github.com/mnemon-dev/mnemon.git && cd mnemon
make install
```

**Verify installation**:

```bash
mnemon --version
```

### [Claude Code](https://github.com/anthropics/claude-code)

```bash
mnemon setup
```

`mnemon setup` auto-detects Claude Code, then interactively deploys skill, hooks, and behavioral guide. Start a new session — memory just works.

### [Codex](https://github.com/openai/codex)

```bash
mnemon setup --target codex --yes
```

One command deploys the mnemon skill, prompt files, and Codex lifecycle hooks
(`SessionStart`, `UserPromptSubmit`, `Stop`) in `.codex/hooks.json`.

### [Cursor](https://cursor.com/)

```bash
mnemon setup --target cursor --yes
```

One command deploys the mnemon skill, prompt files, and Cursor lifecycle hooks
to `.cursor/`. The integration primes new agent sessions with Mnemon guidance
and memory status, then nudges for durable-memory writeback after responses.

### [Antigravity](https://antigravity.google/)

```bash
mnemon setup --target antigravity --yes
mnemon setup --target antigravity --global --yes
```

Shared across Antigravity App, IDE, and CLI (`agy`). Setup installs the Mnemon
skill to `.agents/skills/mnemon/SKILL.md` (or
`~/.gemini/config/skills/mnemon/SKILL.md` with `--global`), an
Antigravity-specific behavioral guide to
`~/.mnemon/prompt/antigravity/guide.md`, and lifecycle hooks (`SessionStart`
prime, `PreInvocation` turn-start remind, and `Stop` writeback nudge) in
`.agents/hooks.json` (or `~/.gemini/config/hooks.json`), shipping native POSIX
`.sh` scripts and Windows PowerShell 5.1 `.ps1` scripts.

Workspace-local `.agents/hooks.json` requires trusting the workspace in
Antigravity App; use `--global` for user-wide hooks across projects. Run
`mnemon setup --eject --target antigravity` (with `--global` for a user-wide
installation) to remove only Mnemon-owned files and hook entries while
preserving unrelated configuration.

### [ZCode](https://zcode.z.ai/)

```bash
mnemon setup --target zcode --global --yes
```

ZCode installs the Mnemon skill under `~/.zcode/skills/` and registers
user-level lifecycle hooks in `~/.zcode/cli/config.json`. The hooks prime new
sessions, add recall guidance before model calls, and prompt for durable-memory
writeback at stop. Without `--global`, setup installs only the project skill;
ZCode currently ignores project-level hook configuration.

The Stop hook honors `stop_hook_active` to avoid repeated reminders. Its
completion fallback recognizes `mnemon`, `durable memory`, `持久记忆`, and
`写入记忆`; the reminder asks for a `[mnemon]` marker so evaluations in any
language can finish without another reminder. Windows hooks decode stdin as
UTF-8, and the PowerShell script containing Chinese tokens includes a UTF-8 BOM
for Windows PowerShell 5.1. Re-run setup and start a new ZCode session to update
previously installed hooks.

### [MiniMax Code](https://github.com/MiniMax-AI/minimax-code)

```bash
mnemon setup --target minimax-code --yes
```

One command deploys the Mnemon skill to
`.minimax/skills/mnemon/SKILL.md`. Add `--global` to use
`~/.minimax/skills/mnemon/SKILL.md` across projects. Current MiniMax Code
releases discover both roots natively. The integration is intentionally
skill-only: in MiniMax Code 3.0.65, the local Agent V2 path does not dispatch
the user-prompt lifecycle hook required for dependable automatic recall.

### [TRAE](https://www.trae.ai/) (TRAE Work)

```bash
mnemon setup --target trae --yes
```

One command deploys the mnemon skill, prompt files, and TRAE native hooks for
both TRAE IDE and TRAE Work to `.trae/`. The integration uses `SessionStart`,
`UserPromptSubmit`, and `Stop` hooks in `.trae/hooks.json`.

### [Qoder](https://qoder.com/) (QoderWork)

```bash
mnemon setup --target qoder --yes
mnemon setup --target qoderwork --yes
```

Qoder deploys the mnemon skill, prompt files, and native hooks to `.qoder/`
or `~/.qoder/`. QoderWork uses its native user config at `~/.qoderwork/`.
Both integrations register `SessionStart`, `UserPromptSubmit`, and `Stop`
hooks in `settings.json`.

### [CodeBuddy](https://www.codebuddy.cn/)

```bash
mnemon setup --target codebuddy --yes
```

CodeBuddy deploys the mnemon skill, prompt files, and native hooks to
`.codebuddy/` or `~/.codebuddy/`. The integration registers `SessionStart`,
`UserPromptSubmit`, and `Stop` hooks in `settings.json`.

### [WorkBuddy](https://www.codebuddy.cn/work/)

```bash
mnemon setup --target workbuddy --yes
```

WorkBuddy deploys the mnemon skill, prompt files, and native hooks to
`.workbuddy/` or `~/.workbuddy/`. The integration registers `SessionStart`,
`UserPromptSubmit`, and `Stop` hooks in `settings.json`.

### [Kimi Code](https://github.com/MoonshotAI/kimi-code)

```bash
mnemon setup --target kimi --yes
```

Kimi Code deploys the mnemon skill, prompt files, and native lifecycle hooks to
`~/.kimi-code/` or `$KIMI_CODE_HOME/`. The integration registers
`SessionStart`, `UserPromptSubmit`, and `Stop` hooks in `config.toml`.

### [OpenCode](https://opencode.ai/)

```bash
mnemon setup --target opencode --yes
```

OpenCode deploys the mnemon skill to `.opencode/skills/`, registers the
generated guide through `opencode.json` instructions, and installs a native
plugin in `.opencode/plugins/`. The plugin injects recall context before chat
requests and adds Mnemon guidance to session compaction.

The plugin supports OpenCode v2 and v1.18.29 or newer. After updating Mnemon,
rerun setup with the same scope (add `--global` for a user-wide installation),
then restart OpenCode to replace an older plugin. See the
[OpenCode setup notes](docs/USAGE.md#opencode) for runtime requirements.

### [OpenClaw](https://github.com/openclaw/openclaw)

```bash
mnemon setup --target openclaw --yes
```

One command deploys skill, hook, plugin, and behavioral guide to `~/.openclaw/`. Restart the OpenClaw gateway to activate.

### [Pi](https://pi.dev)

```bash
mnemon setup --target pi --yes
```

One command deploys the mnemon skill, prompt files, and a Pi TypeScript extension
to `.pi/`. The extension maps Mnemon's lifecycle reminders onto Pi events
(`resources_discover`, `before_agent_start`,
`session_before_compact`). Start a new Pi session or run `/reload` to activate.

### [Hermes Agent](https://github.com/NousResearch/hermes-agent)

```bash
mnemon setup --target hermes --yes
```

One command deploys the mnemon skill, prompt files, and Hermes shell hooks to
`~/.hermes/`. The integration uses Hermes' native lifecycle hooks:
`on_session_start`, `pre_llm_call`, `post_llm_call`, and optional
`on_session_finalize`. Hermes may prompt once to approve the installed shell
hooks.

### [Alma](https://alma.now)

```bash
mnemon setup --target alma --yes
```

One command deploys the mnemon skill, a `mem` shim, and a single `app.ready`
hook to `~/.config/alma/`. Alma's hook stdout is not injected into the model
context — only `decision`, `reason`, and `updatedInput` from the last JSON line
are consumed — so the integration is deliberately shaped differently from the
lifecycle-hook targets: the hook does one job (refresh a generated block inside
`MEMORY.md`, which Alma already injects into its system prompt every request),
and recall is left to the model through the skill. The block is delimited by
`<!-- mnemon:begin -->` / `<!-- mnemon:end -->` and everything outside those
markers is preserved byte for byte, because Alma's own prompt tells the model to
write to the same file.

Alma has no project-local hook configuration, so this target is user-global
only.

### [DeepSeek Harness](https://github.com/deepseek-ai/deepseek-harness)

DeepSeek Harness (DSH) integrates through the [dsh-mnemon](https://github.com/omdsh-dev/dsh-mnemon) plugin, which layers DSH's runtime memory, managed project documents, and Mnemon's long-term memory spaces into one supervised three-tier memory system.

With `mnemon` installed on the host (see [Install](#install)), add the plugin and restart your DSH Web profile:

```bash
dsh plugin --profile web add dsh-mnemon
dsh --profile web
```

The Mnemon repository is also a direct GitHub installation source. Unreleased
plugin builds can still be installed from the dedicated repository, and local
development checkouts use an absolute path:

```bash
dsh plugin --profile web add github:mnemon-dev/mnemon
dsh plugin --profile web add "github:omdsh-dev/dsh-mnemon"
dsh plugin --profile web add "link:/absolute/path/to/dsh-mnemon"
```

New installations from the Mnemon repository resolve the `latest` npm release
of `dsh-mnemon`, so publishing a new plugin release does not require a matching
change in this repository. Existing installations remain on their resolved
version until the plugin is reinstalled or updated.

Then open DSH's Settings → Plugin Config → Mnemon to pick a storage scope, and use the Memory System tab in a session to create or activate memory spaces. Recall reads only from active memory spaces; durable writes go through supervised sub-agents.

### [NanoClaw](https://github.com/qwibitai/nanoclaw)

NanoClaw runs agents inside Linux containers. Use the `/add-mnemon` skill to integrate:

1. Install mnemon on the host (see above)
2. In your NanoClaw project, run `/add-mnemon` — Claude Code will modify the Dockerfile, add a container skill, and set up volume mounts
3. Each WhatsApp group gets its own isolated memory store, with optional global shared memory (read-only)

The skill is available at `.claude/skills/add-mnemon/` in the NanoClaw repo.

### [Nanobot](https://github.com/HKUDS/nanobot)

```bash
mnemon setup --target nanobot --global --yes
```

One command writes a skill file to `~/.nanobot/workspace/skills/mnemon/SKILL.md`. Memory is shared across all Nanobot sessions and projects. Use `--global` (recommended) because Nanobot discovers skills from the global workspace directory.

### Uninstall

```bash
mnemon setup --eject
```

## How it works

Once set up, Memory operates through lightweight runtime projections: a
runtime-specific `SKILL.md` teaches commands, a shared `guide.md` (by default
`~/.mnemon/prompt/guide.md`) carries judgment guidance, and native hooks or
extensions surface reminders at supported lifecycle boundaries. The `mnemon`
binary executes deterministic memory operations, while `mnemon setup` installs
the closest native mapping for each supported runtime.

```text
Session starts
    |
    v
  Prime   -> make skill, guide, and active store visible
    |
    v
User prompt arrives
    |
    v
  Remind  -> decide whether recall could change this task
    |
    v
Agent works and calls Mnemon only when useful
    |
    v
  Nudge   -> decide whether durable writeback is justified
    |
    v
Before context compaction
    |
    v
  Compact -> preserve only critical continuity
```

The four hook phases are reminders, not a hard workflow. **Prime** makes the
skill, guide, and active store visible. **Remind** prompts a recall
decision. **Nudge** prompts a writeback decision. **Compact** preserves only
critical continuity before context compression.

You don't run mnemon commands yourself. The agent does when the guide says
memory is useful.

## Features

- **Zero user-side operation** — install once; supported runtimes can use hooks, minimal runtimes can use persistent rules
- **LLM-supervised** — the host LLM decides what to remember, update, and forget; no embedded LLM, no API keys
- **Multi-framework support** — Claude Code, Codex, Cursor, Antigravity, ZCode, TRAE/TRAE Work, Qoder/QoderWork, CodeBuddy, WorkBuddy, Kimi Code, OpenCode, and Hermes Agent (hooks/plugins), OpenClaw (plugins), Pi (extensions), Alma (skill + `app.ready` hook), MiniMax Code and Nanobot (skills), DeepSeek Harness (via the dsh-mnemon plugin), and more
- **Runtime-native integration** — runtime-specific `SKILL.md`, shared `guide.md`, and supported hooks or extensions
- **Four-graph architecture** — temporal, entity, causal, and semantic edges, not just vector similarity
- **Intent-native protocol** — three primitives (`remember`, `link`, `recall`) map to the LLM's cognitive vocabulary, not database syntax; structured JSON output with signal transparency
- **Intent-aware recall** — graph traversal + optional vector search (RRF fusion), enabled by default for all queries
- **Built-in deduplication** — `remember` and `import` skip exact content repeats and preserve distinct facts; similarity suggestions guide review
- **Retention lifecycle** — importance decay, access-count boosting, and garbage collection
- **Privacy-safe receipts** — export hashed operation receipts for memory-boundary audits without raw memory contents or queries
- **Optional embeddings** — works fully without an embedding provider; add local [Ollama](https://ollama.ai) or an OpenAI-compatible server for enhanced vector+keyword hybrid search

## Vision

All your local agentic AIs — across sessions and frameworks — sharing one pool of live memory.

```
  Claude Code ───────┐
                     │
  Codex ─────────────┤
                     │
  Cursor ────────────┤
                     │
  Antigravity ───────┤
                     │
  ZCode ─────────────┤
                     │
  MiniMax Code ──────┤
                     │
  TRAE ──────────────┤
                     │
  TRAE Work ─────────┤
                     │
  Qoder ─────────────┤
                     │
  QoderWork ─────────┤
                     │
  CodeBuddy ─────────┤
                     │
  WorkBuddy ─────────┤
                     │
  Kimi Code ─────────┤
                     │
  Hermes Agent ──────┤
                     │
  DeepSeek Harness ──┤
                     │
  OpenClaw ──────────┤
                     │
  Pi ────────────────┤
                     │
  Nanobot ───────────┤
                     │
  NanoClaw ──────────┤
                     ├──▶  ~/.mnemon  ◀── shared memory
  OpenCode ──────────┤
                     │
  Gemini CLI ────────┘
```

The foundation is in place: a single `~/.mnemon` database that any agent can
read and write. Claude Code, Codex, Cursor, Antigravity, ZCode, TRAE/TRAE Work, Qoder/QoderWork,
CodeBuddy, WorkBuddy, Kimi Code, OpenCode, and Hermes Agent setup automate hook/plugin installation;
OpenClaw can use plugin hooks; Pi integrates via native skills and TypeScript
lifecycle extensions; MiniMax Code and Nanobot integrate via skill files; NanoClaw integrates
via container skills and volume mounts. The same integration bundle can be installed in any
LLM CLI that supports skills, rules, system prompts, or event hooks.

The longer-term direction is a **memory gateway**: protocol decoupled from storage engine. The current SQLite backend is the first adapter; the protocol surface (`remember / link / recall`) can sit on top of PostgreSQL, Neo4j, or any graph database. Agent-side optimization (when to recall, what to remember) and storage-side optimization (indexing, graph algorithms) evolve independently. See [Future Direction](docs/design/08-decisions.md#82-future-direction) for details.

## FAQ

**Do different sessions share memory?**
Yes. By default, all sessions use the same `default` store — a decision remembered in one session is available in every future session.

**Can I isolate memory per project or agent?**
Yes. Use named stores to separate memory:

```bash
mnemon store create work        # create a new store
mnemon store set work           # set as default
MNEMON_STORE=work mnemon recall "query"  # or use env var per-process
```

Different agents/processes can use different stores via the `MNEMON_STORE` environment variable — no global state contention.

**Local or global mode?**
`mnemon setup` defaults to **local** (project-scoped `.claude/`), recommended for most users. **Global** (`mnemon setup --global`, installed to `~/.claude/`) activates mnemon across all projects — convenient if you want other frameworks (e.g., OpenClaw) to share memory by forwarding requests through Claude Code CLI, but may add maintenance overhead.

**How do I customize the behavior?**
Edit the generated guideline (`~/.mnemon/prompt/guide.md` in current setup
flows). Skill files should stay focused on command syntax.

**What is sub-agent delegation?**
Sub-agent delegation is optional. When a runtime supports it, the main agent can
decide *what* to remember and ask a cheaper or isolated worker to execute
`mnemon remember`. It is a useful execution strategy, not a required part of the
Mnemon architecture.

## Configuration

| Environment Variable | Default | Description |
|---|---|---|
| `MNEMON_DATA_DIR` | `~/.mnemon` | Base data directory |
| `MNEMON_STORE` | *(active file or `default`)* | Named memory store for data isolation |

**Retention**:

| Environment Variable | Default | Description |
|---|---|---|
| `MNEMON_MAX_INSIGHTS` | `1000` | Active-insight ceiling; `0` disables automatic pruning |
| `MNEMON_AUTO_PRUNE_MIN_AGE` | `24h` | Grace period before an insight can be auto-pruned; accepts `24h`, `7d`, or `0` |

Each automatic deletion is soft, appears in the oplog as a `prune` operation, and is
reported by ID in the triggering command's `auto_pruned_ids` field.

**Embedding** (only relevant if using embeddings):

| Environment Variable | Default | Description |
|---|---|---|
| `MNEMON_EMBED_ENDPOINT` | `http://localhost:11434` | Embedding API endpoint |
| `MNEMON_EMBED_MODEL` | `nomic-embed-text` | Embedding model name |
| `MNEMON_EMBED_PROTOCOL` | *(auto-detect)* | `ollama` or `openai`; auto-detected from an endpoint ending in `/v1` |
| `MNEMON_EMBED_API_KEY` | *(none)* | Bearer token for OpenAI-compatible servers (oMLX, vLLM, etc.) |
| `MNEMON_EMBED_KEEP_ALIVE` | `30m` | How long Ollama keeps the embedding model loaded after each request (ignored for OpenAI-compatible servers) |
| `MNEMON_EMBED_DIMENSIONS` | *(native)* | Optional Matryoshka dimension truncation |

The embedding client speaks the Ollama API by default and the
OpenAI-compatible embeddings API when the endpoint ends in `/v1` (or when
`MNEMON_EMBED_PROTOCOL=openai` is set). OpenAI-compatible servers are
normally probed via their `models` route; servers that do not serve that
route (e.g. [Voyage AI](https://docs.voyageai.com)) are detected via an
embeddings round-trip with a separate 10-second timeout. For example, a local
server such as [oMLX](https://omlx.dev) can be configured with:

```bash
export MNEMON_EMBED_ENDPOINT=http://127.0.0.1:18000/v1
export MNEMON_EMBED_MODEL=bge-m3-mlx-8bit
export MNEMON_EMBED_API_KEY=sk-... # omit for keyless local servers
mnemon embed --status
```

A hosted provider such as Voyage AI needs only the endpoint, model, and key:

```bash
export MNEMON_EMBED_ENDPOINT=https://api.voyageai.com/v1
export MNEMON_EMBED_MODEL=voyage-3.5
export MNEMON_EMBED_API_KEY=pa-...
mnemon embed --status
```

**Decision-model judge** (optional, opt-in per command):

| Environment Variable | Default | Description |
|---|---|---|
| `MNEMON_JUDGE_MODEL` | *(empty = disabled)* | System One model name, e.g. `clef` or `clef-flash` (local Ollama), `karpo-decision` (self-hosted Karpo Decision), `jev-latest` (TypeSafe) |
| `MNEMON_JUDGE_ENDPOINT` | `http://localhost:11434` | Base URL of a System One server (`POST {endpoint}/v1/systemone`) |
| `MNEMON_JUDGE_API_KEY` | *(none)* | Bearer token for cloud endpoints such as `https://api.typesafe.ai` or `https://api.subq.ai` |
| `MNEMON_JUDGE_TIMEOUT` | `15s` | Total time budget for one judgment, across all of its requests (Go duration) |

`mnemon recall --judge` asks the judge whether each ranked result is about the
same subject as the query, adds a `relevance` probability to every result, and
drops results below `--judge-min` (default `0.5`). `mnemon remember --judge`
classifies each semantic candidate as `duplicate`,
`supersedes`, `contradicts`, `related`, or `unrelated` and reports it as
`judgment` on that candidate; it never creates edges. Without `--judge`, output
is unchanged, and if the judge is missing or fails, mnemon prints a one-line
warning to stderr and returns normal output.

> **Privacy:** the judge sends the query and the text of the judged memories to
> `MNEMON_JUDGE_ENDPOINT`. A cloud endpoint therefore receives that text; keep
> the default local Ollama endpoint if memories must not leave the machine.

**Entity extraction model** (optional, opt-in by environment):

| Environment Variable | Default | Description |
|---|---|---|
| `MNEMON_EXTRACT_MODEL` | *(empty = disabled)* | System One extraction model name, e.g. `clairic` |
| `MNEMON_EXTRACT_ENDPOINT` | *(none, required)* | Full URL that requests are POSTed to, e.g. `https://api.cloudflare.com/client/v4/accounts/<account-id>/ai/run/@cf/cloudflare/clairic` |
| `MNEMON_EXTRACT_API_KEY` | *(none)* | Bearer token, e.g. a Cloudflare API token with Workers AI access |
| `MNEMON_EXTRACT_TIMEOUT` | `15s` | Time budget for one extraction (Go duration) |

When `MNEMON_EXTRACT_MODEL` is set, `mnemon remember` and `mnemon import` ask
the model for the entities of every memory that arrives without any (no
`--entities` in `merge` mode, or `--entity-mode auto`). Mnemon keeps only names
that appear in the memory verbatim as whole tokens. They replace the all-caps
acronym guess; CamelCase, file path, URL, @mention, title-mark, dictionary, and
known-entity matches still apply. Memories that arrive with entities, and
`recall` queries, are unchanged. If the model is missing or fails, mnemon
prints a one-line warning to stderr and falls back to heuristic extraction;
`import` stops asking after the first failure.

> **Privacy:** extraction sends the full text of each such memory to
> `MNEMON_EXTRACT_ENDPOINT`. Leave `MNEMON_EXTRACT_MODEL` unset if memories must
> not leave the machine.

## Development

```bash
make build          # build the classic mnemon executable
make build-index    # build the standalone mnemon-index database binary
make build-horizon  # build the standalone mnemon-horizon database binary
make build-all      # build all three standalone binaries
make install        # build + install all three binaries to $GOBIN
make test           # run deterministic CI tests across all engines
make test-integration  # opt-in CLI E2E and race verification suites
mnemon setup        # interactive setup
mnemon setup --eject  # remove all integrations
make help           # show all targets
```

**Dependencies**: Go 1.24+, `modernc.org/sqlite`, `spf13/cobra`, `google/uuid`

See [Development and Deployment](docs/DEPLOYMENT.md) for Docker, Compose, Ollama embedding, and release setup.

## Standalone database engines

Classic `mnemon` continues to use `mnemon.db` for `remember`, `recall`, `search`, `triage`, `setup`, hooks and the Web UI. Installing either standalone engine leaves existing data in place.

| Engine | Use | Homebrew installation |
|---|---|---|
| [Mnemon Index](docs/index-README.md) (`index.db`) | Index local sessions and Markdown documents, run full-text search and read-only SQL, and resolve results to their source text | `brew install --cask mnemon-dev/tap/mnemon-index` |
| [Mnemon Horizon](docs/horizon-README.md) (`horizon.db`) | Store versioned records with evidence, organize threads and compose Views. Run locally or as an HTTP service | `brew install --cask mnemon-dev/tap/mnemon-horizon` |

Each tool has its own [release archives](https://github.com/mnemon-dev/mnemon/releases/latest) for macOS, Linux and Windows on x86-64 and ARM64. Run `mnemon-index --version` or `mnemon-horizon --version` to check the corresponding installation.

## Documentation

- [1.x compatibility](docs/COMPATIBILITY.md) — supported interfaces and changes from 0.2.17
- [Design & Architecture](docs/DESIGN.md) — classic Memory engine architecture, MAGMA four-graph algorithms, and integration design
- [Memory Usage & Reference](docs/USAGE.md) — root Memory commands, triage, import, receipts, and embedding support
- [Memory Import Guide](docs/IMPORT.md) — schema and LLM prompt for importing historical chats
- [Architecture Diagrams](docs/diagrams/) — system architecture, pipelines, lifecycle management
- [Mnemon Index Quickstart](docs/index-README.md) — standalone `mnemon-index` (`index.db`) commands, session indexing, and read-only SQL guard
- [Mnemon Horizon Quickstart](docs/horizon-README.md) — standalone `mnemon-horizon` (`horizon.db`) serverless CLI and `/v1/*` HTTP service
- [Horizon v1 ABI Specification](docs/horizon-v1-abi.md) — HTTP routes, permissions, source verification and View composition
- [Session & Document Ingestion](docs/horizon-session-import.md) — 88+ agent session coverage, turn boundaries, and canonical record ingestion
- [Horizon Upgrading & Rollback](docs/HORIZON_UPGRADING.md) — unified `horizon.db` storage layout, offline verification, and mode switching
- [Go Engineering Standard](docs/development/go-engineering-standard.md) — maintainability, concurrency, persistence, testing, and review thresholds

## Star History

<a href="https://www.star-history.com/?repos=mnemon-dev%2Fmnemon&type=timeline&legend=bottom-right">
 <picture>
   <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/chart?repos=mnemon-dev/mnemon&type=timeline&theme=dark&legend=bottom-right" />
   <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/chart?repos=mnemon-dev/mnemon&type=timeline&legend=bottom-right" />
   <img alt="Star History Chart" src="https://api.star-history.com/chart?repos=mnemon-dev/mnemon&type=timeline&legend=bottom-right" />
 </picture>
</a>

## References

Mnemon combines the paradigm of one paper with the methodology of another, grounded in the structural insight that graph memory is isomorphic to LLM attention. See [Theoretical Foundations](docs/DESIGN.md#25-theoretical-foundations) for details.

- **RLM** — Zhang, Kraska & Khattab. [Recursive Language Models](https://arxiv.org/abs/2512.24601). 2025. Establishes the paradigm: LLMs are more effective as orchestrators of external environments than as direct data processors.
- **MAGMA** — Zou et al. [A Multi-Graph based Agentic Memory Architecture](https://arxiv.org/abs/2601.03236). 2025. Provides the methodology: four-graph model (temporal, entity, causal, semantic) with intent-adaptive retrieval.
- **Graph-LLM Structural Insight** — Joshi & Zhu. [Building Powerful GNNs from Transformers](https://arxiv.org/abs/2506.22084). 2025; and the Graph-based Agent Memory survey (Chang Yang et al., 2026). Confirms that LLM attention is computationally equivalent to GNN operations — graph memory is a structural match, not an engineering convenience.

## License

Copyright 2026 Grivn and Mnemon contributors.

[Apache-2.0](LICENSE)

The bracketed copyright example near the end of `LICENSE` is part of Apache
2.0's standard application appendix; this section carries the project's actual
copyright notice.
