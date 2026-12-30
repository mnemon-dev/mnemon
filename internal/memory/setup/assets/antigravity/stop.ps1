# mnemon Stop hook for Antigravity.
# Asks the agent to evaluate writeback once before finishing. Returning
# decision "continue" re-enters the execution loop with the reason injected
# as a system message, so guard against loops: stay silent when this stop is
# already a hook-triggered continuation, when background work is still
# running, or when the user cancelled / the loop errored.

$raw = [Console]::In.ReadToEnd()
$event = $null
try { $event = $raw | ConvertFrom-Json } catch {}

if ($event -and ($event.continuationActive -or $event.fullyIdle -eq $false -or
        $event.terminationReason -eq "USER_CANCELED" -or $event.terminationReason -eq "ERROR")) {
    '{"decision":"stop"}'
    exit 0
}

'{"decision":"continue","reason":"[mnemon] Before finishing, evaluate whether this exchange contains durable facts, decisions, or preferences worth storing with mnemon remember. If nothing qualifies, finish without storing."}'
