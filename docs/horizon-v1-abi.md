# Mnemon Horizon v1 HTTP and CLI reference

**English** · [中文](zh/horizon-v1-abi.md)

This reference covers the standalone `mnemon-horizon` binary. Classic `mnemon` Memory and `mnemon-index` each have separate commands and data directories.

## Execution modes

| Goal | Configuration |
|---|---|
| Open a local store | Pass `--local --user-id demo --data-root /absolute/path` to a data command. Use `--state-dir` to select the CLI operation journal directory. |
| Start a service | `mnemon-horizon serve --listen 127.0.0.1:8090 --data-root /absolute/path --auth-key-env HORIZON_API_KEY` |
| Connect to the service | Use `--url http://127.0.0.1:8090` with the credential environment variable selected by `--auth-key-env`. `--local` and `--url` are mutually exclusive. |
| Apply an external maintenance plan | Start the service with `--consolidate off`. The owner can then submit source witnesses to `/v1/maintain`. |
| Use built-in consolidation | Configure a model and call `/v1/consolidate` explicitly, or select `--consolidate on-add` or `background`. |

Model settings can come from `--memory-config`, the default file `~/.config/mnemon-horizon/memory-config.json` or the environment. `OPENAI_API_KEY`, `DEEPSEEK_API_KEY` and `MNEMON_HORIZON_LOCAL_BASE_URL` can enable model access. `--local` controls where the command runs. `--consolidate off` disables automatic consolidation. Use the clean environment in the quickstart to test without model calls.

## Data API

Send UTF-8 JSON with `Content-Type: application/json`. Use `Authorization: Bearer <token>`. When using the service key, specify the tenant with `userId` in the POST body or GET query. Restricted tokens bind the caller to a tenant and permitted scopes. Configure the admin token separately.

| Route | Access | Parameters and results |
|---|---|---|
| `GET /`, `GET /health`, `GET /ready` | Probes | Service health and readiness |
| `POST /v1/write` | `sources` | Atomically write records to `sourceId` and obtain versions, chunk references and an operation ID |
| `POST /v1/consolidate` | `sources` | Run built-in consolidation for pending records in `sourceId` or `sourceIds` |
| `POST /v1/search` | `views` | Supply `query` and optional `sourceIds`, `topK`, `maxCharacters` and `recent` to retrieve content and citations |
| `POST /v1/resolve` | `views` | Read the original text for `chunkIds` with optional `expandContext`, `neighborChunks` and `maxExpandChars` |
| `POST /v1/maintain` | Owner only, automatic consolidation off | Apply `plan` with `opId` against pending source evidence |
| `POST /v1/compose` | `views` | Compose, read or delete a reference-based View by `action` and `id` |
| `GET /v1/operations/{opId}`, `POST /v1/operations/get` | `operations` | Look up the operation state and result |
| `GET /v1/events` | `views` | Receive server-sent events filtered by tenant and token permissions |

The preview endpoints `/v1/add`, `/v1/sources/*`, `/v1/workspace/*`, `/v1/views/*` and `/v1/citations/resolve` have been removed. Both `--mode full` and `--mode lite` use the routes above.

## Records and evidence

Choose one input form per write request. Use top-level `content`, a nested `record`, a `records` array or a `jsonl` string. A request is limited to 4 MiB and a batch to 500 records. Records accept `id`, `content`, `role`, `locator`, `title`, `eventAt` and `supersedes`. Use RFC 3339 timestamps. The optional `contentHash` in `record` or `records` accepts a SHA-256 hex digest or its first 32 hex characters.

Provide `position` inside a record or JSONL line. It requires a `user` or `assistant` role. Use 1–128 ASCII letters, digits, dots, underscores or hyphens for `session` and the optional `turn`. Supply a nonnegative integer `ordinal`. Start the example with `POST /v1/write`.

```json
{
  "userId": "demo",
  "opId": "write-demo-1",
  "sourceId": "discussion",
  "record": {
    "id": "m2",
    "role": "assistant",
    "content": "SQLite.",
    "position": {"session": "demo", "ordinal": 2}
  }
}
```

Keep IDs stable within a source. Replaying an identical record can reuse it. To fill a missing position on a pending record, use a fresh `opId` and the exact original text. The record generation and chunk IDs are preserved. A conflicting position is rejected. To change content, explicitly specify `writeMode: "replace"` and optionally provide `ifVersion` to check the expected version.

### Maintain threads

Send this request to `POST /v1/maintain` for the same tenant and source. The `hash` below is the complete SHA-256 digest of the seven bytes of `SQLite.` without a trailing newline. `[start, end)` denotes UTF-8 byte offsets in the original text. `document` identifies the record written above.

```json
{
  "userId": "demo",
  "opId": "maintain-demo-1",
  "plan": {
    "evidence": [{
      "source": "discussion", "document": "m2",
      "hash": "47e8c06e9042e1ccfd2fa3de5e934219929a4fe3ed058417a871442c73b9490d",
      "start": 0, "end": 7
    }],
    "changes": [{
      "kind": "event", "thread": "new:1", "title": "Storage",
      "text": "Selected SQLite.", "evidence": [0]
    }]
  }
}
```

- `changes[].evidence` contains zero-based evidence indexes. Reference every witness. Each of the evidence and change arrays takes 1–128 entries. The request is limited to 256 KiB.
- Begin a `new:` alias with an `event` and a nonempty title. The `threads` response maps aliases to allocated IDs. To extend a thread, use its assigned ID and existing title.
- Changes also support `fact` and `directive`. Facts require `key` and can set `conflict` or `withdrawn`. The engine checks source coverage and allocates persistent IDs.
- A restricted token with `sources` scope cannot perform maintenance. Insufficient ownership or an incompatible consolidation mode returns HTTP 403 with `maintenance_disabled`.

### Compose a View

Use an `id` beginning with `question-` for `POST /v1/compose`. Create a View with `action: "compose"`, `task` and an `evidence` array. Each reference contains an existing `thread` and `chunk` association and a `hash` made from the first 32 hex characters of the record content digest. Optional `start` and `end` byte offsets must lie within the chunk. The server checks associations and offsets and rejects duplicate references.

`action: "read"` returns the current composition and its `revision`. Supply that revision and the full reference set for updates. Delete with `action: "delete"` and the current revision. On a version conflict, read again before deciding whether to retry.

## Operations and recovery

Assign a stable ID to each operation that accepts `opId`. If the connection fails, query that ID first. Keep the ID for retries of the same request and allocate another for a changed request. For HTTP 400 check fields and ranges, for 401 or 403 check credentials and permissions, and for 409 check the request, versions, positions and source state.

The data CLI includes `write`, `consolidate`, `search`, `resolve`, `op last` and `op get`. Use HTTP for maintenance and composition. `mnemon-horizon admin token` generates a credential. `admin token issue|list|revoke` manages restricted tokens. Configure the admin credential with `--admin-token-env` and a separate listener with `--admin-listen` if needed. Keep tokens out of command arguments, logs and repositories.

Tenant data lives under `users` in the data root. See the [upgrade guide](HORIZON_UPGRADING.md) for offline verification and migration.
