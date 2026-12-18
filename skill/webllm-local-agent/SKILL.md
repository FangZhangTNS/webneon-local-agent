---
name: webllm-local-agent
description: Use the local `wla` CLI (webLLM-local-agent) to delegate long-context analysis, web research, multimodal inspection, or local-shell coding tasks through a zero-CDP Chrome MV3 loopback bridge.
---

# webLLM-local-agent (`wla`)

`wla` bridges browser LLM web sessions with a local-shell runtime, persistent SQLite WAL history, manual account slot switching (default concurrency cap 4), and Recycle-Only deletion safety.

## Quick Commands

```powershell
# Check daemon/desktop, Chrome MV3 extension (17325), and account slot health
wla doctor

# Run a workspace task via local shell (SSH-Bridge)
wla ask --cwd "/path/to/repo" "Audit error handling in internal/server and run go test"

# Pure browser sandbox mode (no local shell execution)
wla ask --mode sandbox "Compare these two architecture proposals"

# Attach local files / screenshots
wla ask --file ./diagram.png "Review this architecture diagram"

# Continue or manage persistent named sessions
wla chat --actor reviewer --cwd "/path/to/repo" "Review the latest diff"
wla chat --list
wla chat --actor reviewer --history
wla chat --actor reviewer "/compact"
wla chat --actor reviewer --abort

# Continue most recent session or manage projects and branches
wla ask -c "Follow up on the previous step"
wla project add "/path/to/repo" --name myrepo
wla project use myrepo
wla sessions list
wla sessions fork reviewer reviewer-alt

# Plugins (tools/commands/hooks) and Markdown Prompt Templates
wla plugin list
wla plugin create mytool --project
wla plugin run-tool mytool_echo '{"hello":"world"}'
wla prompt list

# Headless bridge run (supports --async, --ephemeral, --read-only, --pack, --attach-tree, --provider, --out-report)
wla --json run --root "/path/to/repo" --ephemeral --read-only --attach-tree --pack "src/*.py" "Audit parser edge cases"

# Async long-running jobs & live worker observability
wla --json run --async --ephemeral --root "/path/to/repo" --out-report "/path/to/report.md" --stdin < prompt.md
wla ps
wla jobs list
wla jobs status <job-id>               # Lightweight step previews (--full for untruncated outputs)
wla jobs step <job-id> 0               # Full output of step #0
wla jobs logs --follow <job-id>        # Clean phase/step logs (--verbose includes poll diag)
wla jobs wait --logs <job-id>
wla jobs cancel <job-id>

# Manual account slot management (emails masked by default; pass --show-emails to unmask)
wla accounts list
wla accounts profiles
wla accounts scan
wla accounts probe --all
wla accounts switch <account-id>
wla accounts policy --skip-free true --max-concurrent 4

# Desktop / headless daemon lifecycle & HTTP API discovery
wla ensure      # Start background desktop/daemon if needed (distinguishes Started vs Already running)
wla open        # Launch or focus Windows Desktop app (wla-desktop.exe)
wla serve       # Run headless daemon (HTTP 127.0.0.1:7543, WS 127.0.0.1:17325)
wla api --list  # List common authenticated local HTTP API endpoints
wla quit        # Gracefully stop running instance
```

## Notes

- Prefer `--json` when parsing `wla` output programmatically.
- Global rules live in `~/.webllm/AGENTS.md`; project rules in `<repo>/AGENTS.md`.
- Local SQLite WAL DB and runtime state live in `~/.webllm-local-agent/`.
