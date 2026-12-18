# WebNeon V0.1

**Give your local agent a second pair of hands.** WebNeon connects Neon in Chrome to your workspace through the `wla` CLI. [中文](README.zh-CN.md) · [Host agent instructions](docs/host-agent.md) · [CLI reference](docs/cli-contract.md)

**Preview for Windows x64.** Start with a small, shareable workspace. Check the selected account and Chrome profile before you send anything. [Permissions](SECURITY.md) · [Troubleshooting](SUPPORT.md)

The only recommended workflow is to use WebNeon as a **subagent**. Keep your main conversation in an established local agent. It chooses the task and permissions, calls `wla`, checks the result against the files and tests, and decides what to do next. Direct GUI chat is available but discouraged.

## What the bridge does

Suppose a build fails. Your local agent can delegate a review of the failing test and ask for the relevant file and line. If you authorize a shell task, Neon can request a test run. WebNeon runs the permitted command on your machine and returns the exit code and output to the same web conversation. Your local agent gets a job receipt and the final answer.

The Chrome extension interacts with a rendered page in the signed-in profile. The page sends the web requests. The local service handles tools and job state over loopback. WebNeon does not expose the web session as a reverse proxy or an OpenAI-compatible inference API. The browser workflow requires no separate API key.

**Why use the web version?** Some accounts have access to Neon on the web even when Antigravity is unavailable. In the maintainer's experience, the web allowance appeared separate and was ample for daily delegated work. Check access and current limits on your account. WebNeon grants no additional entitlement.

## First run from the portable ZIP (Windows, PowerShell 7)

Use Windows x64, WebView2, Chrome with access to Neon task mode, and a local agent that can run commands. Download `webneon-local-agent-windows-amd64.zip` and `SHA256SUMS.txt` together. The portable package already includes the host skill.

**Let your local agent set up WebNeon.** Give it the download directory and this request:

> Verify the WebNeon ZIP against its named SHA-256 entry and extract it into a new permanent folder. Open Bridge using the bundled CLI. Follow host-skills/webneon/references/setup.md to guide me through loading the extension, signing in and choosing an account. Register the complete webneon folder in your own skill directory without overwriting anything. Confirm discovery, check readiness and preview a read-only task. Stop before submitting.

**Desktop setup.** Verify and extract the full archive. Double-click `Start WebNeon.cmd` in its root. No PATH change is required.

1. In the intended Chrome profile, open `chrome://extensions`, enable Developer mode, click Load unpacked and use Copy Path to select the `extension` directory containing `manifest.json`. Leave it in place.
2. Sign in at `gemini.google.com` in that profile and confirm Neon task mode. Keep Chrome open. Select the profile, scan accounts, verify your account and select Set Active if needed. Free accounts are skipped by default. Look for **Ready for a read-only task**.
3. Copy the setup instructions into your local agent. After it lists `webneon` and returns a preview with `readOnly: true` and `context.agentsMd: false`, confirm the preview in Bridge. Copying and previewing send no task. Hosts without skills can use the [guide](docs/host-agent.md) directly.

### Language settings

Chrome and Gemini can use different languages. The extension popup follows Chrome's display language. The page adapter looks for English and Simplified Chinese controls on the page, even when Chrome uses the other language. After an upgrade, reload the matching extension at `chrome://extensions` when no job is running.

The desktop interface follows the WebView language on first use. Saved choices take precedence. Use **Lang** to switch, or **Config → General & Diagnostics → Language → Follow system** to reset. The CLI equivalent is `wla prefs --lang auto` (`en` and `zh` select a fixed language). For Chinese onboarding tips in `wla help`, `wla init` and `wla doctor --ready`, set `$env:WLA_LANG = 'zh'` in PowerShell. This leaves JSON, error codes and job data unchanged.

### Optional PowerShell 7 installation

From the download directory:

```powershell
$zip = 'webneon-local-agent-windows-amd64.zip'
$lines = @(Get-Content ./SHA256SUMS.txt | Where-Object { $_ -match '^[a-fA-F0-9]{64}  webneon-local-agent-windows-amd64\.zip$' })
if ($lines.Count -ne 1 -or (Get-FileHash $zip).Hash -ne $lines[0].Split(' ')[0]) { throw 'Checksum mismatch' }
if (Test-Path ./WebNeon) { throw 'Choose a new install directory' }
Expand-Archive $zip -DestinationPath ./WebNeon
Set-Location ./WebNeon
$env:PATH = "$PWD\bin;$env:PATH"
wla version
wla open
```

After loading the extension and signing in, use `wla accounts profiles`, `wla accounts scan --profile <profile-id>`, `wla accounts list`, `wla accounts probe <account-id>` and `wla doctor --ready --preset review --account <account-id>`. Substitute the actual IDs. `wla init` diagnoses the current state and exits nonzero during incomplete setup. `init --self-test` sends a real message.

This PATH change applies only to this shell and its children. Alternatively, give your host the absolute `bin/wla.exe` path. For [manual registration](docs/host-agent.md#install-the-host-skill), copy the complete `host-skills/webneon` folder including `references/`. Keep the worker's `skills/` separate.

### First real delegation

In a workspace containing only shareable files, try this request:

> Delegate a read-only review of README.md to WebNeon through the wla CLI. Ask for missing setup steps with line references. Check each finding against the repository and report only verified issues. Do not edit files.

The host can preview this task without contacting the service:

```powershell
wla --contract v1 --non-interactive run --dry-run --preset review --root . 'Read README.md and list missing setup steps with line references.'
```

## Host interface

By default, the CLI takes task instructions from the host and skips automatic `AGENTS.md` injection. Skills and tools follow the existing mode and preset. Add `--with-agents` to include local rules at startup. Normal GUI chats load rules by default.

```powershell
wla run --dry-run --preset shell 'Inspect the test failure.'
wla run --dry-run --preset shell --with-agents 'Inspect the test failure.'
```

Inspect `context.agentsMd` in the preview. The flag does not remove history from existing conversations. Use a new session to switch modes. See [rule selection](docs/cli-contract.md#rule-selection). `context.skillIndex` reports included and omitted skills. The default worker index budget is 2,048 estimated tokens; set `WLA_SKILL_INDEX_BUDGET=0` for the full index. See [context preview](docs/cli-contract.md#context-preview-and-skill-budget).

| Preset | Delegated access |
|---|---|
| `ask` | No local tools |
| `review` | Read workspace files, no shell |
| `edit` | Read and edit workspace files, no shell |
| `shell` | Run real commands and edit files, subject to local policy |

Use `run --preset ask` for a tool-free question. The legacy `wla ask` command opens a chat with different permissions. `wla subagent spawn` is an internal delegation feature. The host integration uses `wla run`.

Save the request ID before submitting. On a wait timeout, wait again with that ID. On an uncertain outcome, stop and inspect the original job. [PowerShell](examples/review.ps1), [Python](examples/review.py) and [Node](examples/review.mjs) examples accept the saved ID for observation only. Without an ID they send a new task. Set `WLA_EXAMPLE_ACCOUNT` to the verified account ID before running an example; otherwise it uses the account returned by readiness.

## Limits and data handling

- Check `buildVerified=true` on the connected profile. Stop on per-account probe errors. Pin the chosen account on every check, preview and submission. See [troubleshooting](SUPPORT.md).
- The default approval policy is `auto`. The extension blocks Gemini notifications by default in the profile where it is loaded. Review [permissions and data handling](SECURITY.md) before delegating.
- Prompts, attachments, file contents and command output can reach the web service. Limit the workspace to material you can share. Shell commands run with your local privileges. Path checks do not isolate processes. Review changes independently.
- Browser automation remains subject to the service's terms, access checks and rate limits. The maintainer observed no account restriction during more than a week of use. This single experience cannot establish the likelihood of future restrictions. Stop on sign-in, verification or quota errors.
- The desktop service uses loopback HTTP and WebSocket ports `7543` and `17325` by default. Keep them local. The bridge uses separate Chrome windows and may briefly render a page at a screen edge. Page changes can interrupt a job.
- Use the binaries and extension from one ZIP. Stop an older service when idle and disable its extension before switching. The `wla` command, `WLA_*` variables, `~/.webllm-local-agent/` data, `~/.webllm/` rules and legacy wire identifiers remain compatible. Keep the original receipts. [Upgrade and rollback](docs/cli-contract.md#upgrading-and-rolling-back)

## Build and license

From a source checkout on Windows x64, use Go as specified by `go.mod`, Git, PowerShell 7, Python 3.11 and Node.js 22.12 or newer:

```powershell
npm ci --prefix web --no-audit --no-fund
if ($LASTEXITCODE) { throw 'Dependency installation failed' }
./scripts/verify.ps1 -RequireGuides -PackageOutputRoot .
```

The Windows, host skill and source archives share `dist/SHA256SUMS.txt`. Windows icon and version resources are included. After changing the release version or icon, regenerate them with `./scripts/windows-resources.ps1` using MinGW `windres`.

Independent project, unaffiliated with Google. [MIT license](LICENSE) · [Third-party notices](THIRD-PARTY-NOTICES.txt) · [Release notes](RELEASE.md)
