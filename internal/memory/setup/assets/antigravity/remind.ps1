# mnemon Antigravity PreInvocation hook for Windows PowerShell.

[Console]::InputEncoding = [Text.Encoding]::UTF8
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)

$raw = [Console]::In.ReadToEnd()
if ([string]::IsNullOrWhiteSpace($raw)) {
    Write-Output "{}"
    exit 0
}

try {
    $payload = $raw | ConvertFrom-Json
} catch {
    Write-Output "{}"
    exit 0
}

if ($null -eq $payload -or -not ($payload -is [System.Management.Automation.PSCustomObject])) {
    Write-Output "{}"
    exit 0
}

$rootProp = $payload.PSObject.Properties['rootConversationId']
$convProp = $payload.PSObject.Properties['conversationId']
$rootId = if ($null -ne $rootProp) { $rootProp.Value } else { $null }
$convId = if ($null -ne $convProp) { $convProp.Value } else { $null }
if ($rootId -is [string] -and $rootId.Length -gt 0 -and $convId -is [string] -and $convId.Length -gt 0 -and $rootId -cne $convId) {
    Write-Output "{}"
    exit 0
}

$invProp = $payload.PSObject.Properties['invocationNum']
$inv = 0
if ($null -ne $invProp -and $null -ne $invProp.Value) {
    $invVal = $invProp.Value
    if ($invVal -is [int] -or $invVal -is [long] -or $invVal -is [double] -or $invVal -is [decimal]) {
        $inv = $invVal
    } else {
        Write-Output "{}"
        exit 0
    }
}

if ($inv -ne 0) {
    Write-Output "{}"
    exit 0
}

[ordered]@{
    injectSteps = @(
        [ordered]@{
            systemMessage = [ordered]@{
                systemMessage = "[mnemon] Evaluate: recall needed? After responding, evaluate: remember needed?"
            }
        }
    )
} | ConvertTo-Json -Compress -Depth 6
exit 0
