#Requires -Version 7.4
param(
    [Parameter(Mandatory)][string]$Version,
    [string]$OutDir = (Join-Path $PSScriptRoot '../dist'),
    [switch]$AllowDirty
)
$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $true
if ($Version -cnotmatch '\Av[0-9]+\.[0-9]+\.[0-9]+\z') { throw 'Expected -Version vX.Y.Z' }
$OutDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutDir)

function Write-TarGz([string]$Binary, [string]$Archive) {
    # The Windows source file has no Unix execute bits.
    $source = [IO.File]::OpenRead($Binary)
    try {
        $entry = [System.Formats.Tar.UstarTarEntry]::new('RegularFile', 'ghc-proxy-go')
        $entry.Mode = [IO.UnixFileMode]493 # 0755
        $entry.DataStream = $source
        $file = [IO.File]::Open($Archive, 'CreateNew')
        try {
            $gzip = [IO.Compression.GZipStream]::new($file, [IO.Compression.CompressionMode]::Compress)
            try {
                $tar = [System.Formats.Tar.TarWriter]::new($gzip)
                try { $tar.WriteEntry($entry) } finally { $tar.Dispose() }
            } finally { $gzip.Dispose() }
        } finally { $file.Dispose() }
    } finally { $source.Dispose() }
}

$saved = $env:GOOS, $env:GOARCH, $env:CGO_ENABLED
$tmp = $null
Push-Location (Split-Path -Parent $PSScriptRoot)
try {
    $commit = git rev-parse --verify HEAD
    if (!$AllowDirty) {
        if (git status --porcelain --untracked-files=all) { throw 'Dirty working tree' }
        if (@(git tag --points-at HEAD) -cnotcontains $Version) { throw "Missing tag $Version at HEAD" }
    } else {
        Write-Warning 'Test build only (-AllowDirty). Do not publish.'
    }
    $null = [IO.Directory]::CreateDirectory($OutDir)
    if (Get-ChildItem -LiteralPath $OutDir -Force) { throw "Output directory must be empty: $OutDir" }

    $tmp = [IO.Directory]::CreateTempSubdirectory('ghc-proxy-go-')
    $env:CGO_ENABLED = '0'
    $pkg = 'github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo'
    $flags = "-s -w -X $pkg.Version=$Version -X $pkg.Commit=$commit"
    $sums = foreach ($target in 'darwin_arm64', 'windows_amd64', 'linux_amd64', 'linux_arm64') {
        $env:GOOS, $env:GOARCH = $target.Split('_')
        Write-Host "==> $target $Version ($commit)"
        $windows = $env:GOOS -eq 'windows'
        $name = if ($windows) { 'ghc-proxy-go.exe' } else { 'ghc-proxy-go' }
        $ext = if ($windows) { 'zip' } else { 'tar.gz' }
        $binary = Join-Path $tmp.FullName $name
        $asset = "ghc-proxy-go_${Version}_$target.$ext"
        $archive = Join-Path $OutDir $asset
        go build -trimpath -ldflags $flags -o $binary ./cmd/ghc-proxy-go
        if ($windows) {
            $zip = [IO.Compression.ZipFile]::Open($archive, 'Create')
            try {
                $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $binary, $name)
            } finally { $zip.Dispose() }
        } else {
            Write-TarGz $binary $archive
        }
        $hash = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
        "$hash  $asset"
    }
    [IO.File]::WriteAllText((Join-Path $OutDir 'SHA256SUMS.txt'), ($sums -join "`n") + "`n")
    Write-Host "Built $OutDir"
} finally {
    Pop-Location
    $env:GOOS, $env:GOARCH, $env:CGO_ENABLED = $saved
    if ($tmp) { $tmp.Delete($true) }
}
