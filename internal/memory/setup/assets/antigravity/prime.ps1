# mnemon Antigravity SessionStart hook for Windows PowerShell.

[Console]::InputEncoding = [Text.Encoding]::UTF8
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)

$raw = [Console]::In.ReadToEnd()
$payload = $null
if ($raw) {
    try {
        $parsed = $raw | ConvertFrom-Json
        if ($parsed -is [System.Management.Automation.PSCustomObject]) {
            $payload = $parsed
        }
    } catch {
        $payload = $null
    }
}

if ($null -ne $payload) {
    $rootProp = $payload.PSObject.Properties['rootConversationId']
    $convProp = $payload.PSObject.Properties['conversationId']
    $rootId = if ($null -ne $rootProp) { $rootProp.Value } else { $null }
    $convId = if ($null -ne $convProp) { $convProp.Value } else { $null }
    if ($rootId -is [string] -and $rootId.Length -gt 0 -and $convId -is [string] -and $convId.Length -gt 0 -and $rootId -cne $convId) {
        Write-Output "{}"
        exit 0
    }
}

function Resolve-Mnemon {
    if ($env:MNEMON_BIN -and (Test-Path -LiteralPath $env:MNEMON_BIN -PathType Leaf)) {
        return $env:MNEMON_BIN
    }

    $command = Get-Command mnemon -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($null -ne $command -and $command.Source) {
        return $command.Source
    }

    $fallback = Join-Path $HOME "go\bin\mnemon.exe"
    if (Test-Path -LiteralPath $fallback -PathType Leaf) {
        return $fallback
    }

    return $null
}

$dataRoot = if ($env:MNEMON_DATA_DIR) { $env:MNEMON_DATA_DIR } else { Join-Path $HOME ".mnemon" }
$defaultRoot = Join-Path $HOME ".mnemon"
$guideCandidates = @(
    (Join-Path $dataRoot "prompt\antigravity\guide.md"),
    (Join-Path $defaultRoot "prompt\antigravity\guide.md"),
    (Join-Path $dataRoot "prompt\guide.md"),
    (Join-Path $defaultRoot "prompt\guide.md")
)
$guidePath = $null
foreach ($candidate in $guideCandidates) {
    if (Test-Path -LiteralPath $candidate -PathType Leaf) {
        $guidePath = $candidate
        break
    }
}

$context = [System.Collections.Generic.List[string]]::new()
$mnemon = Resolve-Mnemon
if ($null -ne $mnemon) {
    $statusLine = "[mnemon] Memory active."
    try {
        $LASTEXITCODE = 0
        $statusText = (& $mnemon status 2>$null | Out-String).Trim()
        if ($LASTEXITCODE -eq 0 -and $statusText) {
            $status = $statusText | ConvertFrom-Json
            if ($status -is [System.Management.Automation.PSCustomObject]) {
                $insightsProp = $status.PSObject.Properties['total_insights']
                $edgesProp = $status.PSObject.Properties['edge_count']
                $insights = if ($null -ne $insightsProp -and $null -ne $insightsProp.Value) { $insightsProp.Value } else { 0 }
                $edges = if ($null -ne $edgesProp -and $null -ne $edgesProp.Value) { $edgesProp.Value } else { 0 }
                $statusLine = "[mnemon] Memory active ($insights insights, $edges edges)."
            }
        }
    } catch {
        $statusLine = "[mnemon] Memory active."
    }
    $context.Add($statusLine)
} else {
    $context.Add("[mnemon] Warning: mnemon not found in PATH. Set MNEMON_BIN or add mnemon to PATH.")
}

if ($null -ne $guidePath) {
    try {
        $guideText = Get-Content -LiteralPath $guidePath -Raw -Encoding UTF8
        if ($guideText) {
            $context.Add($guideText)
        }
    } catch {
    }
}

$text = ($context -join "`n").Trim()
if ($text) {
    [ordered]@{
        injectSteps = @(
            [ordered]@{
                systemMessage = [ordered]@{
                    systemMessage = $text
                }
            }
        )
    } | ConvertTo-Json -Compress -Depth 6
} else {
    Write-Output "{}"
}
exit 0
