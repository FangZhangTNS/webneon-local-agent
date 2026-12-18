# Contributing to WebNeon

Use Windows x64, Git, PowerShell 7, Go matching `go.mod`, Python 3.11 and Node.js 22.12 or newer. Start from a fresh checkout. From its root:

```powershell
npm ci --prefix web --no-audit --no-fund
if ($LASTEXITCODE) { throw 'Dependency installation failed' }
./scripts/verify.ps1 -RequireGuides -PackageOutputRoot ./dist/check
```

The verification script rebuilds the embedded desktop assets and runs local fixtures. The archives and checksums are in `dist/check/dist/`. For a cross-build upgrade test add `-PreviousZip` with a different portable ZIP and its original adjacent checksum file. Without it, the lifecycle test replaces the same build.

Keep the file list in `Get-SourceFiles` in `scripts/source-zip.ps1` in sync with tracked files. CI checks this list and the generated desktop assets. The source archive contains a single `webneon-local-agent/` directory. The generated `SOURCE_COMMIT` records the Git revision or `dev` for an uncommitted project. Verification rebuilds both Windows executables from the archive using the included frontend assets, then checks their hashes against the portable package. ZIP entries use fixed timestamps and ordinal ordering. Compare builds with matching toolchains.

## Release checks

On Windows with Explorer and WebView2, check the packaged background window, tray registration, single instance and shutdown. The browser check needs Python Playwright and its Chromium distribution. It temporarily reserves loopback port 17325 to prevent a fresh extension from connecting to another service. Run it only when that port is free. Both checks use disposable profiles and require the named checksum beside the ZIP.

```powershell
$zip = './dist/check/dist/webneon-local-agent-windows-amd64.zip'
python -B scripts/test_windows_desktop.py $zip
if ($LASTEXITCODE) { throw 'Desktop smoke test failed' }
python -B scripts/test_browser_offline.py $zip
if ($LASTEXITCODE) { throw 'Browser smoke test failed' }
```

The browser test loads the real extension and uses synthetic pages. Before publishing a draft, record the tested version, build IDs, ZIP digest and the results of these separate checks:

1. Extract the ZIP as a new standard Windows user with no existing installation or development tools. Follow the README through setup, show and restore the window from the tray, restart and check the selected profile again.
2. With explicit approval for a live test, use an isolated signed-in profile and synthetic files. Confirm the matching extension build. Submit one tool-free text task and one read-only review using an attachment and a separate workspace file. Save a unique key before each submission. Close the observing client during the review and retrieve the result with its original key. Verify the file evidence and operation count. Stop at login, quota, verification or uncertain outcomes. Do not resubmit.
3. Confirm all three archives and the manifest came from the same verified build. Keep private diagnostics and live receipts out of release assets. Publish only after reviewing the draft and any outstanding exceptions.

## Changes and evidence

- Keep CLI `v1` output and exit codes stable. Add offline examples for changes in parsing, receipts or failure handling.
- For a page layout change, add a minimal synthetic fixture under `extension/`. Test both supported languages and missing or delayed controls. Keep the original request ID when investigating uncertain submissions.
- For a tool change, follow the [tool example](examples/tools/CONTRIBUTING.md) and verify preview and execution permissions together.
- Check notices for bundled code, including files embedded inside dependencies. Keep the Windows resources aligned with `go.mod` tooling and the product version. Icon generation uses Pillow; Windows resource generation uses MinGW `windres`.

Include the observed behavior, expected behavior, relevant test results and any untested environments. Keep accounts, browser state, diagnostics and private paths out of patches. See [security reporting](SECURITY.md#records-and-reports) and the [architecture](docs/architecture.md).
