#!/bin/sh
# mnemon Antigravity SessionStart hook.

if ! command -v python3 >/dev/null 2>&1; then
  printf '{}\n'
  exit 0
fi

python3 -c '
import json
import os
import shutil
import subprocess
import sys


def resolve_mnemon(home):
    env_bin = os.environ.get("MNEMON_BIN", "")
    if env_bin and os.path.isfile(env_bin) and os.access(env_bin, os.X_OK):
        return env_bin
    found = shutil.which("mnemon")
    if found:
        return found
    go_bin = os.path.join(home, "go", "bin", "mnemon")
    if os.path.isfile(go_bin) and os.access(go_bin, os.X_OK):
        return go_bin
    return None


def resolve_guide(home):
    data_dir = os.environ.get("MNEMON_DATA_DIR") or os.path.join(home, ".mnemon")
    default_dir = os.path.join(home, ".mnemon")
    candidates = [
        os.path.join(data_dir, "prompt", "antigravity", "guide.md"),
        os.path.join(default_dir, "prompt", "antigravity", "guide.md"),
        os.path.join(data_dir, "prompt", "guide.md"),
        os.path.join(default_dir, "prompt", "guide.md"),
    ]
    for path in candidates:
        if os.path.isfile(path):
            return path
    return None


def main():
    raw = sys.stdin.buffer.read().decode("utf-8", "replace")
    try:
        payload = json.loads(raw)
        if not isinstance(payload, dict):
            payload = {}
    except Exception:
        payload = {}

    root_id = payload.get("rootConversationId")
    conv_id = payload.get("conversationId")
    if (
        isinstance(root_id, str)
        and root_id
        and isinstance(conv_id, str)
        and conv_id
        and root_id != conv_id
    ):
        print("{}")
        return

    home = os.environ.get("HOME") or os.path.expanduser("~")
    parts = []
    mnemon = resolve_mnemon(home)
    if mnemon:
        status_line = "[mnemon] Memory active."
        try:
            proc = subprocess.run(
                [mnemon, "status"],
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                timeout=8,
                check=False,
            )
            status_text = proc.stdout.decode("utf-8", "replace").strip()
            if proc.returncode == 0 and status_text:
                status = json.loads(status_text)
                if isinstance(status, dict):
                    insights = status.get("total_insights")
                    if insights is None:
                        insights = 0
                    edges = status.get("edge_count")
                    if edges is None:
                        edges = 0
                    status_line = "[mnemon] Memory active ({} insights, {} edges).".format(
                        insights, edges
                    )
        except Exception:
            status_line = "[mnemon] Memory active."
        parts.append(status_line)
    else:
        parts.append(
            "[mnemon] Warning: mnemon not found in PATH. Set MNEMON_BIN or add mnemon to PATH."
        )

    guide_path = resolve_guide(home)
    if guide_path:
        try:
            with open(guide_path, "rb") as f:
                guide_text = f.read().decode("utf-8", "replace").lstrip("\ufeff")
            if guide_text:
                parts.append(guide_text)
        except Exception:
            pass

    text = "\n".join(parts).strip()
    if text:
        print(
            json.dumps(
                {"injectSteps": [{"systemMessage": {"systemMessage": text}}]},
                separators=(",", ":"),
            )
        )
    else:
        print("{}")


try:
    main()
except Exception:
    print("{}")
' || printf '{}\n'
exit 0
