# mnemon PreInvocation hook for Antigravity.
# PreInvocation fires before every model call, so only remind on the first
# invocation of a turn (invocationNum 0) to avoid repeating the reminder on
# every step of the tool loop.

$raw = [Console]::In.ReadToEnd()
$invocationNum = $null
try { $invocationNum = ($raw | ConvertFrom-Json).invocationNum } catch {}

if ($invocationNum -ne 0) {
    "{}"
    exit 0
}

'{"injectSteps":[{"systemMessage":{"systemMessage":"[mnemon] Evaluate: recall needed? After responding, evaluate: remember needed?"}}]}'
