# WebNeon V0.1

WebNeon lets a local agent delegate a task to Neon in Chrome. The browser renders and sends the conversation. A local bridge runs permitted workspace tools and returns their output to Neon. The host agent receives the result through `wla` and checks it against the workspace.

**The only recommended workflow is CLI delegation from an established local agent.** Keep the main thread and final review there. The desktop interface supports setup and diagnostics. Direct chat remains available but is discouraged.

## Windows x64 preview

The release assets are `webneon-local-agent-windows-amd64.zip`, `webneon-skill.zip`, `webneon-local-agent-v0.1-source.zip` and `SHA256SUMS.txt`. The portable package includes the host skill. The source package is for rebuilding. Check each downloaded asset against its own named entry.

CLI tasks skip local `AGENTS.md` rules by default. Add `--with-agents` for full rule injection. This choice leaves skills and tool permissions unchanged. Normal GUI chats continue to load local rules.

1. Download `webneon-local-agent-windows-amd64.zip` and `SHA256SUMS.txt`. Verify the SHA-256 digest before extracting.
2. Double-click `Start WebNeon.cmd`. Use Bridge to connect Chrome, verify an account and copy the setup instructions to your local agent. Use the CLI, service and extension from the same archive.
3. Register `host-skills/webneon` with your local agent. The same manual is available separately in `webneon-skill.zip`. See `docs/host-agent.md` for setup and a preview that sends no message.
4. Start with a read-only review. Pin the verified account through readiness, preview and submission. Save the request ID before sending. If the outcome is uncertain, inspect the same job without resubmitting.

The page adapter depends on the current web interface. A connected extension alone does not guarantee task readiness. Check the profile build and the selected account. Shell tasks require an available host shell. See `SUPPORT.md` for recovery and `SECURITY.md` for data handling.

This first public version uses `0.1.0` in machine-readable metadata and `v1` for the CLI contract. Existing development installations share the state directory. Quit the previous service when idle, keep its receipts and disable the previous extension before switching. The web service can receive files and tool output. Access, quotas and service terms apply to each account. WebNeon is an independent project.
