$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $PSScriptRoot
Push-Location $root
try {
    New-Item -ItemType Directory -Force -Path "$root\bin" | Out-Null

    Write-Host "Running unit tests..."
    go test -v -count=1 ./...
    if ($LASTEXITCODE -ne 0) { throw "go test failed with exit code $LASTEXITCODE" }

    Write-Host "Building static linux/amd64 binaries..."
    $env:CGO_ENABLED = "0"
    $env:GOOS = "linux"
    $env:GOARCH = "amd64"

    go build -trimpath -ldflags="-s -w" -o "$root\bin\basewire" ./cmd/basewire
    if ($LASTEXITCODE -ne 0) { throw "go build basewire failed with exit code $LASTEXITCODE" }
    go build -trimpath -ldflags="-s -w" -o "$root\bin\basewire-agent" ./cmd/basewire-agent
    if ($LASTEXITCODE -ne 0) { throw "go build basewire-agent failed with exit code $LASTEXITCODE" }

    Get-Item "$root\bin\basewire", "$root\bin\basewire-agent" |
        Select-Object Name, @{N='SizeMB';E={[math]::Round($_.Length / 1MB, 2)}} |
        Format-Table -AutoSize
} finally {
    Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
    Pop-Location
}
