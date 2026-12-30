# Mnemon Memory — Usage & Reference

**English** · [中文](zh/USAGE.md)

> You don't run Memory commands yourself — the agent does, driven by hooks and guided by the skill file. This document covers the root Memory CLI (`mnemon`) for understanding what the agent can do, debugging, and advanced manual operation. For the standalone session index and structured memory engines, see [`mnemon-index`](index-README.md) and [`mnemon-horizon`](horizon-README.md).

---

## Memory Root Flags

These root flags configure Memory commands:

| Flag | Default | Description |
|---|---|---|
| `--store <name>` | (auto) | Named memory store (overrides `MNEMON_STORE` and active file) |
| `--data-dir <path>` | `~/.mnemon` | Base data directory |
| `--embed-model <name>` | `nomic-embed-text` | Embedding model (overrides `MNEMON_EMBED_MODEL`) |
| `--readonly` | `false` | Open an immutable Memory database snapshot; reject write commands and create no WAL files |
| `--version` | | Print version and exit |

`--readonly` is intended for a static database snapshot on a read-only mount.
It rejects commands that mutate Memory data and suppresses incidental recall
counters/oplog writes. Do not use it to follow a database another process is
actively changing; immutable snapshots deliberately ignore concurrent WAL
updates. Pass a filesystem path to `--data-dir`, including Windows drive-letter
paths or paths relative to the current directory. Mnemon resolves and encodes
the read-only SQLite file URI internally; do not prepend `file:` yourself.

---

## CLI Updates

The canonical npm installation can update itself to the package tagged
`latest`:

```bash
mnemon update
```

The npm launcher proves that the active package belongs to the same global npm
prefix before invoking npm. It fails closed when `mnemon` came from Homebrew,
`go install`, a source build, another Node package manager, or a different npm
prefix, preventing a second installation from being created silently. Migrate
once with `npm install --global @mnemon-dev/mnemon@latest`, then make sure that
npm's global bin directory is the first `mnemon` on `PATH`.

Updating replaces only the CLI package. It does not modify Memory data or
silently rewrite installed host integrations. Review release notes and rerun
`mnemon setup` when an integration release explicitly requires a refresh.

---

## Memory Setup

Deploy mnemon into LLM CLI environments. This is the first command to run after installation.

```bash
# Interactive: detect environments and install (project-local)
mnemon setup

# User-wide install (all projects)
mnemon setup --global

# Non-interactive: specific target only
mnemon setup --target claude-code
mnemon setup --target codex
mnemon setup --target cursor
mnemon setup --target zcode --global
mnemon setup --target minimax-code
mnemon setup --target trae
mnemon setup --target qoder
mnemon setup --target qoderwork
mnemon setup --target codebuddy
mnemon setup --target workbuddy
mnemon setup --target kimi
mnemon setup --target opencode
mnemon setup --target openclaw
mnemon setup --target pi
mnemon setup --target nanobot --global
mnemon setup --target hermes
mnemon setup --target alma

# Auto-confirm all prompts (CI-friendly)
mnemon setup --yes

# Remove mnemon integrations
mnemon setup --eject
mnemon setup --eject --target claude-code
```

| Flag | Default | Description |
|---|---|---|
| `--global` | `false` | Install to user-wide config instead of project-local (required for ZCode lifecycle hooks; MiniMax Code installs to `~/.minimax/`; recommended for Nanobot: installs to `~/.nanobot/workspace/`; Pi installs to `~/.pi/agent/`; Hermes installs to `~/.hermes/`; QoderWork installs to `~/.qoderwork/`; Kimi Code installs to `~/.kimi-code/` or `$KIMI_CODE_HOME/`; OpenCode installs to `~/.config/opencode/`; Alma always uses `~/.config/alma/`) |
| `--target <name>` | (auto-detect) | Target environment: `claude-code`, `codex`, `cursor`, `zcode`, `minimax-code`, `trae`, `qoder`, `qoderwork`, `codebuddy`, `workbuddy`, `kimi`, `opencode`, `openclaw`, `nanobot`, `pi`, `hermes`, or `alma` |
| `--eject` | `false` | Remove mnemon integrations |
| `--yes` | `false` | Auto-confirm all prompts |

### OpenCode

The installed plugin supports OpenCode v2 (verified with 2.0.18) and v1.18.29
or newer. Earlier v1 releases may require function exports instead of its shared
`server`/`setup` entrypoint; upgrade OpenCode before refreshing the integration.

After updating Mnemon, run `mnemon setup --target opencode --yes` again in the
project, or add `--global` if the original installation was user-wide. Restart
OpenCode afterward. Updating the Mnemon binary alone does not replace an
already installed `.opencode/plugins/mnemon.js` (or
`~/.config/opencode/plugins/mnemon.js`).

Keep `mnemon` on OpenCode's `PATH`. The plugin runs the CLI through Node's
child-process API, which both OpenCode runtimes provide; a separate Bun
installation is unnecessary. Native executables and standard npm installations
are supported on Unix and Windows. npm installations resolve directly to their
platform binary so a timeout also stops the memory command.

Recall is added to the latest user message before each model request. Tool
continuations reuse that turn's recall without duplicating it; a new user turn
refreshes it. The cache is isolated by session, retains at most 128 sessions,
and is cleared on plugin unload. Compaction receives the durable-memory
guidance, and shell commands receive `MNEMON_OPENCODE=1`. Missing or failed CLI
calls leave the conversation usable; each call has a five-second timeout.

### Pi

After updating Mnemon, rerun `mnemon setup --target pi --yes` in the project,
or add `--global` for a user-wide installation, then start a new Pi session or
run `/reload`. Local files live in `.pi/`; global files use
`PI_CODING_AGENT_DIR` when nonempty, otherwise the user's `.pi/agent/` directory.
The override accepts native paths and `~/` paths; setup and eject use the same
directory. Windows resolves the user profile even when `HOME` is unset.

Pi reads its own `~/.mnemon/prompt/pi/guide.md` (or
`$MNEMON_DATA_DIR/prompt/pi/guide.md`) and runs memory commands directly through
its bash tool. Other integrations retain their shared `prompt/guide.md`;
running setup for either host preserves the other guide. Older shared guides
are never used as a Pi fallback, so refresh setup to install the new guide.

Keep `mnemon` on Pi's `PATH`. The extension supports native executables and
standard global or local npm installs on Unix and Windows, resolving npm's
platform binary without invoking a shell or `.cmd` shim. Status requests have a
five-second timeout and a 256 KiB output limit. Missing or failed status calls
leave the conversation usable and show the generic memory-active message.

---

## Memory CLI Commands

### Core

```bash
# Remember — store a new insight (exact repeats skipped; distinct content preserved)
mnemon remember "Chose Qdrant over Milvus for vector search" \
  --cat decision --imp 5 --entities "Qdrant,Milvus" --tags "architecture,search" --source agent

# Skip duplicate/conflict detection
mnemon remember "Raw note" --no-diff

# Recall — intent-aware graph-enhanced retrieval (default: compact output)
mnemon recall "vector database" --limit 10

# Discovery-only recall — short excerpts, then fetch one full result by ID
mnemon recall "vector database" --brief --excerpt-chars 160
mnemon show <id>

# Recall with full verbose output (signals, meta, timestamps)
mnemon recall "vector database" --verbose

# Recall with explicit intent override
mnemon recall "why did we choose Qdrant" --intent WHY

# Recall with category/source filter
mnemon recall "auth" --cat decision --source agent

# Recall inside one scope (see "Scoping memories with tags" below)
mnemon recall "error responses" --tag scope:project-a

# Score results with the decision-model judge and drop irrelevant ones
MNEMON_JUDGE_MODEL=clef mnemon recall "vector database" --judge --judge-min 0.5

# Simple SQL LIKE matching (faster, no graph traversal)
mnemon recall "auth" --basic

# Search — token-scored keyword search
mnemon search "authentication" --limit 10
mnemon search "authentication" --brief --excerpt-chars 160

# Import — bulk-import a memory draft file (see docs/IMPORT.md for schema and LLM prompt)
mnemon import memory_draft.json
mnemon import --dry-run memory_draft.json   # validate without writing
mnemon import --no-diff memory_draft.json   # skip deduplication

# Forget — soft-delete an insight
mnemon forget <id>
```

`remember` and `import` skip only byte-identical content already present in an
active memory. Different subjects, changed values, reordered statements, and
near-duplicates are stored as new memories. `remember` still reports advisory
`diff_suggestion` values (`UPDATE`, `CONFLICT`, or `DUPLICATE`); read `action` to
see whether the write was `added` or `skipped`. On an exact repeat, the legacy
`replaced_id` field identifies the existing memory, which remains unchanged.
`--no-diff` also inserts exact repeats.

To retire a superseded memory, store the new fact, verify it with `mnemon show
<new-id>`, then explicitly run `mnemon forget <old-id>`. Similarity alone never
authorizes replacement. Capacity-based auto-pruning still applies separately.
When either one removes the middle of a `supersedes` chain, the newer memory is
linked directly to the older one, which stays superseded.

**Remember flags:**

| Flag | Default | Description |
|---|---|---|
| `--cat` | `general` | Category: `preference`, `decision`, `fact`, `insight`, `context`, `general` |
| `--imp` | `3` | Importance: 1–5 |
| `--tags` | | Comma-separated tags |
| `--entities` | | Comma-separated entities (merged with auto-extraction) |
| `--entity-mode` | `merge` | Entity handling: `merge` (provided + auto), `provided` (only `--entities`), `auto` (only auto-extraction) |
| `--source` | `user` | Source: `user`, `agent`, `external` |
| `--no-diff` | `false` | Skip duplicate/conflict detection |
| `--judge` | `false` | Classify each semantic candidate with the decision-model judge (`judgment.relation`: `duplicate`, `supersedes`, `contradicts`, `related`, `unrelated`); creates no edges. Needs `MNEMON_JUDGE_MODEL` |

**Recall flags:**

| Flag | Default | Description |
|---|---|---|
| `--limit` | `10` | Max results |
| `--intent` | (auto-detect) | Override intent: `WHY`, `WHEN`, `ENTITY`, `GENERAL` |
| `--cat` | | Filter by category |
| `--source` | | Filter by source |
| `--tag` | | Filter by exact tag (also on `search`) |
| `--basic` | `false` | Use simple SQL LIKE matching instead of smart recall |
| `--brief` | `false` | Emit compact JSON with short excerpts for discovery; fetch selected full content with `mnemon show <id>` |
| `--excerpt-chars` | `240` | Maximum Unicode characters per `--brief` excerpt |
| `--judge` | `false` | Score results with the decision-model judge, add a `relevance` field, and drop results below `--judge-min`. Needs `MNEMON_JUDGE_MODEL`; on a missing or failing judge it warns on stderr and returns normal output |
| `--judge-min` | `0.5` | Minimum judge relevance (0-1) a result needs to be kept with `--judge` |
| `--verbose` | `false` | Output full recall response (signals, meta, timestamps) |

`--cat`, `--source`, and `--tag` match the stored value exactly, case
included; `--tag` must equal one whole stored tag, not a prefix of it. With
several filters, a memory must match all of them. This holds for smart and
`--basic` recall, and `--tag` works the same way on `search`.

#### Scoping memories with tags

A memory that only applies inside one context — a project, repository, or
client — can carry that scope as a tag instead of relying on the content
alone:

```bash
mnemon remember "API error responses use RFC 7807 problem details" \
  --cat decision --imp 5 --tags "scope:project-a" --source agent
mnemon recall "error responses" --tag scope:project-a
mnemon search "error responses" --tag scope:project-a
```

Keep the scope in the content too, so an unfiltered recall still shows where
the fact applies. Memories without the tag are excluded by `--tag`, so leave
genuinely global facts untagged and recall them without the filter. This is a
convention on top of existing tags, not a separate scope field; see #131 for
the discussion of first-class applicability metadata.

The default compact output is optimized for LLM/agent consumption. It includes
`id`, `content`, `category`, `importance`, `intent`, `matched_via`, `confidence`,
and `score`. Use `--verbose` to restore the full payload with signals, traversal
metadata, and timestamps. The confidence label is only emitted in compact mode;
verbose payloads return the raw score for callers that prefer their own thresholds.
For large memories, `--brief` is a smaller discovery projection: it flattens
whitespace, caps each excerpt, emits unindented JSON, and includes one
`detail_command` hint. `search` supports the same two flags. JSON remains the
machine-readable interchange format; the opt-in projection avoids changing
existing parsers or adopting a draft serialization format.

#### Recall intent detection

Automatic intent selection uses a fixed set of lexical cues. It runs locally,
without an LLM or provider. Intent changes graph traversal and ranking; it does
not translate the query or the stored memories. The recognized question forms
include the following (examples use `PostgreSQL` as the subject):

| Language / script | WHY | WHEN | ENTITY |
|---|---|---|---|
| English | Why PostgreSQL? | When did we choose PostgreSQL? | What is PostgreSQL? |
| Mandarin Chinese, simplified | 为什么选择 PostgreSQL？ | 什么时候选择 PostgreSQL？ | PostgreSQL 是什么？ |
| Mandarin Chinese, traditional | 為什麼選擇 PostgreSQL？ | 什麼時候選擇 PostgreSQL？ | PostgreSQL 是什麼？ |
| Hindi, Devanagari | PostgreSQL क्यों? | PostgreSQL कब? | PostgreSQL क्या है? |
| Spanish | ¿Por qué PostgreSQL? | ¿Cuándo elegimos PostgreSQL? | ¿Qué es PostgreSQL? |
| Modern Standard Arabic | لماذا PostgreSQL؟ | متى اخترنا PostgreSQL؟ | ما هو PostgreSQL؟ |
| French | Pourquoi PostgreSQL ? | Quand avons-nous choisi PostgreSQL ? | Qu'est-ce que PostgreSQL ? |
| Bengali, Bengali script | PostgreSQL কেন? | PostgreSQL কখন? | PostgreSQL কী? |
| Portuguese | Por que PostgreSQL? | Quando escolhemos PostgreSQL? | O que é PostgreSQL? |
| Indonesian, Latin script | Mengapa PostgreSQL? | Kapan memilih PostgreSQL? | Apa itu PostgreSQL? |
| Russian, Cyrillic | Почему PostgreSQL? | Когда выбрали PostgreSQL? | Что такое PostgreSQL? |
| German | Warum PostgreSQL? | Wann wurde PostgreSQL gewählt? | Was ist PostgreSQL? |

Matching is case-insensitive and uses Unicode word boundaries for spaced scripts;
Chinese cues also match without spaces. The additional-language forms accept
Unicode whitespace, straight/curly French apostrophes, and composed/decomposed
accents in the listed Spanish/Portuguese cues. Accents are not generally removed.
Arabic accepts ordinary Arabic letters with or without common vowel marks
(harakat and superscript alif) and tatweel. A few explicit variants are included,
such as `為甚麼`, `क्यूँ`, `por quê`, `kenapa`, `зачем`, and `wieso`. Bengali
`কী`/`কি`/`কে` must end the question for ENTITY; bare Hindi `क्या` does not imply
ENTITY. Other dialects, spellings, Arabic presentation forms, and Latin
transliterations of non-Latin scripts are not covered systematically.

Unrecognized queries use `GENERAL`. Additional-language cues that disagree with
one another or with an English/Chinese cue also use `GENERAL`, regardless of
keyword counts. Same-intent mixed-language cues can agree. For compatibility,
English/Chinese-only queries retain their keyword scoring and ENTITY tie-break;
for example, `what is the reason` selects ENTITY. Paired quoted/code spans are
ignored for additional-language cues, while legacy quoted keywords retain their
old behavior. This is a lexical heuristic: it does not resolve negation,
incidental word mentions, nested quotations, or the meaning of mixed questions.
These examples test intent selection, not retrieval accuracy across languages.

The supervising agent can choose an intent from the user's meaning and retain
the original-language query and memories:

```bash
mnemon recall '¿Por qué elegimos PostgreSQL?' --intent WHY --verbose
mnemon recall 'हमने PostgreSQL कब चुना?' --intent WHEN --verbose
mnemon recall 'Was ist PostgreSQL?' --intent ENTITY --verbose
mnemon recall 'PostgreSQL index tuning' --intent GENERAL --verbose
```

The override is language-independent: WHY selects reasons, WHEN timing, ENTITY
what/who, and GENERAL neutral traversal. It takes precedence over detection.
Verbose output reports `meta.intent` and `meta.intent_source` (`auto` or
`override`), including when there are no results. `--basic` bypasses intent
selection entirely.

**Import flags:**

| Flag | Default | Description |
|---|---|---|
| `--dry-run` | `false` | Validate the draft file without writing to the database |
| `--no-diff` | `false` | Skip deduplication; insert all insights as new |

### Graph Operations

```bash
# Link — create a typed edge
mnemon link <source_id> <target_id> --type semantic --weight 0.85
mnemon link <source_id> <target_id> --type causal --weight 0.8 \
  --meta '{"sub_type":"causes","reason":"..."}'
mnemon link <new_id> <old_id> --type supersedes --weight 1.0

# Related — BFS traversal from an insight
mnemon related <id> --edge causal --depth 2
```

### Lifecycle Management

```bash
# GC — view low-retention candidates
mnemon gc --threshold 0.5 --limit 20

# GC keep — boost an insight's retention
mnemon gc --keep <id>

# GC compact — rewrite the store with VACUUM to keep cold recalls fast
mnemon gc --compact
```

### Store Management

Mnemon supports named stores for data isolation. Each store has its own independent database.

```bash
# List all stores (* marks the active one)
mnemon store list

# Create a new store
mnemon store create work

# Switch the default active store
mnemon store set work

# Remove a store (cannot remove the active store)
mnemon store remove old-project
```

**Store resolution priority** (highest to lowest):

1. `--store <name>` CLI flag
2. `MNEMON_STORE` environment variable
3. `~/.mnemon/active` file
4. Falls back to `"default"`

Different agents or processes can use different stores via the `MNEMON_STORE` environment variable — no global state contention. Legacy databases (`~/.mnemon/mnemon.db`) are automatically migrated to `~/.mnemon/data/default/` on first run.

### Observability

```bash
mnemon status              # memory statistics
mnemon log                 # operation log (default: last 20)
mnemon log --limit 50      # show more entries
mnemon receipt             # JSON receipt with hashed recent operations
mnemon receipt --limit 50  # include more operations in the receipt
```

`mnemon receipt` is a privacy-reduced audit export for sharing or archiving
Memory-boundary observations without publishing raw memories, recall queries,
paths, or operation details. It emits operation names, timestamps, and SHA-256
hashes for identifiers/details so a team can correlate observed `remember`,
`recall`, `forget`, or GC activity without exposing the underlying content. It
is not signed third-party-verifiable proof.

Example shape:

```json
{
  "schema": "mnemon.memory.receipt.v1",
  "privacy": {
    "raw_detail_included": false,
    "hash_algorithm": "sha256"
  },
  "events": [
    {
      "event_name": "mnemon.memory.operation.observed",
      "operation": "remember",
      "detail_present": true,
      "detail_hash": "..."
    }
  ]
}
```

### Visualization

Export the knowledge graph for visual exploration:

```bash
# DOT format — render with Graphviz (brew install graphviz)
mnemon viz --format dot -o graph.dot
dot -Tpng graph.dot -o graph.png

# Interactive HTML — open directly in the browser (vis.js, no install needed)
mnemon viz --format html -o graph.html
open graph.html
```

Nodes are colored by category (decision, fact, insight, preference, context); edges are colored by type (temporal, semantic, causal, entity, supersedes).

---

## Configuration

| Variable | Default | Description |
|---|---|---|
| `MNEMON_DATA_DIR` | `~/.mnemon` | Base data directory |
| `MNEMON_STORE` | `default` | Active named store |
| `MNEMON_EMBED_ENDPOINT` | `http://localhost:11434` | Embedding API endpoint |
| `MNEMON_EMBED_MODEL` | `nomic-embed-text` | Embedding model |
| `MNEMON_EMBED_PROTOCOL` | (auto-detect) | `ollama` or `openai`; endpoints ending in `/v1` select `openai` |
| `MNEMON_EMBED_API_KEY` | (none) | Bearer token for OpenAI-compatible servers |
| `MNEMON_EMBED_KEEP_ALIVE` | 30m | How long Ollama keeps the embedding model loaded after each request |
| `MNEMON_EMBED_DIMENSIONS` | (native) | Embedding dimensions; set to truncate (e.g., `256` for Matryoshka models) |
| `MNEMON_JUDGE_MODEL` | (empty = disabled) | System One model for `--judge` (`clef`, `clef-flash`, `karpo-decision`, `jev-latest`, ...) |
| `MNEMON_JUDGE_ENDPOINT` | `http://localhost:11434` | System One base URL; requests go to `{endpoint}/v1/systemone` |
| `MNEMON_JUDGE_API_KEY` | (none) | Bearer token for cloud System One endpoints |
| `MNEMON_JUDGE_TIMEOUT` | `15s` | Total time budget for one judgment (Go duration) |
| `MNEMON_EXTRACT_MODEL` | (empty = disabled) | System One extraction model (`clairic`) that `remember` and `import` ask for the entities of memories stored without any |
| `MNEMON_EXTRACT_ENDPOINT` | (none, required) | Full URL that extraction requests are POSTed to |
| `MNEMON_EXTRACT_API_KEY` | (none) | Bearer token for the extraction endpoint |
| `MNEMON_EXTRACT_TIMEOUT` | `15s` | Time budget for one extraction (Go duration) |
| `MNEMON_MAX_INSIGHTS` | `1000` | Active-insight ceiling before auto-pruning starts; `0` disables auto-pruning |
| `MNEMON_AUTO_PRUNE_MIN_AGE` | `24h` | Minimum age before automatic pruning; accepts durations such as `24h`, integer days such as `7d`, or `0` to disable the grace period |

`--judge` talks to a [System One](https://docs.ollama.com/api/systemone) decision-model API. A
local Ollama (>= 0.35) serving `clef` or `clef-flash` keeps all text on the
machine. Pointing `MNEMON_JUDGE_ENDPOINT` at a cloud provider sends the recall
query and the text of the judged memories (each clipped to about 1200
characters) to that provider. Questions are sent in requests of at most 16, each
repeating the same state.

`MNEMON_EXTRACT_MODEL` sends one request per memory stored without entities,
with the full memory text as `state` and one `list` field named `entities`. For
Clairic on Cloudflare Workers AI the endpoint is
`https://api.cloudflare.com/client/v4/accounts/<account-id>/ai/run/@cf/cloudflare/clairic`.
Only names found in the memory as whole tokens are kept, and they replace the
all-caps acronym guess. On failure mnemon warns once on stderr and falls back to
heuristic extraction.

Auto-prune may temporarily leave the active count above the ceiling when every
eligible insight is still inside the grace period. Age is measured from local
store insertion, so newly imported historical memories are protected too. Each deletion is soft,
commits atomically with a `prune` oplog entry, and is returned by ID in
`auto_pruned_ids` alongside the existing `auto_pruned` count.

---

## Embedding Support (Optional)

Mnemon works fully without an embedding provider — all core features (remember, recall, link, graph traversal) function out of the box. Configuring Ollama or an OpenAI-compatible server enhances recall precision through vector similarity, but is never required.

### What changes with and without embeddings

| Capability | Without embeddings | With embeddings |
|---|---|---|
| **Recall anchors** | Keyword + recency | Keyword + vector + recency (RRF hybrid) |
| **Semantic edges** | Token overlap (coarser) | Cosine similarity ≥ 0.50 (precise) |
| **Traversal scoring** | Pure structural | Structural + semantic |
| **Rerank weights** | Keyword 45%, Entity 25%, Graph 30% | Keyword 30%, Entity 15%, Similarity 35%, Graph 20% |

When the configured provider is unavailable, the reranking system automatically redistributes similarity weight to keyword and graph signals — no configuration or degraded-mode flag is needed. Mnemon checks provider availability at runtime with a 2-second timeout.

If the provider responds but the query embedding fails (for example, because
the selected model is missing), `recall` prints one warning to stderr and
continues without vector similarity. JSON results remain on stdout.

### Setup

Ollama remains the default provider:

```bash
brew install ollama              # or see https://ollama.ai
ollama pull nomic-embed-text     # download the embedding model
```

For an OpenAI-compatible server, point the endpoint at its `/v1` base URL and
select the server's embedding model. The API key is optional for keyless local
servers:

```bash
export MNEMON_EMBED_ENDPOINT=http://127.0.0.1:18000/v1
export MNEMON_EMBED_MODEL=bge-m3-mlx-8bit
export MNEMON_EMBED_API_KEY=sk-... # omit for keyless local servers
```

Set `MNEMON_EMBED_PROTOCOL=openai` explicitly only when the compatible endpoint
does not end in `/v1`.

Verify with:

```bash
mnemon embed --status
```

`embedding_available` verifies that the configured model returns a nonempty
vector, using a small synthetic input and the normal 30-second embedding
timeout. This explicit diagnostic can load the model and may incur a provider
request charge; it sends no stored memories. The legacy `ollama_available`
field keeps its provider-availability meaning for both protocols, so it can be
`true` while `embedding_available` is `false`. Coverage counts stored vectors
and does not establish that the current model can produce new ones.

```json
{
  "total_insights": 87,
  "embedded": 87,
  "coverage": "100%",
  "embedding_available": true,
  "ollama_available": true,
  "protocol": "ollama",
  "model": "nomic-embed-text"
}
```

`ollama_available` is retained for compatibility with existing scripts;
new integrations should use `embedding_available` and `protocol`.

### Triage recalled IDs with examples (experimental)

Suppose a release checklist was useful for this task, but a similar checklist
for a different product was not. Give `triage` those two full IDs and the IDs
of new candidates from `recall --brief`:

```bash
mnemon triage --used "$useful" --skipped "$irrelevant" "$first" "$second"
```

Repeat either flag for more examples. Use distinct IDs, up to 128 examples
in total and 128 candidates. All must come from one store embedded with the
same model and settings. The store can detect dimension mismatches but does
not record model identity. No embedding server is needed for this step.

`results` follows candidate order. Each `id` gets a `decision`: `include` if
the nearest used example wins, `skip` if the nearest skipped example wins,
or `abstain` with a `reason`. For comparable vectors, `used` and `skipped`
each give the nearest example's `id` and cosine `similarity` (not a probability).
The winner must reach `--min-similarity` (default 0.85) and lead by at least
`--min-margin` (default 0.05). Ties always abstain. Tune these heuristics on
your own examples.

Missing, deleted, superseded or unusable candidates get `abstain`. An unusable
example fails the whole request rather than dropping evidence from one side.
Review abstentions yourself. Labels apply only to this invocation; triage
does not increment access counts, change rankings or learn from recall hits.

### Backfilling existing insights

If you configure an embedding provider after already using mnemon, existing insights won't have embeddings. Backfill them in one command:

```bash
mnemon embed --all
```

This generates embeddings for all un-embedded insights and automatically creates semantic edges. You can check coverage before and after with `mnemon embed --status`.

---

## Architecture

```
┌──────────────────┐     CLI commands      ┌──────────────────┐
│   LLM Agent      │ ───────────────────── │     Mnemon       │
│ (Claude Code,    │  remember, recall,    │                  │
│  Cursor, etc.)   │  link, forget, gc     │  SQLite (WAL)    │
└──────────────────┘                       │  ┌────────────┐  │
                                           │  │ Insights   │  │
        The LLM decides WHAT               │  ├────────────┤  │
        to remember and link.              │  │ 4 Edge     │  │
                                           │  │ Types:     │  │
        Mnemon handles HOW                 │  │ temporal   │  │
        to store, index, and               │  │ entity     │  │
        retrieve.                          │  │ causal     │  │
                                           │  │ semantic   │  │
      ┌──────────────────┐                 │  ├────────────┤  │
      │ Embedding server │  (optional)     │  │ Embeddings │  │
      │ configured model │ ◄───────────── │  └────────────┘  │
      └──────────────────┘                 └──────────────────┘
```

Inspired by [MAGMA](https://arxiv.org/abs/2601.03236) four-graph model. See [Design & Architecture](DESIGN.md) for the full deep dive.
