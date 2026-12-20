# Mnemon Horizon (`mnemon-horizon`)

`mnemon-horizon` is a standalone, pure-Go (`CGO_ENABLED=0`) evidence-witnessed structured memory database engine (`horizon.db`). It stores versioned `Source` records and chunks, organizes durable `Event`, `Fact`, `Directive`, `Thread`, and `View` graphs with deterministic timeline identities, and supports both serverless local execution and multi-tenant `/v1/*` HTTP service mode.

> **Distribution channels**: `mnemon-horizon_<version>_<os>_<arch>` release archives and the `mnemon-dev/tap/mnemon-horizon` Homebrew cask distribute `mnemon-horizon` as an independent engine alongside `mnemon-index` (`mnemon-dev/tap/mnemon-index`) and the classic `mnemon` CLI (`@mnemon-dev/mnemon`).

---

## 1. Zero-Model Local Quickstart (Serverless `horizon.db`)

Verify the binary:

```bash
./mnemon-horizon --version
```

Write a record and search it directly against a local data directory (0 model calls, no background daemon required):

```bash
export DATA_ROOT="$(mktemp -d)"
export STATE_DIR="$(mktemp -d)"

# 1. Add a record (automatically journals opId before execution)
./mnemon-horizon add \
  --local \
  --data-root "$DATA_ROOT" \
  --state-dir "$STATE_DIR" \
  --user-id demo \
  --source project-notes \
  --id adr-001 \
  --title "SQLite WAL Mode" \
  --content "All tenant state lives in unified horizon.db under WAL mode."

# 2. Run zero-model lexical BM25 search
./mnemon-horizon search "unified horizon.db WAL" \
  --local \
  --data-root "$DATA_ROOT" \
  --state-dir "$STATE_DIR" \
  --user-id demo \
  --source project-notes

# 3. Inspect the durable operation receipt
./mnemon-horizon op last \
  --local \
  --data-root "$DATA_ROOT" \
  --state-dir "$STATE_DIR" \
  --user-id demo
```

---

## 2. Syncing Markdown Directories or JSONL Record Streams

Sync a local Markdown directory directly into a versioned `Source`, or pipe canonical JSONL records (for example from `mnemon-index export`) into `mnemon-horizon add --jsonl -`:

```bash
mkdir -p "$DATA_ROOT/sample-docs"
cat > "$DATA_ROOT/sample-docs/release-policy.md" <<'EOF'
# Release Policy
Batch writes roll back atomically and every opId identifies at most one operation per tenant.
EOF

./mnemon-horizon source sync docs-vault "$DATA_ROOT/sample-docs" \
  --local \
  --data-root "$DATA_ROOT" \
  --state-dir "$STATE_DIR" \
  --user-id demo

./mnemon-horizon search "Batch writes roll back atomically" \
  --local \
  --data-root "$DATA_ROOT" \
  --state-dir "$STATE_DIR" \
  --user-id demo \
  --source docs-vault
```

---

## 3. Running the HTTP Server (`/v1/*`)

Start the HTTP v1 server (`--mode full` by default, or `--lite` for `/v1/add` + `/v1/search` + `/v1/operations/*`):

```bash
export HORIZON_API_KEY="replace-with-strong-api-key-at-least-16-chars"
export HORIZON_ADMIN_TOKEN="$(./mnemon-horizon admin token)"

./mnemon-horizon serve \
  --listen 127.0.0.1:8090 \
  --admin-listen 127.0.0.1:8091 \
  --data-root "$DATA_ROOT" \
  --auth-key-env HORIZON_API_KEY \
  --admin-token-env HORIZON_ADMIN_TOKEN
```

Configure LLM providers for built-in consolidation (`E`), grounded search (`G`), and `View` builds via `--memory-config /abs/path/to/memory-config.json` (or `~/.config/mnemon-horizon/memory-config.json`). Without model configuration, `mnemon-horizon` runs in deterministic model-free mode (raw storage, citation resolution, lexical search, saved `View` reads/subscriptions/ACKs, and witness-verified declarative `/v1/maintain` mutations).

See [Horizon v1 ABI](horizon-v1-abi.md) and [Horizon Upgrading & Rollback](HORIZON_UPGRADING.md) for full API and storage details.

---

## 4. License

Apache-2.0 (`LICENSE`). Bundled third-party notices: `LICENSE.v8` and `LICENSE.memory-agent`.
