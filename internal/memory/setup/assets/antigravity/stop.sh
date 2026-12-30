#!/bin/bash
# mnemon Stop hook for Antigravity.
# Asks the agent to evaluate writeback once before finishing. Returning
# decision "continue" re-enters the execution loop with the reason injected
# as a system message, so guard against loops: stay silent when this stop is
# already a hook-triggered continuation, when background work is still
# running, or when the user cancelled / the loop errored.

INPUT=$(cat)

case "$INPUT" in
  *'"continuationActive": true'* | *'"continuationActive":true'* | \
  *'"fullyIdle": false'* | *'"fullyIdle":false'* | \
  *'"terminationReason": "USER_CANCELED"'* | *'"terminationReason":"USER_CANCELED"'* | \
  *'"terminationReason": "ERROR"'* | *'"terminationReason":"ERROR"'*)
    printf '%s\n' '{"decision":"stop"}'
    exit 0
    ;;
esac

printf '%s\n' '{"decision":"continue","reason":"[mnemon] Before finishing, evaluate whether this exchange contains durable facts, decisions, or preferences worth storing with mnemon remember. If nothing qualifies, finish without storing."}'
