param([string]$OutputDir = (Join-Path $env:LOCALAPPDATA "Programs\AudioStream"))

$ErrorActionPreference = "Stop"
if (-not $OutputDir) { throw "OutputDir cannot be empty" }
$output = Join-Path ([IO.Path]::GetFullPath($OutputDir)) "AudioStream.exe"
$previousCGO = $env:CGO_ENABLED
Push-Location $PSScriptRoot
try {
    # WASAPI 和 Wails 的 Windows 路径均可使用纯 Go 实现。
    $env:CGO_ENABLED = "0"
    go build -tags production -ldflags "-s -w -H windowsgui" -o $output ./cmd/desktop
    if ($LASTEXITCODE -ne 0) { throw "AudioStream desktop build failed" }
    Write-Host "Built AudioStream desktop: $output"
} finally {
    $env:CGO_ENABLED = $previousCGO
    Pop-Location
}
