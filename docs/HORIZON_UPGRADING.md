# Mnemon Horizon storage upgrades and rollback

**English** · [中文](zh/HORIZON_UPGRADING.md)

Horizon stores tenant data under `<data-root>/users/<userKey>/`. New unified stores use `horizon.db`. Legacy split stores use `records.db`, `memory-index.db` (or `memory-agent.db`) and `memory-views.db`. The model budget ledger is separate from the tenant databases. Check the configured `budgetFile` and the default `model-budget.db` under the data root.

## Before upgrading

1. Stop the server and any local writers. Keep the previous binary and configuration.
2. Take a consistent backup of the entire data root, including manifests and any SQLite sidecar files. Save the CLI state directory and any separately configured ledger as well. Keep credentials private.
3. Test the new binary on a copy of the backup. Use the absolute root containing `users/`. Compare source counts and verify representative records and their citations before switching the live service.

## Verify and migrate offline

```bash
mnemon-horizon storage verify --data-dir /absolute/path/to/copy
# Only for a legacy split layout being migrated to unified storage
mnemon-horizon storage migrate --data-dir /absolute/path/to/copy
mnemon-horizon storage verify --data-dir /absolute/path/to/copy
```

These commands run without model calls. Switching between `serve --mode full` and `serve --mode lite` uses the same storage layout. Stop the running process before restarting in another mode.

## Pending session records

A message written before its session position was known can be enriched while it is still pending. Resubmit its original source ID, record ID, role and exact text with a fresh operation ID and the original session position. The [HTTP reference](horizon-v1-abi.md) gives a working record and maintenance plan.

The update preserves the record generation, chunk IDs and source text. Read the new versions from the receipt before using version checks. Replaying the same position is idempotent. If a different position is already set, the record has been consolidated or the version check fails, inspect the conflict before retrying. Never infer session order from the import time.

## Roll back

Stop all writers and preserve the upgraded directory separately. Restore the verified pre-upgrade snapshot to a separate location and start the previous binary with its matching configuration. Reconcile any operations and budget usage since the snapshot before resuming writes. The CLI exposes `storage verify` and `storage migrate` only. Keep a pre-upgrade copy for rollback.
