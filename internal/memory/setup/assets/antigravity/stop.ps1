# mnemon Antigravity Stop hook for Windows PowerShell.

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

# Gate 1: continuationActive == true OR (executionNum is numeric and > 0)
$contProp = $payload.PSObject.Properties['continuationActive']
if ($null -ne $contProp -and $contProp.Value -is [bool] -and $contProp.Value) {
    Write-Output "{}"
    exit 0
}

$execProp = $payload.PSObject.Properties['executionNum']
if ($null -ne $execProp -and $null -ne $execProp.Value) {
    $execVal = $execProp.Value
    if (($execVal -is [int] -or $execVal -is [long] -or $execVal -is [double] -or $execVal -is [decimal]) -and $execVal -gt 0) {
        Write-Output "{}"
        exit 0
    }
}

# Gate 2: terminationReason is non-empty string AND != "NO_TOOL_CALL"
$termProp = $payload.PSObject.Properties['terminationReason']
if ($null -ne $termProp -and $termProp.Value -is [string] -and $termProp.Value.Length -gt 0 -and $termProp.Value -cne "NO_TOOL_CALL") {
    Write-Output "{}"
    exit 0
}

# Gate 3: fullyIdle property exists AND equals false
$idleProp = $payload.PSObject.Properties['fullyIdle']
if ($null -ne $idleProp -and $idleProp.Value -is [bool] -and -not $idleProp.Value) {
    Write-Output "{}"
    exit 0
}

# Gate 4: subagent guard
$rootProp = $payload.PSObject.Properties['rootConversationId']
$convProp = $payload.PSObject.Properties['conversationId']
$rootId = if ($null -ne $rootProp) { $rootProp.Value } else { $null }
$convId = if ($null -ne $convProp) { $convProp.Value } else { $null }
if ($rootId -is [string] -and $rootId.Length -gt 0 -and $convId -is [string] -and $convId.Length -gt 0 -and $rootId -cne $convId) {
    Write-Output "{}"
    exit 0
}

# Gate 5: transcriptPath inspection
$transcriptProp = $payload.PSObject.Properties['transcriptPath']
if ($null -ne $transcriptProp -and $transcriptProp.Value -is [string] -and $transcriptProp.Value.Length -gt 0) {
    $transcriptPath = $transcriptProp.Value
    if ($transcriptPath.StartsWith("~/") -or $transcriptPath.StartsWith("~\")) {
        $transcriptPath = Join-Path $HOME $transcriptPath.Substring(2)
    }
    if (Test-Path -LiteralPath $transcriptPath -PathType Leaf) {
        try {
            $lines = @(Get-Content -LiteralPath $transcriptPath -Encoding UTF8)
        } catch {
            $lines = @()
        }

        $entries = [System.Collections.Generic.List[object]]::new()
        $lastUserIdx = -1
        foreach ($line in $lines) {
            if ([string]::IsNullOrWhiteSpace($line)) {
                continue
            }
            try {
                $obj = $line | ConvertFrom-Json
            } catch {
                continue
            }
            if ($null -eq $obj -or -not ($obj -is [System.Management.Automation.PSCustomObject])) {
                continue
            }
            $idx = $entries.Count
            $entries.Add($obj)
            $typeProp = $obj.PSObject.Properties['type']
            if ($null -ne $typeProp -and $typeProp.Value -is [string] -and $typeProp.Value -ceq "USER_INPUT") {
                $lastUserIdx = $idx
            }
        }

        $startIdx = if ($lastUserIdx -ge 0) { $lastUserIdx + 1 } else { 0 }
        $tokZh1 = [string]::Concat([string][char]0x6301, [string][char]0x4E45, [string][char]0x8BB0, [string][char]0x5FC6)
        $tokZh2 = [string]::Concat([string][char]0x5199, [string][char]0x5165, [string][char]0x8BB0, [string][char]0x5FC6)

        for ($i = $startIdx; $i -lt $entries.Count; $i++) {
            $entry = $entries[$i]
            $typeProp = $entry.PSObject.Properties['type']
            if ($null -eq $typeProp -or -not ($typeProp.Value -is [string]) -or $typeProp.Value -cne "PLANNER_RESPONSE") {
                continue
            }
            $chunks = [System.Collections.Generic.List[string]]::new()
            $contentProp = $entry.PSObject.Properties['content']
            if ($null -ne $contentProp -and $null -ne $contentProp.Value) {
                if ($contentProp.Value -is [string]) {
                    $chunks.Add($contentProp.Value)
                } else {
                    $chunks.Add((ConvertTo-Json -InputObject $contentProp.Value -Compress -Depth 8))
                }
            }
            $toolCallsProp = $entry.PSObject.Properties['tool_calls']
            if ($null -ne $toolCallsProp -and $null -ne $toolCallsProp.Value) {
                if ($toolCallsProp.Value -is [string]) {
                    $chunks.Add($toolCallsProp.Value)
                } else {
                    $chunks.Add((ConvertTo-Json -InputObject $toolCallsProp.Value -Compress -Depth 8))
                }
            }
            $haystack = ($chunks -join "`n").ToLowerInvariant()
            if (
                $haystack.Contains("mnemon") -or
                $haystack.Contains("durable memory") -or
                $haystack.Contains($tokZh1) -or
                $haystack.Contains($tokZh2)
            ) {
                Write-Output "{}"
                exit 0
            }
        }
    }
}

[ordered]@{
    decision = "continue"
    reason = "[mnemon] Briefly evaluate whether this exchange warrants durable memory. If yes, use the mnemon skill/CLI to remember only durable, non-secret facts; otherwise state briefly that no durable memory is needed. Include [mnemon] in your evaluation, in any language."
} | ConvertTo-Json -Compress -Depth 4
exit 0
