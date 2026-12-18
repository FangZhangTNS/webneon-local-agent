function Get-SourceCommit {
    $root = Split-Path -Parent $PSScriptRoot
    $marker = Join-Path $root 'SOURCE_COMMIT'
    if (Test-Path -LiteralPath (Join-Path $root '.git')) {
        $commit = git -C $root rev-parse --verify -q HEAD
        if ($LASTEXITCODE -eq 1) { return 'dev' } # No first commit yet.
        if ($LASTEXITCODE -ne 0) { throw 'Could not read the Git revision' }
    } elseif (Test-Path -LiteralPath $marker) {
        if ([IO.File]::GetAttributes($marker) -band [IO.FileAttributes]::ReparsePoint) { throw 'Linked source revision' }
        $commit = [IO.File]::ReadAllText($marker).Trim()
    } else {
        return 'dev'
    }
    if ($commit -cnotmatch '\A(?:dev|[0-9a-f]{40}|[0-9a-f]{64})\z') { throw 'Invalid source revision' }
    return $commit
}

function Get-SourceArchiveName {
    $manifest = Get-Content -LiteralPath "$PSScriptRoot/../extension/manifest.json" -Raw | ConvertFrom-Json
    $tag = $manifest.version_name.ToLowerInvariant()
    if ($tag -cnotmatch '\Av\d+\.\d+(?:\.\d+)?\z') { throw 'Invalid release label' }
    return "webneon-local-agent-$tag-source.zip"
}

function Get-SourceFiles {
    # Each row lists a directory and its exact filenames. No filesystem or Git globs.
    'Start WebNeon.cmd'
    $manifest = @'
. .gitattributes .gitignore CHANGELOG.md CONTRIBUTING.md LICENSE README.md README.zh-CN.md RELEASE.md SECURITY.md SUPPORT.md
. THIRD-PARTY-NOTICES.txt go.mod go.sum
.github/ISSUE_TEMPLATE bug_report.md
.github/workflows ci-release.yml
assets wla-256.png wla.ico
cmd/wla accounts.go accounts_privacy_test.go agent_framework.go chat.go chat_slot_test.go cli_test.go contract.go
cmd/wla framework.go job_output.go jobs.go main.go manage.go pack.go recovery_contract_test.go rsrc_windows_amd64.syso
cmd/wla pack_other.go pack_windows.go pack_windows_test.go
cmd/wla run.go run_attachments_test.go run_context_test.go run_input.go run_input_test.go run_schema.go run_test.go
cmd/wla serve.go tools.go
cmd/wla/testdata/legacy cases.json
cmd/wla-desktop main.go rsrc_windows_amd64.syso
cmd/wla-setup main.go
docs architecture.md cli-contract.md host-agent.md
examples ask.ps1 review.mjs review.ps1 review.py
examples/tools CONTRIBUTING.md read.json rejected.json review.json
extension artifact_extract.test.mjs background.js dom_adapter.js dom_contracts.js dom_contracts.test.mjs
extension dom_language.test.mjs dom_reliability.test.mjs manifest.json page_hook.js popup.html popup.js
extension popup_locale.test.mjs test_dom_harness.mjs window_ops.test.mjs worker_hardening.test.mjs
extension/_locales/en messages.json
extension/_locales/zh_CN messages.json
extension/icons icon128.png icon16.png icon32.png icon48.png
host-skills/webneon SKILL.md
host-skills/webneon/references advanced.md recovery.md setup.md
internal/approval approval_test.go broker.go policy.go robustness_test.go
internal/extbridge bridge.go bridge_test.go bridge_trace_test.go multiprofile_test.go reliability.go reliability_test.go ws.go
internal/ipc explorer_launch_windows.go ipc.go state_dir_test.go
internal/llm anthropic.go gemini.go openai.go provider_test.go robustness_test.go store.go types.go
internal/mcpclient http.go manager.go mcpclient_test.go stdio.go types.go
internal/protocol accounts.go accounts_test.go direct.go errors.go projects.go protocol.go readiness.go
internal/screenshot capture_other.go capture_windows.go common.go common_test.go screenshot_test.go
internal/server accounts_admission_test.go accounts_api.go accounts_public_test.go attachment_binding_test.go
internal/server bridge_api.go bridge_options.go bridge_reliability.go capacity.go chat_api.go chrome_profiles.go
internal/server contract_integration_test.go diag_api.go diag_api_test.go dialog_api.go direct_api.go direct_api_ops.go
internal/server direct_api_send.go direct_archive_ops_test.go ephemeral_privacy_test.go events_api.go extbridge_api.go
internal/server framework_api.go framework_api_test.go job_events.go job_lock_unix.go job_lock_windows.go
internal/server job_persistence.go job_persistence_test.go job_recovery_test.go job_request.go jobs_api.go prefs_api.go
internal/server proc_other.go proc_windows.go projects_plugins_api.go reliability_integration_test.go robustness_test.go
internal/server rotlog.go rules_api.go screenshot_api.go server.go server_helpers.go server_test.go session_lifecycle.go
internal/server skills_api.go turn_orchestrator.go update_api.go webgemini_parity_test.go webllm_compaction.go
internal/server/assets app.css app.js index.html
internal/shellbridge attachment_audio_test.go attachments.go audio.go bridge_test.go catalog.go catalog_contract_test.go
internal/shellbridge checkpoint.go checkpoint_git_test.go context_compactor.go diff.go edge.go edge_other.go edge_test.go
internal/shellbridge edge_windows.go framework_test.go page_batch_test.go protocol.go protocol_test.go provider_limit_test.go
internal/shellbridge provider_runner.go recycle_guard.go recycle_guard_test.go recycle_other.go recycle_windows.go
internal/shellbridge robustness_test.go runner.go runner_evidence.go runner_reliability_test.go runner_retry_test.go
internal/shellbridge runner_test.go settle_test.go shell.go shell_other.go shell_test.go shell_windows.go subagent.go
internal/shellbridge supervisor.go supervisor_hygiene_test.go supervisor_test.go tool_batch.go tool_validation.go turn.go
internal/shellbridge webgemini_adapt_test.go workspace.go workspace_test.go workspace_tools.go
internal/state accounts.go accounts_selection.go accounts_sync.go accounts_test.go accounts_verification_test.go
internal/state bridge_jobs.go bridge_jobs_test.go context_inject.go context_inject_test.go context_preview.go
internal/state direct_chat.go direct_chat_archive.go direct_chat_archive_integrity_test.go direct_chat_fork.go
internal/state direct_chat_messages.go direct_chat_sqlite.go direct_chat_test.go framework_pi_test.go helpers.go paths.go
internal/state pi_bridge_host.mjs pi_compat.go pi_compat_test.go pi_themes.go prefs.go prefs_test.go projects.go
internal/state robustness_test.go shell_scope_test.go skill_index.go skill_index_test.go sqlite_store.go sqlite_store_test.go
internal/state webllm_db.go webllm_db_compact.go webllm_db_test.go webllm_db_turns.go webllm_plugins.go
internal/update update.go update_test.go
internal/version version.go
internal/win32 capture.go helpers_windows.go icon.go icon16.png icon32.png stage_window.go stage_window_test.go
internal/win32 webview_com.go worker_zorder_other.go worker_zorder_test.go worker_zorder_windows.go
scripts build.ps1 gen-icon.py install.ps1 quill_render.py reliability_audit.py reliability_probe.py reliability_report.py
scripts source-zip.ps1 test_browser_offline.py test_cli_offline.py test_portable.py test_quill_render.py
scripts test_reliability_probe.py test_windows_desktop.py verify.ps1 windows-resources.ps1
skill/webllm-bridge SKILL.md
skill/webllm-local-agent SKILL.md
web build.mjs package-lock.json package.json setup.test.mjs tsconfig.json
web/src api.ts i18n.ts index.html main.tsx markdown.ts styles.css time.ts
web/src/views AccountsView.tsx ChatView.tsx HostSetup.tsx SettingsView.tsx
'@
    foreach ($row in $manifest -split '\r?\n') {
        $dir, $files = $row -split ' '
        foreach ($file in $files) {
            if ($dir -eq '.') { $file } else { "$dir/$file" }
        }
    }
}

function Get-SourceEntries([string]$Commit) {
    $root = Split-Path -Parent $PSScriptRoot
    $entries = [ordered]@{ SOURCE_COMMIT = [Text.Encoding]::ASCII.GetBytes("$Commit`n") }
    foreach ($name in Get-SourceFiles) {
        $path = $root
        foreach ($part in $name.Split('/')) {
            $path = Join-Path $path $part
            if ([IO.File]::GetAttributes($path) -band [IO.FileAttributes]::ReparsePoint) {
                throw "Source path contains a link: $name"
            }
        }
        $entries.Add($name, [IO.File]::ReadAllBytes($path))
    }
    return $entries
}

function New-ReleaseZip([string]$Path, [System.Collections.IDictionary]$Entries, [string]$Prefix = '') {
    $archive = [IO.Compression.ZipFile]::Open($Path, 'Create')
    try {
        [string[]]$names = @($Entries.Keys)
        [Array]::Sort($names, [StringComparer]::Ordinal)
        foreach ($name in $names) {
            $entry = $archive.CreateEntry($Prefix + $name, [IO.Compression.CompressionLevel]::Optimal)
            $entry.LastWriteTime = [DateTimeOffset]::new(2000, 1, 1, 0, 0, 0, [TimeSpan]::Zero)
            $stream = $entry.Open()
            try { $stream.Write($Entries[$name], 0, $Entries[$name].Length) } finally { $stream.Dispose() }
        }
    } finally { $archive.Dispose() }
}

function New-SourceZip([string]$Path, [string]$Commit) {
    New-ReleaseZip -Path $Path -Entries (Get-SourceEntries $Commit) -Prefix 'webneon-local-agent/'
}

function New-StagedZip([string]$Path, [string]$Stage, [string]$Prefix = '') {
    $entries = [ordered]@{}
    foreach ($file in Get-ChildItem -LiteralPath $Stage -File -Recurse) {
        $name = [IO.Path]::GetRelativePath($Stage, $file.FullName).Replace('\', '/')
        $entries.Add($name, [IO.File]::ReadAllBytes($file.FullName))
    }
    New-ReleaseZip -Path $Path -Entries $entries -Prefix $Prefix
}

function Get-ReleaseChecksums([string]$Dist) {
    # install.ps1 reads the portable digest first.
    foreach ($name in 'webneon-local-agent-windows-amd64.zip','webneon-skill.zip',(Get-SourceArchiveName)) {
        $hash = (Get-FileHash -LiteralPath (Join-Path $Dist $name) -Algorithm SHA256).Hash.ToLowerInvariant()
        "$hash  $name"
    }
}

function Test-ReleaseChecksums([string]$Dist) {
    $rows = Get-Content -LiteralPath (Join-Path $Dist 'SHA256SUMS.txt') -Encoding ascii
    if (($rows -join "`n") -cne ((Get-ReleaseChecksums $Dist) -join "`n")) { throw 'Release checksum mismatch' }
}

function Test-ReleaseArchives([string]$Dist) {
    Test-ReleaseChecksums $Dist
    $expected = Get-SourceEntries (Get-SourceCommit)
    $archive = [IO.Compression.ZipFile]::OpenRead((Join-Path $Dist (Get-SourceArchiveName)))
    try {
        foreach ($entry in $archive.Entries) {
            if (-not $entry.FullName.StartsWith('webneon-local-agent/', [StringComparison]::Ordinal)) { throw 'Unexpected source root' }
            $name = $entry.FullName.Substring('webneon-local-agent/'.Length)
            if ($name -cnotin $expected.Keys) { throw "Unexpected or duplicate source entry: $name" }
            $stream = $entry.Open()
            try { $actual = [Security.Cryptography.SHA256]::HashData($stream) } finally { $stream.Dispose() }
            $digest = [Security.Cryptography.SHA256]::HashData($expected[$name])
            if ([Convert]::ToHexString($actual) -cne [Convert]::ToHexString($digest)) { throw "Stale source: $name" }
            $expected.Remove($name)
        }
        if ($expected.Count) { throw "Missing source entries: $($expected.Keys -join ', ')" }
    } finally { $archive.Dispose() }
}

function Test-SourceRebuild([string]$SourceZip, [string]$PortableZip) {
    # Reuse the bundled desktop assets so the second Go build needs no npm install.
    $source = Join-Path $env:TEMP ('wla-source-' + [guid]::NewGuid().ToString('N'))
    try {
        [IO.Compression.ZipFile]::ExtractToDirectory($SourceZip, $source)
        $checkout = Join-Path $source 'webneon-local-agent'
        & "$checkout/scripts/build.ps1" -SkipWebBuild
        $archive = [IO.Compression.ZipFile]::OpenRead($PortableZip)
        try {
            foreach ($name in 'bin/wla.exe','bin/wla-desktop.exe') {
                $entry = $archive.GetEntry($name)
                if (-not $entry) { throw "Missing portable binary: $name" }
                $stream = $entry.Open()
                try { $hash = [Security.Cryptography.SHA256]::HashData($stream) } finally { $stream.Dispose() }
                if ([Convert]::ToHexString($hash) -cne (Get-FileHash -LiteralPath "$checkout/$name" -Algorithm SHA256).Hash) {
                    throw "Source rebuild differs from portable binary: $name"
                }
            }
        } finally { $archive.Dispose() }
        Write-Host 'PASS source ZIP: both rebuilt executables match the portable ZIP.' -ForegroundColor Green
    } finally {
        if (Test-Path -LiteralPath $source) {
            Add-Type -AssemblyName Microsoft.VisualBasic
            [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteDirectory($source, 'OnlyErrorDialogs', 'SendToRecycleBin')
        }
    }
}
