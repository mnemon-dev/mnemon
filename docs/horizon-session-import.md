# Import agent sessions and documents into Horizon

**English** · [中文](zh/horizon-session-import.md)

`mnemon-index export` reads the source files selected by the caller. It takes a JSON array of paths on stdin and outputs a JSON array of sessions. `mnemon-horizon write --jsonl` expects one record per line. Map each message to a record and retain its role, text, timestamp, locator and position for resolution and consolidation.

## Import a single Codex session

Use Bash with `mnemon-index`, `mnemon-horizon` and Python 3 on `PATH`. Run the [Index quickstart](index-README.md) first, then set `export ROLLOUT="$sample/.codex/sessions/rollout-demo.jsonl"`. The query below matches that sample. For your own session, set `ROLLOUT` to an absolute path and change the query.

<!-- test:quickstart -->
```bash
(
  set -eo pipefail
  root="$(mktemp -d)"
  python3 - "$ROLLOUT" <<'PY' > "$root/records.jsonl"
import hashlib
import json
import subprocess
import sys

def stable_id(uid):
    return hashlib.sha256(uid.encode("utf-8")).hexdigest()

export = subprocess.run(
    ["mnemon-index", "export", "--format", "codex"],
    input=json.dumps([sys.argv[1]]), stdout=subprocess.PIPE, text=True, check=True,
)
for session in json.loads(export.stdout):
    for message in session["Messages"] or []:
        if message["Role"] not in ("user", "assistant") or not message["DialogueText"].strip():
            continue
        uid = message["MessageUID"]
        record = {
            "id": stable_id(uid), "locator": uid,
            "role": message["Role"], "content": message["DialogueText"],
            "position": {"session": stable_id(session["SessionUID"]), "ordinal": message["Ordinal"]},
        }
        if message.get("CreatedAt"):
            record["eventAt"] = message["CreatedAt"]
        print(json.dumps(record, ensure_ascii=False))
PY
  demo_session() {
    env -i HOME="$root" PATH="$PATH" mnemon-horizon "$@" \
      --local --user-id demo --data-root "$root/data" --state-dir "$root/state"
  }
  demo_session write --source local-sessions --jsonl "$root/records.jsonl"
  demo_session search "SQLite WAL busy timeout" --source local-sessions
)
```

The example writes one user message and one final assistant reply in a temporary directory.

- The SHA-256 hex values used for `id` and `position.session` encode stable identifiers within the allowed character set. `locator` retains the original `MessageUID`. To resolve it in Index, sync the same file into the index first.
- Preserve the original `ordinal`. Omit `turn` if the source has no reliable turn ID. Only include `position` on records with a known user or assistant role.
- The example is for small inputs. Split larger files into ordered batches of at most 500 records, observing the request size limit. Save each receipt before continuing. Handle branches, withdrawals and missing files explicitly in the calling application.
- To supply a missing position, resend the same message ID, role and exact text to its original source with `position`. Only pending records qualify. Check the existing position, version and consolidation status on conflict. See the [upgrade guide](HORIZON_UPGRADING.md).

## Import a Markdown document

In the Bash session from the [Horizon quickstart](horizon-README.md), use `horizon_demo write --source arch-adr --id adr-001 --role document --file ./docs/adr/001.md` to import a selected file. For directories, enumerate the files and supply a stable ID for each document.

## Source coverage

The Go parsers in `pkg/sessioninput` support more than 88 source formats, including locally stored coding sessions, synchronized Codex Cloud files and saved chat exports. They read available files without signing in to online services.

| Input | Examples | How the parser reads it |
|---|---|---|
| Events, snapshots and patches | Claude Code, Codex, DSH, Pi, Copilot, Kimi, Cursor, Vibe | Recovers text from message types, branches and completion events, including Zstandard-compressed JSONL |
| Local databases | OpenCode, Goose, Cursor IDE, Antigravity, Hermes, Zed, Warp | Opens SQLite read-only to decode text, compressed content or known Protobuf fields |
| Project and IDE files | OpenHands, CodeBuddy, Posit Assistant, VS Code Copilot | Follows session indexes, message IDs and event paths |
| Saved web conversations | ChatGPT, Claude.ai, Grok Web, Gemini Apps | Reads saved JSON, ZIP archives with supporting files and Takeout HTML |

Role, branch and turn-completion information varies by host. Review the exported messages before importing them. See the [parser fixtures and coverage](https://github.com/mnemon-dev/mnemon/blob/master/pkg/sessioninput/testdata/README.md).
