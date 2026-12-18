param(
    [string]$PackageOutputRoot,
    [string]$PreviousZip,
    [switch]$RequireGuides
)
$ErrorActionPreference = "Stop"
. "$PSScriptRoot/source-zip.ps1"
$root = Split-Path -Parent $PSScriptRoot
if ($PreviousZip) { $PreviousZip = (Resolve-Path -LiteralPath $PreviousZip).Path }
$temporary = -not $PackageOutputRoot
if ($temporary) {
    $PackageOutputRoot = Join-Path $env:TEMP ('wla-verify-' + [guid]::NewGuid().ToString('N'))
} else {
    $PackageOutputRoot = [IO.Path]::GetFullPath($PackageOutputRoot, $PWD.Path)
}
Push-Location $root
try {
    Write-Host "[1/7] Checking Version SSOT & gofmt..." -ForegroundColor Cyan
    $verGo = (Select-String -Path "internal\version\version.go" -Pattern '^\s*Version\s*=\s*"([^"]+)"').Matches[0].Groups[1].Value
    $manifest = Get-Content "extension\manifest.json" -Raw | ConvertFrom-Json
    $verManifest = $manifest.version
    $release = 'V' + ($verGo -replace '\.0$','')
    $web = Get-Content web/package.json -Raw | ConvertFrom-Json
    $lock = Get-Content web/package-lock.json -Raw | ConvertFrom-Json -AsHashtable
    if ($manifest.version_name -cne $release -or $web.version -ne $verGo -or $lock.version -ne $verGo -or $lock.packages[''].version -ne $verGo -or $web.name -ne $lock.name -or $web.name -ne $lock.packages[''].name) {
        throw 'Release label or web package metadata does not match the product version'
    }
    if ($env:GITHUB_REF_TYPE -eq 'tag' -and $env:GITHUB_REF_NAME -cne $release.ToLowerInvariant()) { throw "Unexpected tag for $release" }
    if ($env:GITHUB_ACTIONS -eq 'true' -and (Test-Path -LiteralPath '.git')) {
        $tracked = git -c core.quotepath=false ls-files
        if ($LASTEXITCODE) { throw 'Cannot list tracked source files' }
        $changes = Compare-Object -CaseSensitive -ReferenceObject @(Get-SourceFiles) -DifferenceObject @($tracked)
        if ($changes) { throw "Review the source ZIP manifest: $($changes.InputObject -join ', ')" }
    }
    foreach ($doc in 'README.md','README.zh-CN.md','RELEASE.md') {
        if ((Get-Content $doc -TotalCount 1) -cne "# WebNeon $release") { throw "Stale release title: $doc" }
    }
    $verAdapter = (Select-String -Path "extension\dom_adapter.js" -Pattern 'EXT_VERSION\s*=\s*"([^"]+)"').Matches[0].Groups[1].Value
    if ($verGo -ne $verManifest -or $verGo -ne $verAdapter) {
        throw "Version SSOT mismatch: version.go=$verGo manifest.json=$verManifest dom_adapter.js=$verAdapter"
    }
    $unformatted = gofmt -l .\cmd .\internal
    if ($LASTEXITCODE -ne 0) { throw "gofmt failed" }
    if ($unformatted) {
        throw "Unformatted Go files:`n$unformatted"
    }

    Write-Host "[2/7] Typechecking & building web UI..." -ForegroundColor Cyan
    Push-Location (Join-Path $root "web")
    try {
        npm run typecheck
        if ($LASTEXITCODE -ne 0) { throw "web typecheck failed" }
        node --test setup.test.mjs
        if ($LASTEXITCODE -ne 0) { throw "setup UI tests failed" }
        npm run build
        if ($LASTEXITCODE -ne 0) { throw "web build failed" }
    } finally { Pop-Location }

    if ($env:GITHUB_ACTIONS -eq 'true' -and (Test-Path -LiteralPath '.git')) {
        git diff --exit-code --stat -- internal/server/assets
        if ($LASTEXITCODE) { throw 'Rebuild and commit the desktop assets before packaging' }
    }

    Write-Host "[3/7] Running Chrome MV3 extension tests..." -ForegroundColor Cyan
    node --test extension\*.test.mjs
    if ($LASTEXITCODE -ne 0) { throw "extension tests failed" }

    Write-Host "[4/7] Checking distributable privacy gate..." -ForegroundColor Cyan
    $forbiddenPatterns = @(
        'C:\\Users\\(?!(?:demo|secret|example|user|alice|bob|\.\.\.)(?:\\|"|\)|\s|$))[^\\"\s\)]+',
        'sk-[A-Za-z0-9]{20,}',
        'ghp_[A-Za-z0-9]{20,}',
        'github_pat_[A-Za-z0-9_]{20,}'
    )
    foreach ($name in Get-SourceFiles) {
        if ($name -match '\.(ico|png|syso)$') { continue }
        $raw = Get-Content -LiteralPath $name -Raw
        foreach ($pat in $forbiddenPatterns) {
            if ($raw -match $pat) {
                throw "PRIVACY GATE FAILED: matched pattern '$pat' in $name"
            }
        }
    }

    Write-Host "[5/7] Running go vet & go test..." -ForegroundColor Cyan
    $env:CGO_ENABLED = "0"
    go vet ./...
    if ($LASTEXITCODE -ne 0) { throw "go vet failed" }
    # The timeout covers a whole package, including the on-disk journal and restart tests.
    go test -count=1 -timeout=12m ./...
    if ($LASTEXITCODE -ne 0) { throw "go test failed" }

    Write-Host "[6/7] Checking offline failure and recovery fixtures..." -ForegroundColor Cyan
    python -B scripts\test_reliability_probe.py
    if ($LASTEXITCODE -ne 0) { throw "offline reliability tests failed" }
    python -B scripts\test_quill_render.py
    if ($LASTEXITCODE -ne 0) { throw "offline worker rendering tests failed" }

    Write-Host "[7/7] Testing release ZIPs, source rebuild, legacy calls and v1 contract..." -ForegroundColor Cyan
    & "$PSScriptRoot\build.ps1" -SkipWebBuild -BuildZip -OutputRoot $PackageOutputRoot
    $dist = Join-Path $PackageOutputRoot 'dist'
    Test-ReleaseArchives $dist
    $portable = Join-Path $dist 'webneon-local-agent-windows-amd64.zip'
    Test-SourceRebuild -SourceZip (Join-Path $dist (Get-SourceArchiveName)) -PortableZip $portable
    $testArgs = @($portable)
    if ($PreviousZip) { $testArgs += @('--previous-zip', $PreviousZip) }
    if ($RequireGuides) { $testArgs += '--require-guides' }
    python -B scripts\test_portable.py @testArgs
    if ($LASTEXITCODE -ne 0) { throw "portable ZIP verification failed" }

    Write-Host "ALL VERIFICATION GATES PASSED." -ForegroundColor Green
} finally {
    Pop-Location
    if ($temporary -and (Test-Path -LiteralPath $PackageOutputRoot)) {
        Add-Type -AssemblyName Microsoft.VisualBasic
        [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($PackageOutputRoot, 'OnlyErrorDialogs', 'SendToRecycleBin')
    }
}
