# Planning, inputs and permissions

## Plan and verify

Keep the main conversation local. Give each worker one question, approved files, forbidden actions, a time budget and a stopping condition. Include only the context needed to answer it. For example: "Compare the retry rules in spec.pdf with client.go. Cite page and line numbers for each difference. Do not edit or run commands. Stop after checking submission and cancellation."

Run dependent steps in order. Parallelize independent tasks up to available dynamic pool capacity (`healthy eligible Pro accounts × maxConcurrentPerAccount`, default 4 per account; for example 8 Pro accounts provide 32 concurrent slots). Single-account concurrency up to `maxConcurrentPerAccount` is allowed by default; pass `--serial-account` only when serializing runs on one account. Under `least_busy`, independent runs spread across online Pro accounts first and silently wake offline verified Pro profiles on demand (or pre-warm them via `wla accounts wake --all-pro`). Check each task separately and save a distinct request ID before each submission. Never split an uncertain request into replacement jobs. Serialize changes in a shared checkout.

Check each citation against the original file or image. For changes, review the diff and run authorized tests locally. Resolve conflicting results against the source and report any gaps with the relevant request IDs.

## Choose the preset

Use `run --preset ask` for supplied material that needs no local tools. The separate `wla ask` command has different permissions. Never delegate from a worker.

Use `review` for read-only inspection, `edit` for authorized workspace edits without a shell, and `shell` only with explicit command authorization. Add `--restrict-root` for shell work and prefer an isolated checkout. Path checks do not isolate processes. State the exact question, allowed files, forbidden changes, required evidence and stopping condition.

Replace `review` with the chosen preset in both the readiness command and `$scope` in SKILL.md. For shell tasks check `doctor --ready --preset shell --account <id>` on the selected account. Stop on `SHELL_UNAVAILABLE`. The preview's `localShellDetected` describes only the caller's environment.

CLI jobs skip automatic `AGENTS.md` rules. Add `--with-agents` only for rules that are needed and safe to share. Never combine it with `--clean` or `--no-bootstrap`. Use a fresh task to change modes; old conversations retain prior context. Isolated presets do not gain extra tools from rules.

Use argument arrays. Add one `--file` per attachment to the same scope before preview and submission. Paths for `--file` and `--prompt-file` resolve from the calling directory; `--pack` resolves from `--root`. Prefer absolute paths. For long prompts replace `-- $task` with `--prompt-file <path>` or `--stdin` in both calls. Check attachment names and sizes, and send only approved inputs. Do not interpolate returned text into shell commands.
