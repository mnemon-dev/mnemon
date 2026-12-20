# Mnemon 1.x compatibility

**English** · [中文](zh/COMPATIBILITY.md)

Mnemon 1.0.0 defines the public interfaces below. Within 1.x, updates preserve existing documented calls and the meaning of their results. New commands, options and response fields may appear. Clients should read fields by name and tolerate additional fields.

| Component | What stays compatible |
|---|---|
| Memory | The documented `mnemon` commands, flags and JSON fields. Existing users can keep their `mnemon.db` and continue using the same stores and hooks. |
| [Index](index-README.md) | The `mnemon-index` CLI, public read-only SQL views such as `sessions` and `messages`, and the `message_uid` and `resolve` protocol for checking source text. |
| [Horizon](horizon-README.md) | The `mnemon-horizon` CLI and the documented [HTTP v1 API](horizon-v1-abi.md), including operation receipts, version checks and source references. |
| Go | The exported APIs of `github.com/mnemon-dev/mnemon/pkg/index` and `github.com/mnemon-dev/mnemon/pkg/sessioninput`. |

## Upgrading from 0.2.17

Update Memory through your original installation channel. For an npm installation, run `mnemon update`. No data conversion is required. Install Index or Horizon separately if you need them. They maintain their own `index.db` and `horizon.db`.

**Breaking changes in 1.0.0** — The preview commands `mnemon agency`, `mnemon memory-agent` (including `aml-*`), `mnemon records` and `mnemon serve` have been removed. Check scripts that invoked these commands before updating.

## What can change

Retrieval order, ranking scores, model choices and generated text can evolve. Source verification depends on the original content remaining available. When saving an Index reference, retain its content hash and check the verification status on read.

Use the documented interfaces for storage access. Internal SQLite tables and indexes may change. If a future storage format requires migration, the release will include an upgrade path. See [Horizon storage and rollback](HORIZON_UPGRADING.md) for deployments that already run Horizon.
