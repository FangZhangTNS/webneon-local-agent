# Inputs and permissions

Use `run --preset ask` for supplied text only. The separate `wla ask` command has different permissions. Avoid recursive delegation, including `subagent spawn` from a worker.

Use `review` for read-only inspection, `edit` for authorized workspace edits without a shell, and `shell` only with explicit command authorization. Add `--restrict-root` for shell work and prefer an isolated checkout. Path checks do not isolate processes. State the exact question, allowed files, forbidden changes, required evidence and stopping condition.

For shell tasks check `doctor --ready --preset shell --account <id>` on the selected account. Stop on `SHELL_UNAVAILABLE`. The preview's `localShellDetected` describes only the caller's environment.

CLI jobs skip automatic `AGENTS.md` rules. Add `--with-agents` only for rules that are needed and safe to share. Never combine it with `--clean` or `--no-bootstrap`. Use a fresh task to change modes; old conversations retain prior context. Isolated presets do not gain extra tools from rules.

Use argument arrays. Add one `--file` per attachment to the same scope before preview and submission. Paths for `--file` and `--prompt-file` resolve from the calling directory; `--pack` resolves from `--root`. Prefer absolute paths. For long prompts replace `-- $task` with `--prompt-file <path>` or `--stdin` in both calls. Check attachment names and sizes, and send only approved inputs. Do not interpolate returned text into shell commands.
