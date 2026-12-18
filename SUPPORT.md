# Troubleshooting WebNeon V0.1

Start with the first failing step. If there was a submission attempt, preserve the original request ID and use the recovery section first.

## Installation and version diagnostics

1. Extract the full Windows ZIP into a new directory. Open `Start WebNeon.cmd`. Check WebView2 if no window appears. `wla serve` starts a headless service; `DESKTOP_UNAVAILABLE` means it cannot display the guide. Check `wla ps` and `wla jobs list --status running`. Only when idle, quit that service with `wla quit` and launch the desktop.
2. Run `wla --contract v1 version` from the selected installation. Check `WLA_DESKTOP_EXE` and `WLA_EXTENSION_DIR` for overrides left from another installation. A running service may also come from an older package. Reopen the matching components together when idle.
3. `wla --contract v1 --non-interactive init` reports the next missing prerequisite. For `EXT_NOT_CONNECTED`, check `data.extensionDir`, the extension popup and the local port. If using authentication, paste the value locally under **Advanced > Bridge Token** and click **Save & Reconnect**.
4. Run `wla accounts profiles`. For the intended connected profile require `buildVerified=true` and a `buildId` matching `data.expectedExtensionBuildId` from step 2. Reload the matching extension when idle. A connected socket alone cannot establish readiness.
5. Use `wla --contract v1 accounts probe <id>`. A successful command can contain an individual probe failure. Check `data.results[].error` and stop on errors. Run `wla doctor --ready --preset review --account <id>` and verify both account and profile. Keep the same explicit ID for preview and submission. For multiple accounts, follow the [pinned example](docs/host-agent.md#first-delegation) throughout.

## Shell availability

`SHELL_UNAVAILABLE` means the running service cannot find a host shell. On Windows, make Git Bash, PowerShell 7 or Windows PowerShell available to the service account. After an environment change, restart the service when idle and run `wla doctor --ready --preset shell`. A preview checks only the calling process. Use `review` for file inspection when commands are unnecessary.

## Page changes

Check the extension popup's DOM contract status and the intended page language. A pending check has no verdict. For degraded or broken status, record the failed check names shown in the tooltip. For `NO_TEXTBOX`, `MODE_SWITCHER_MISSING` or `NOT_NEON_TASK_MODE`, verify that the normal web interface offers Neon task mode. Report persistent layout changes with the browser version, browser and page languages, build IDs, stage and error code. Stop on sign-in, human verification or quota errors.

## Recovery

Exit 4 ends the wait. Continue `wla --contract v1 jobs wait --request-id <key>` with the original key. For exit 6, an uncertain upload or send, or a lost response, inspect `jobs get --request-id <key>` and `jobs logs --request-id <key> --jsonl` locally. Never resubmit to check whether a request arrived. `jobs resume` starts another turn. See [recovery](docs/cli-contract.md#results-and-recovery).

For a public issue, use a synthetic example. Remove account and profile identifiers, private paths, URLs, prompts and file contents. Keep raw logs, screenshots, diagnostic bundles, backups, tokens and runtime files private. See [security reports](SECURITY.md#records-and-reports).
