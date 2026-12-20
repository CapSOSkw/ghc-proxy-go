<#
.SYNOPSIS
Runs the merge gate locally: gofmt, go vet (host and every release target),
go test, and a CGO_ENABLED=0 cross build of every release target.

.EXAMPLE
pwsh -NoProfile -File scripts/check.ps1
pwsh -NoProfile -File scripts/check.ps1 -Race   # needs a C toolchain (cgo)
#>
param(
    [switch]$Race,
    [string]$Go = 'go'
)
$ErrorActionPreference = 'Stop'
Set-Location (Split-Path -Parent $PSScriptRoot)

$targets = @('darwin/arm64', 'windows/amd64', 'linux/amd64', 'linux/arm64')

function Invoke-Step([string]$Name, [scriptblock]$Body) {
    Write-Host "==> $Name"
    & $Body
    if ($LASTEXITCODE) { throw "$Name failed (exit $LASTEXITCODE)" }
}

& $Go version
$gofmt = Join-Path (Split-Path (Get-Command $Go).Source) 'gofmt'
$unformatted = @(& $gofmt -l .)
if ($LASTEXITCODE) { throw "gofmt failed (exit $LASTEXITCODE)" }
if ($unformatted.Count) { throw "gofmt needed: $($unformatted -join ', ')" }
Write-Host '==> gofmt: clean'

Invoke-Step 'go vet (host)' { & $Go vet ./... }
$saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH; CGO_ENABLED = $env:CGO_ENABLED }
try {
    foreach ($t in $targets) {
        $env:GOOS, $env:GOARCH = $t.Split('/')
        $env:CGO_ENABLED = '0'
        Invoke-Step "go vet ($t)" { & $Go vet ./... }
        $out = [IO.Path]::Combine([IO.Path]::GetTempPath(), "ghc-proxy-go-check-$PID-$($env:GOOS)-$($env:GOARCH)")
        try { Invoke-Step "go build ($t)" { & $Go build -trimpath -o $out ./cmd/ghc-proxy-go } } finally { Remove-Item -LiteralPath $out -Force -ErrorAction SilentlyContinue }
    }
} finally {
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $saved.GOOS, $saved.GOARCH, $saved.CGO_ENABLED
}

if ($Race) {
    $env:CGO_ENABLED = '1'
    try { Invoke-Step 'go test -race' { & $Go test -race -count=1 ./... } } finally { $env:CGO_ENABLED = $saved.CGO_ENABLED }
} else {
    Invoke-Step 'go test' { & $Go test -count=1 ./... }
}
Write-Host 'ALL CHECKS PASSED'
