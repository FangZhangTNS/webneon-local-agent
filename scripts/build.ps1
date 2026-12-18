param(
    [switch]$SkipWebBuild,
    [switch]$BuildZip,
    [switch]$BuildSetup,
    [string]$OutputRoot
)
$ErrorActionPreference = "Stop"
. "$PSScriptRoot/source-zip.ps1"
$root = Split-Path -Parent $PSScriptRoot
if (-not $OutputRoot) { $OutputRoot = $root }
$OutputRoot = [IO.Path]::GetFullPath($OutputRoot, $PWD.Path)
$bin = Join-Path $OutputRoot 'bin'
$dist = Join-Path $OutputRoot 'dist'
function Copy-Extension([string]$StagePath) {
    foreach ($locale in 'en','zh_CN') {
        $target = "$StagePath/extension/_locales/$locale"
        New-Item -ItemType Directory -Force -Path $target | Out-Null
        Copy-Item -LiteralPath "extension/_locales/$locale/messages.json" -Destination $target
    }
    foreach ($name in 'manifest.json','background.js','dom_contracts.js','dom_adapter.js','page_hook.js','popup.html','popup.js','icons/icon16.png','icons/icon32.png','icons/icon48.png','icons/icon128.png') {
        Copy-Item -LiteralPath "extension/$name" -Destination "$StagePath/extension/$name"
    }
}
function Copy-CLIGuides([string]$StagePath) {
    Copy-Item -LiteralPath 'Start WebNeon.cmd','SECURITY.md','SUPPORT.md' -Destination $StagePath
    # The worker scans skills/ at startup. Only the calling agent should discover this manual.
    $hostSkill = Join-Path $StagePath 'host-skills/webneon'
    New-Item -ItemType Directory -Path $hostSkill -Force | Out-Null
    Copy-Item -LiteralPath 'host-skills/webneon/SKILL.md','LICENSE' -Destination $hostSkill
    New-Item -ItemType Directory -Path "$hostSkill/references" -Force | Out-Null
    foreach ($doc in 'setup.md','recovery.md','advanced.md') {
        Copy-Item -LiteralPath "host-skills/webneon/references/$doc" -Destination "$hostSkill/references"
    }
    if (Test-Path 'docs\cli-contract.md' -PathType Leaf) {
        New-Item -ItemType Directory -Path "$StagePath\docs" | Out-Null
        Copy-Item 'docs\cli-contract.md','docs\host-agent.md' "$StagePath\docs\"
    }
    if (Test-Path 'examples' -PathType Container) {
        foreach ($name in 'ask.ps1','review.ps1','review.py','review.mjs','tools/CONTRIBUTING.md','tools/read.json','tools/rejected.json','tools/review.json') {
            $target = Join-Path $StagePath "examples/$name"
            New-Item -ItemType Directory -Force -Path (Split-Path -Parent $target) | Out-Null
            Copy-Item -LiteralPath "examples/$name" -Destination $target
        }
    }
}
Push-Location $root
try {
    if (-not $SkipWebBuild) {
        Write-Host "[1/3] Building desktop web UI..." -ForegroundColor Cyan
        Push-Location (Join-Path $root "web")
        try {
            if (-not (Test-Path "node_modules")) {
                npm ci --no-audit --no-fund
                if ($LASTEXITCODE) { throw 'npm ci failed' }
            }
            npm run typecheck
            if ($LASTEXITCODE -ne 0) { throw "web typecheck failed" }
            npm run build
            if ($LASTEXITCODE -ne 0) { throw "web build failed" }
        } finally { Pop-Location }
    }

    $commit = Get-SourceCommit
    $hash = [Security.Cryptography.IncrementalHash]::CreateHash([Security.Cryptography.HashAlgorithmName]::SHA256)
    try {
        foreach ($name in 'manifest.json','background.js','dom_contracts.js','dom_adapter.js','page_hook.js') {
            $hash.AppendData([IO.File]::ReadAllBytes((Join-Path $root "extension\$name")))
        }
        $extensionBuild = [Convert]::ToHexString($hash.GetHashAndReset()).ToLowerInvariant()
        [string[]]$inputs = Get-ChildItem cmd,internal -File -Recurse | Where-Object {
            ($_.Extension -eq '.go' -and $_.Name -notlike '*_test.go') -or $_.Extension -eq '.syso' -or
            $_.FullName -like '*\server\assets\*' -or $_.FullName -like '*\state\pi_bridge_host.mjs' -or
            $_.FullName -like '*\win32\icon*.png'
        } | Select-Object -ExpandProperty FullName
        [Array]::Sort($inputs, [StringComparer]::Ordinal)
        foreach ($path in $inputs + @("$root\go.mod", "$root\go.sum")) {
            $hash.AppendData([Text.Encoding]::UTF8.GetBytes($path.Substring($root.Length)))
            $hash.AppendData([Security.Cryptography.SHA256]::HashData([IO.File]::ReadAllBytes($path)))
        }
        $sourceBuild = [Convert]::ToHexString($hash.GetHashAndReset()).ToLowerInvariant()
    } finally { $hash.Dispose() }
    $flags = "-X webllm-local-agent/internal/version.Commit=$commit -X webllm-local-agent/internal/version.SourceBuild=$sourceBuild -X webllm-local-agent/internal/version.ExtensionBuild=$extensionBuild"

    New-Item -ItemType Directory -Force -Path $bin | Out-Null
    $env:CGO_ENABLED = "0"

    # Keep Go symbol tables intact (avoid -s -w) to reduce false-positive AV heuristics on unsigned Windows builds.
    Write-Host "[2/3] Building wla.exe and wla-desktop.exe (commit=$commit)..." -ForegroundColor Cyan
    # The source ZIP carries the revision explicitly; Git status and timestamps vary by checkout.
    go build -buildvcs=false -trimpath -ldflags="$flags" -o "$bin\wla.exe" .\cmd\wla
    if ($LASTEXITCODE -ne 0) { throw "go build wla.exe failed" }

    go build -buildvcs=false -trimpath -ldflags="-H=windowsgui $flags" -o "$bin\wla-desktop.exe" .\cmd\wla-desktop
    if ($LASTEXITCODE -ne 0) { throw "go build wla-desktop.exe failed" }

    $version = (Get-Content extension/manifest.json -Raw | ConvertFrom-Json).version
    foreach ($name in 'wla.exe','wla-desktop.exe') {
        $meta = (Get-Item "$bin\$name").VersionInfo
        if ($meta.ProductName -cne 'WebNeon' -or $meta.ProductVersion -ne $version -or $meta.FileVersion -ne $version -or $meta.OriginalFilename -ne $name) {
            throw "Stale Windows resources for $name. Run scripts/windows-resources.ps1 with MinGW windres."
        }
    }

    if ($BuildZip) {
        Write-Host "[3/3] Packaging portable, host skill and source ZIPs..." -ForegroundColor Cyan
        $stage = Join-Path $env:TEMP ("wla-zip-stage-" + [guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Force -Path "$stage\bin", "$stage\extension\icons", "$stage\skills\webllm-bridge", "$stage\skills\webllm-local-agent" | Out-Null
        Copy-Item "$bin\wla.exe", "$bin\wla-desktop.exe" "$stage\bin\"
        if (Test-Path "assets\wla.ico") { Copy-Item "assets\wla.ico" "$stage\wla.ico" }
        Copy-Extension $stage
        Copy-Item "skill\webllm-bridge\SKILL.md" "$stage\skills\webllm-bridge\"
        Copy-Item "skill\webllm-local-agent\SKILL.md" "$stage\skills\webllm-local-agent\"
        Copy-Item "LICENSE", "README.md", "README.zh-CN.md", "RELEASE.md", "THIRD-PARTY-NOTICES.txt" "$stage\"
        Copy-CLIGuides $stage

        New-Item -ItemType Directory -Force -Path $dist | Out-Null
        $zipPath = Join-Path $dist "webneon-local-agent-windows-amd64.zip"
        if (Test-Path $zipPath) {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($zipPath, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
        New-StagedZip -Path $zipPath -Stage $stage

        $skillZip = Join-Path $dist 'webneon-skill.zip'
        if (Test-Path $skillZip) {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($skillZip, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
        New-StagedZip -Path $skillZip -Stage "$stage\host-skills\webneon" -Prefix 'webneon/'

        $sourceZip = Join-Path $dist (Get-SourceArchiveName)
        if (Test-Path -LiteralPath $sourceZip) {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($sourceZip, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
        New-SourceZip -Path $sourceZip -Commit $commit
        $checksums = Get-ReleaseChecksums $dist
        Set-Content -LiteralPath (Join-Path $dist 'SHA256SUMS.txt') -Value $checksums -Encoding ascii

        Add-Type -AssemblyName Microsoft.VisualBasic
        [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($stage, 'OnlyErrorDialogs', 'SendToRecycleBin')
        Write-Host "Release ZIPs and checksums written to $dist" -ForegroundColor Green
    }

    if ($BuildSetup) {
        Write-Host "[3/3] Packaging legacy WebNeon-Setup.exe..." -ForegroundColor Cyan
        $stage = Join-Path $env:TEMP ("wla-setup-stage-" + [guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Force -Path "$stage\bin", "$stage\extension\icons", "$stage\skills\webllm-bridge", "$stage\skills\webllm-local-agent" | Out-Null
        Copy-Item "$bin\wla.exe", "$bin\wla-desktop.exe" "$stage\bin\"
        if (Test-Path "assets\wla.ico") { Copy-Item "assets\wla.ico" "$stage\wla.ico" }
        Copy-Extension $stage
        Copy-Item "LICENSE", "README.md", "README.zh-CN.md", "RELEASE.md", "THIRD-PARTY-NOTICES.txt" "$stage\"
        Copy-Item "skill\webllm-bridge\SKILL.md" "$stage\skills\webllm-bridge\"
        Copy-Item "skill\webllm-local-agent\SKILL.md" "$stage\skills\webllm-local-agent\"

        Copy-CLIGuides $stage
        $payloadZip = Join-Path $root "cmd\wla-setup\payload.zip"
        if (Test-Path $payloadZip) {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($payloadZip, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
        Compress-Archive -Path "$stage\*" -DestinationPath $payloadZip -CompressionLevel Optimal

        New-Item -ItemType Directory -Force -Path $dist | Out-Null
        go build -tags wla_setup -buildvcs=false -trimpath -ldflags="-X webllm-local-agent/internal/version.Commit=$commit" -o "$dist\WebNeon-Setup.exe" .\cmd\wla-setup
        if ($LASTEXITCODE -ne 0) { throw "go build setup failed" }

        Add-Type -AssemblyName Microsoft.VisualBasic
        [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile($payloadZip, 'OnlyErrorDialogs', 'SendToRecycleBin')
        [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($stage, 'OnlyErrorDialogs', 'SendToRecycleBin')
    }

    Write-Host "Build completed cleanly." -ForegroundColor Green
} finally {
    Pop-Location
}
