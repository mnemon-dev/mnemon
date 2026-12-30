#!/bin/sh
# mnemon Antigravity Stop hook.

if ! command -v python3 >/dev/null 2>&1; then
  printf '{}\n'
  exit 0
fi

python3 -c '
import json
import math
import os
import sys

SILENCE_TOKENS = (
    "mnemon",
    "durable memory",
    "\u6301\u4e45\u8bb0\u5fc6",
    "\u5199\u5165\u8bb0\u5fc6",
)


def expand_home(path):
    home = os.environ.get("HOME") or os.path.expanduser("~")
    if path.startswith("~/") or path.startswith("~\\"):
        return os.path.join(home, path[2:])
    return path


def transcript_already_evaluated(transcript_path):
    path = expand_home(transcript_path)
    if not os.path.isfile(path):
        return False
    try:
        with open(path, "rb") as f:
            text = f.read().decode("utf-8", "replace").lstrip("\ufeff")
    except Exception:
        return False

    entries = []
    last_user_idx = -1
    for line in text.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        try:
            obj = json.loads(stripped)
        except Exception:
            continue
        if not isinstance(obj, dict):
            continue
        idx = len(entries)
        entries.append(obj)
        if obj.get("type") == "USER_INPUT":
            last_user_idx = idx

    start_idx = last_user_idx + 1 if last_user_idx >= 0 else 0
    for entry in entries[start_idx:]:
        if entry.get("type") != "PLANNER_RESPONSE":
            continue
        chunks = []
        content = entry.get("content")
        if isinstance(content, str):
            chunks.append(content)
        elif content is not None:
            chunks.append(json.dumps(content, ensure_ascii=False))
        tool_calls = entry.get("tool_calls")
        if isinstance(tool_calls, str):
            chunks.append(tool_calls)
        elif tool_calls is not None:
            chunks.append(json.dumps(tool_calls, ensure_ascii=False))
        haystack = "\n".join(chunks).lower()
        for token in SILENCE_TOKENS:
            if token in haystack:
                return True
    return False


def main():
    raw = sys.stdin.buffer.read().decode("utf-8", "replace")
    try:
        payload = json.loads(raw)
    except Exception:
        print("{}")
        return

    if not isinstance(payload, dict):
        print("{}")
        return

    # Gate 1: continuationActive == true OR (executionNum is numeric and > 0)
    if payload.get("continuationActive") is True:
        print("{}")
        return
    exec_num = payload.get("executionNum")
    if (
        not isinstance(exec_num, bool)
        and isinstance(exec_num, (int, float))
        and not math.isnan(exec_num)
        and exec_num > 0
    ):
        print("{}")
        return

    # Gate 2: terminationReason is non-empty string AND != "NO_TOOL_CALL"
    term_reason = payload.get("terminationReason")
    if isinstance(term_reason, str) and term_reason and term_reason != "NO_TOOL_CALL":
        print("{}")
        return

    # Gate 3: fullyIdle property exists AND equals false
    if "fullyIdle" in payload and payload["fullyIdle"] is False:
        print("{}")
        return

    # Gate 4: subagent guard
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

    # Gate 5: transcriptPath inspection
    transcript_path = payload.get("transcriptPath")
    if isinstance(transcript_path, str) and transcript_path:
        if transcript_already_evaluated(transcript_path):
            print("{}")
            return

    print(
        json.dumps(
            {
                "decision": "continue",
                "reason": (
                    "[mnemon] Briefly evaluate whether this exchange warrants durable memory. "
                    "If yes, use the mnemon skill/CLI to remember only durable, non-secret facts; "
                    "otherwise state briefly that no durable memory is needed. "
                    "Include [mnemon] in your evaluation, in any language."
                ),
            },
            separators=(",", ":"),
        )
    )


try:
    main()
except Exception:
    print("{}")
' || printf '{}\n'
exit 0
