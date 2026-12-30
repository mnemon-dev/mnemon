#!/bin/sh
# mnemon Antigravity PreInvocation hook.

if ! command -v python3 >/dev/null 2>&1; then
  printf '{}\n'
  exit 0
fi

python3 -c '
import json
import math
import sys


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

    inv = payload.get("invocationNum", 0)
    if inv is None:
        inv = 0
    if isinstance(inv, bool) or not isinstance(inv, (int, float)):
        print("{}")
        return
    if math.isnan(inv) or inv != 0:
        print("{}")
        return

    msg = "[mnemon] Evaluate: recall needed? After responding, evaluate: remember needed?"
    print(
        json.dumps(
            {"injectSteps": [{"systemMessage": {"systemMessage": msg}}]},
            separators=(",", ":"),
        )
    )


try:
    main()
except Exception:
    print("{}")
' || printf '{}\n'
exit 0
