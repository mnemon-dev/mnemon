# Mnemon Horizon (`mnemon-horizon`)

**English** · [中文](zh/horizon-README.md)

Horizon stores versioned source records and their chunks in SQLite (`horizon.db`). Events, facts, directives, threads and views can be traced back to the stored evidence. The standalone binary is distributed as `mnemon-horizon_<version>_<os>_<arch>` and via the `mnemon-dev/tap/mnemon-horizon` Homebrew cask.

Run `mnemon-horizon --version` to check the installed build. See [1.x compatibility](COMPATIBILITY.md) for the public CLI and HTTP API.

## Local quickstart

Run this Bash example from the directory containing `mnemon-horizon`. The function uses a temporary home and a clean environment so that the example runs without a server, provider settings or model calls.

<!-- test:quickstart -->
```bash
root="$(mktemp -d)"
horizon_demo() {
  env -i PATH="$PATH" HOME="$root" ./mnemon-horizon "$@" \
    --local --data-root "$root/data" --state-dir "$root/state" --user-id demo
}

horizon_demo write "All tenant state lives in unified horizon.db under WAL mode." \
  --source project-notes --id adr-001 --role document \
  --locator file:adr-001 --title "SQLite WAL Mode"
horizon_demo search "unified horizon.db WAL" --source project-notes
horizon_demo op last
```

The write returns record `adr-001` and its chunk references. Search returns the original sentence with citations. The last operation should have the search result's `opId` and state `succeeded`.

Lexical search recognizes Bengali and Devanagari words, including their vowel signs, alongside English and Han text. On the first writable open of a 1.0.0 database, Horizon resets the search index and rebuilds it in batches. Searches can use the original records in memory while the index catches up. Read-only access leaves the database untouched. Record versions and citations stay the same.

## Files and batches

Continue in the same shell to write a document or read a batch from stdin. Use one record object per line, with a stable ID for each record in the source.

<!-- test:quickstart -->
```bash
printf '%s\n' '# Release policy' 'Keep one receipt per operation.' > "$root/policy.md"
horizon_demo write --source project-notes --role document --id policy --file "$root/policy.md"
horizon_demo write --source discussion --jsonl - <<'JSONL'
{"id":"m1","role":"user","content":"Which database?","position":{"session":"sample","ordinal":1}}
{"id":"m2","role":"assistant","content":"SQLite.","position":{"session":"sample","ordinal":2}}
JSONL
```

`mnemon-index export` produces a JSON array of sessions. Convert each message to a record before using `--jsonl`. The [session import guide](horizon-session-import.md) includes a conversion example.

## HTTP server

Run a separate local service in a new directory. Keep the generated owner key private. Remote CLI commands use `--url http://127.0.0.1:8090` and the same `HORIZON_API_KEY` environment variable.

```bash
export HORIZON_API_KEY="$(./mnemon-horizon admin token)"
./mnemon-horizon serve --listen 127.0.0.1:8090 --data-root "$(mktemp -d)" \
  --auth-key-env HORIZON_API_KEY --consolidate off
```

For built-in consolidation, configure a provider and run the server with automatic consolidation enabled. `--local` selects in-process execution. Model configuration and environment variables can still enable provider calls in that mode.

See the [v1 HTTP and CLI reference](horizon-v1-abi.md) for permissions and the [upgrade guide](HORIZON_UPGRADING.md) for storage checks and rollback.

## License

Apache-2.0 (`LICENSE`). Bundled third-party notices are in `LICENSE.v8` and `LICENSE.memory-agent`.
