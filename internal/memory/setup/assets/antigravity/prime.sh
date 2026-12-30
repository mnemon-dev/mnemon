#!/bin/bash
# mnemon SessionStart hook for Antigravity.
# Injects memory stats and the behavioral guide as a system message.
# Antigravity hooks read JSON on stdin and must print JSON on stdout.

cat >/dev/null # drain the stdin payload

PROMPT_DIR="${MNEMON_DATA_DIR:-$HOME/.mnemon}/prompt"
# Fall back to legacy location if the resolved path has no guide yet but the
# legacy ~/.mnemon/prompt/ does — preserves existing installs that pre-date
# MNEMON_DATA_DIR-aware setup.
if [ ! -f "${PROMPT_DIR}/guide.md" ] && [ -f "${HOME}/.mnemon/prompt/guide.md" ]; then
  PROMPT_DIR="${HOME}/.mnemon/prompt"
fi

if ! command -v mnemon >/dev/null 2>&1; then
  MSG="[mnemon] Warning: mnemon not found in PATH."
else
  STATS=$(mnemon status 2>/dev/null)
  if [ -n "$STATS" ]; then
    # Use sed to extract JSON values (portable, no jq dependency)
    INSIGHTS=$(echo "$STATS" | sed -n 's/.*"total_insights": *\([0-9]*\).*/\1/p' | head -1)
    EDGES=$(echo "$STATS" | sed -n 's/.*"edge_count": *\([0-9]*\).*/\1/p' | head -1)
    MSG="[mnemon] Memory active (${INSIGHTS:-0} insights, ${EDGES:-0} edges)."
  else
    MSG="[mnemon] Memory active."
  fi
fi

if [ -f "${PROMPT_DIR}/guide.md" ]; then
  MSG="${MSG}
$(cat "${PROMPT_DIR}/guide.md")"
fi

# The guide is arbitrary Markdown, so JSON-escape it properly when python3 is
# available; otherwise fall back to a static pointer message.
if command -v python3 >/dev/null 2>&1; then
  MNEMON_HOOK_MSG="$MSG" python3 -c 'import json, os; print(json.dumps({"injectSteps": [{"systemMessage": {"systemMessage": os.environ["MNEMON_HOOK_MSG"]}}]}))'
else
  printf '%s\n' '{"injectSteps":[{"systemMessage":{"systemMessage":"[mnemon] Memory active. Use the mnemon skill for recall/remember guidance, and read ~/.mnemon/prompt/guide.md when memory judgment is relevant."}}]}'
fi
