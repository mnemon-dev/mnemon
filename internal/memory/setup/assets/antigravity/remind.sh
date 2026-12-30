#!/bin/bash
# mnemon PreInvocation hook for Antigravity.
# PreInvocation fires before every model call, so only remind on the first
# invocation of a turn (invocationNum 0) to avoid repeating the reminder on
# every step of the tool loop.

INPUT=$(cat)

case "$INPUT" in
  *'"invocationNum": 0'* | *'"invocationNum":0'*) ;;
  *)
    echo '{}'
    exit 0
    ;;
esac

printf '%s\n' '{"injectSteps":[{"systemMessage":{"systemMessage":"[mnemon] Evaluate: recall needed? After responding, evaluate: remember needed?"}}]}'
