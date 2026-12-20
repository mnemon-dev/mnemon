# Mnemon Horizon Storage Upgrading & Rollback Guide

Mnemon Horizon stores per-tenant state inside `<data-root>/users/<userKey>/` while keeping model billing ledgers in a separate private `budget.db` (`--budget-file` / `memoryConfig.budgetFile`) outside tenant storage migrations.

## 1. Storage Layouts & Schema Versioning

Horizon supports two tenant file layouts sharing identical SQLite schemas:

| Layout | Files per Tenant | Default For |
|---|---|---|
| **Unified (`unified`)** | `horizon.db` (+ `horizon-storage.json`) | New `mnemon-horizon serve` tenants |
| **3-DB Split (`split`)** | `records.db`, `memory-index.db` (or `memory-agent.db`), `memory-views.db` | Pre-Horizon tenants (`ecc6de89`) and `rollback-export` output |

Business schema versions (`schema_migrations`, currently `CurrentBusinessSchemaVersion = 2`) are tracked separately from layout format (`unified` vs `split`). Opening either layout runs idempotent, additive schema migrations (`records_v2_streams_receipts_attachments`, `overlay_v2_composed_memories`, `aux_v2_candidates_versions_subscriptions`).

## 2. Verifying, Migrating & Rolling Back (`0` Model Calls)

Always stop writer processes (so `--data-root` lock is released and WAL checkpoints cleanly) before running offline storage commands:

```sh
# Inspect SHA-256 revision digests and all table/index invariants across every tenant
mnemon-horizon storage verify --data-dir /absolute/data-root

# Migrate legacy 3-DB tenants to Unified horizon.db (archives *.pre-horizon.bak, leaves budget.db untouched)
mnemon-horizon storage migrate --data-dir /absolute/data-root

# Roll back Unified horizon.db tenants to legacy 3-DB split layout (archives horizon.db.rolled-back.bak)
mnemon-horizon storage rollback-export --data-dir /absolute/data-root
```

All three commands execute strictly with `modelCalls == 0`.

## 3. Compatibility with Pinned Baseline `ecc6de89`

When rolling back to the pinned pre-Horizon baseline `ecc6de89`:

- **What `ecc6de89` supports directly**:
  - Reading and writing raw records, documents, and sources (`records.db`), reading/updating consolidated `overlays` and `timelines` (`memory-index.db` / `memory-agent.db`), and reading/rebuilding built Views (`views` rows with `serial >= 1` and populated search snapshots).
- **What stays parked safely in extension metadata**:
  - Unbuilt virtual View definitions (`serial == 0` or `search == null`) are moved into `horizon_ext_unbuilt_views` during `rollback-export` so `ecc6de89`'s strict `ViewStore.load` (`s.Serial < 1`) does not reject `/views/list` or `/views/read`.
  - Horizon v4.1 extended structures (`composed_memories`, `view_subscriptions`, `view_versions`, `view_candidates`, `source_attachments`, `source_streams`, `write_receipts`) remain stored intact in SQLite extension tables ignored by `ecc6de89`.
- **Re-upgrading to v4.1**:
  - Opening the rolled-back 3-DB directory directly or running `mnemon-horizon storage migrate` restores `horizon_ext_unbuilt_views` rows back into `views` (`INSERT OR IGNORE`, preserving any built View written by `ecc6de89`), re-activates subscriptions, attachments, and composed memories, and automatically marks existing Views as `needsRefresh: true` whenever source records changed during the `ecc6de89` interval.
  - Note: Do not claim `ecc6de89` executes v4.1-only workflows while rolled back; extension relationships are preserved dormant for v4.1 re-upgrade.

## 4. Switching Between Lite and Full Runtime Modes

Lite mode (`--mode lite` or `--lite`) and Full mode (`--mode full`, default) share the exact same `--data-root` and database schema:

1. Stop incoming requests and shut down the running `mnemon-horizon serve` process cleanly so in-flight operations settle.
2. Restart with `--lite` / `--mode lite` or `--mode full`.

No data migration is required. Running in Lite mode hides orchestration endpoints (`/v1/sources/*`, `/v1/views/*`, `/v1/workspace/*`, `/v1/citations/*` return HTTP `404 {"code":"lite_mode_disabled",...}`) while preserving all existing View definitions, published versions, attachments, and consumer subscriptions untouched on disk for when Full mode is re-enabled.
