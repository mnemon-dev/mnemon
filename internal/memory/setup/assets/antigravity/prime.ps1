# mnemon SessionStart hook for Antigravity.
# Injects memory stats and the behavioral guide as a system message.
# Antigravity hooks read JSON on stdin and must print JSON on stdout.

$null = [Console]::In.ReadToEnd() # drain the stdin payload

if ($env:MNEMON_DATA_DIR) {
    $promptDir = Join-Path $env:MNEMON_DATA_DIR "prompt"
} else {
    $promptDir = Join-Path $HOME ".mnemon\prompt"
}
# Fall back to legacy location if the resolved path has no guide yet.
if (-not (Test-Path (Join-Path $promptDir "guide.md")) -and (Test-Path (Join-Path $HOME ".mnemon\prompt\guide.md"))) {
    $promptDir = Join-Path $HOME ".mnemon\prompt"
}

if (-not (Get-Command mnemon -ErrorAction SilentlyContinue)) {
    $msg = "[mnemon] Warning: mnemon not found in PATH."
} else {
    $stats = mnemon status 2>$null | Out-String
    if ($stats -match '"total_insights":\s*(\d+)') {
        $insights = $Matches[1]
        $edges = 0
        if ($stats -match '"edge_count":\s*(\d+)') { $edges = $Matches[1] }
        $msg = "[mnemon] Memory active ($insights insights, $edges edges)."
    } else {
        $msg = "[mnemon] Memory active."
    }
}

$guide = Join-Path $promptDir "guide.md"
if (Test-Path $guide) {
    $msg = $msg + "`n" + (Get-Content $guide -Raw)
}

@{ injectSteps = @(@{ systemMessage = @{ systemMessage = $msg } }) } | ConvertTo-Json -Depth 5 -Compress
