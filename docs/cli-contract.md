# WebNeon CLI contract v1

Use this interface from a local agent that owns the main thread. Start with the [host integration guide](host-agent.md). `v1` identifies the JSON schema. The product release has its own version.

Use the CLI, desktop service and extension from the same ZIP. `wla --contract v1 version` prints `data.buildId` and `data.expectedExtensionBuildId`. Compare the latter with the connected profile's `buildId` in `wla accounts profiles` and require `buildVerified=true`. The CLI contract (`v1`), Bridge directives and extension version have separate compatibility boundaries. Use `wla help`, `wla run --help` and `wla jobs help` locally.

## Delegating a review

Follow the [portable setup](../README.md#first-run-from-the-portable-zip-windows-powershell-7) first. PowerShell 7 examples below assume `bin` is on PATH and the current directory contains a README. `ensure` starts the service. `init` reports the next missing prerequisite. `doctor --ready --preset review` checks current admission without reserving capacity. Ordinary `doctor` can succeed while reporting an offline service.

```powershell
$account = Read-Host 'Verified account ID'
if ([string]::IsNullOrWhiteSpace($account)) { throw 'Select an account first' }
$scope = @('--preset','review','--account',$account)
wla --contract v1 --non-interactive doctor --ready @scope
wla --contract v1 --non-interactive run --dry-run --async @scope --budget 20m -- 'Summarize README.md'
$key = [guid]::NewGuid().ToString()
$key
wla --contract v1 --non-interactive run @scope --budget 20m --async --request-id $key 'Summarize README.md'
wla --contract v1 --non-interactive jobs get --request-id $key
wla --contract v1 --non-interactive jobs wait --request-id $key --wait-timeout 2m
wla --contract v1 --non-interactive jobs logs --request-id $key --since 0 --jsonl
wla --contract v1 --non-interactive jobs artifacts --request-id $key
wla --contract v1 --non-interactive jobs artifacts --request-id $key --export summary.txt --out answer.txt
```

These are separate host operations. Check the exit status and `ok` before advancing. Preview reports effective flags, paths, prompt and input hashes, tools and unverified dependencies. It makes no service calls. The asynchronous receipt identifies the job in `data.id`. A synchronous tracked run waits for the same job and returns a snapshot. Save the key before submitting; the CLI also writes a local receipt under `receipts/` in the state directory before contacting the service. This records an attempt. Check acceptance with `jobs get`.

The three review examples print the key on stderr before submitting and the answer on stdout when complete. Choose one: [PowerShell](../examples/review.ps1), [Python 3.11](../examples/review.py), or [Node 22](../examples/review.mjs). Run `pwsh -File examples/review.ps1`, `python examples/review.py` or `node examples/review.mjs`. Supply the printed key as the first argument to the **script** to observe only. Set `WLA_EXE` to select a specific executable. Each script preserves CLI exit codes.

Before starting a new example, set `WLA_EXAMPLE_ACCOUNT` to pin a verified account. Otherwise the examples use the account returned by readiness. Each script checks readiness before a new submission. Passing a saved key to a review example skips readiness and submission entirely. The environment variable applies to these examples only.

For `run --preset shell`, `data.localShellDetected` in a preview describes the CLI environment. Its `tools` list describes the requested capabilities. Use `doctor --ready --preset shell` to check the running service. If no host shell is available, a new task requiring one fails with `SHELL_UNAVAILABLE` before admission (exit 3). A previously accepted receipt remains observable. If the shell disappears after admission, inspect the failed job. Legacy conversations keep their previous fallback behavior.

## Rule selection

`wla run`, `wla chat`, `wla ask` and `wla subagent spawn` skip automatic rule injection by default. `--with-agents` opts into the regular rule hierarchy: global `AGENTS.md` (or its legacy fallback), conference and per-agent rules where applicable, and project `AGENTS.md` / `AGENTS.local.md`. Review these files before sending them to a web service. An explicit attachment or tool read can still transmit file contents.

The default SSH bootstrap retains its bridge manual, skill index, plugins and MCP information. The `ask`, `review` and `edit` presets keep their isolated tool sets. With `--with-agents` they load rules only, without enabling the shell bootstrap. Explicit `--clean` and `--no-bootstrap` conflict with `--with-agents`. `run --dry-run` reports the chosen policy in `context.agentsMd`; `context.bootstrap` describes the usual runtime preamble. Preview reads applicable local files to estimate size and does not print their bodies.

New standard GUI chats load local rules by default. A continuing web conversation can retain previously sent rules. Use a fresh preset task or `chat --new` to change modes. `jobs resume` inherits the original selection. A changed selection conflicts with the same request ID. Pair the CLI and service from one package: older services without `agentRulesOption` are rejected before submission.

## Context preview and skill budget

Set `WLA_SKILL_INDEX_BUDGET` before launching the service and in the shell used for preview. The default is 2,048 estimated tokens for skill names and descriptions. Use `0` for the full index. Invalid values use the default. The renderer skips whole entries that do not fit. Fixed instructions, built-in manuals and rules are separate. This setting does not limit the host agent's own skill catalog. With existing skill access, use `@@SKILL :list` or `read_skill` with `name=":list"` and follow the returned cursor. Shell users can also use `wla skill list` and `wla skill read <name>`.

```powershell
$env:WLA_SKILL_INDEX_BUDGET = '1024'
$plan = wla --contract v1 run --dry-run --preset shell 'Inspect README.md' | ConvertFrom-Json
$plan.data.context
$plan.data.context.skillIndex
```

`estimateSource: local` uses the CLI environment, which may differ from that of a running service. `scope` identifies the prompt path. `estimatedTokens` combines `promptTokens` and `injectedTokens`; `agentsMdTokens` is part of injection. `skillIndex` reports `enabled`, `budgetTokens`, `estimatedTokens`, `total`, `included` and `omitted`. See `excludes` for costs outside the estimate, including attachments, history, plugins and MCP. The preview does not execute plugins or submit a job.

## Migration

An unverified account appears as `unverified` and does not count toward healthy or active totals. Account and diagnostic commands mask email addresses by default, including nested snapshots. Keep raw inventories local. `accounts export` produces masked output; for a private restorable backup, use `wla accounts export --show-emails` and protect the output. Import accepts a plain backup or a successful v1 envelope containing `data.accounts`. It rejects missing account arrays, failed envelopes and masked email addresses.

`wla ext auth show` and status checks return a masked preview. In Bridge, use **Copy once** within 60 seconds, then paste it into the extension's Advanced settings and click **Save & Reconnect**. Plain **Reconnect** ignores unsaved edits. Keep the value out of task prompts and diagnostic logs.

| Existing caller | v1 equivalent or change |
|---|---|
| `--json` | Keep for existing consumers. Opt in with `--contract v1` and read `data` on success. Test the two parsers against saved responses, never two live submissions. |
| `ask`, `chat` | Legacy named conversations. Use `run --preset ask` for a single answer with no local tools. |
| `run --read-only` | Use `--preset review` for workspace inspection without a shell. `edit` adds workspace changes. `shell` explicitly adds host commands. Workspace path checks are not OS process isolation. |
| `run --async` | Supply a unique `--request-id` per logical task. Keep the original inputs and budget. Use `jobs get`, `wait`, `logs` and `artifacts` with that key or a job ID. |
| `jobs logs --follow` | For programs add `--jsonl`. The event sequence and the legacy log sequence use different cursors. |
| `jobs resume` | Starts a new turn. In v1 pass a new `--prompt` and the parent job ID. Requires retained conversation and account evidence, original deadline and an unambiguous prior outcome. Use `wait` to reconnect. |

`run` accepts one UTF-8 prompt source: arguments, `--stdin` or `--prompt-file`. Use `--` before literal flags such as `--json`. Paths for `--file`, `--prompt-file`, `--out-report` and `--result-schema` resolve from the calling directory. Tool paths and `--pack` patterns resolve from `--root`. `--non-interactive` requires an already running service for online calls. If a tool needs a decision, the job reports `APPROVAL_REQUIRED` without opening a dialog.

`--budget 20m` includes admission and queue time. Alternatively set `--deadline-unix-ms` to an absolute UTC cutoff. `--wait-slot` limits queueing; `--step-timeout` limits a tool invocation. Both use whole seconds, with optional units. `--wait-timeout 30s` limits only observation. `run --timeout` remains an HTTP timeout in seconds. `--result-schema json` or a local JSON Schema subset checks a synchronous final reply; supported keywords are `type`, `properties`, `required`, `additionalProperties`, `items`, `enum` and `const`.

### Named conversations and projects

For `ask` and `chat`, `--cwd` resolves from the calling directory. `--project` accepts a registered ID or display name. An ID takes precedence over another project's name. Use IDs when names are ambiguous. Newly created IDs exclude `default` and `none`, which clear the active project. A fresh conversation inherits the project's default mode unless `--mode` is explicit. Existing conversations keep their configured mode.

Without an explicit actor, `-c` selects the most recently updated conversation in the selected project, ignoring pin and running order. With no active or explicit project it searches all rooms. An empty selection returns `SESSION_NOT_FOUND`, including for history and abort. Restoring an archive with conflicting active history returns `ARCHIVE_RESTORE_CONFLICT`; archive the current conversation before restoring. A failed snapshot stops compaction.

`skill roots add` saves an absolute path. Earlier relative mounts may need to be removed and added again from their original working directory. A skill name and its references resolve within the same selected directory. The `shell` preset uses the task tool catalog and a compact skill index. The host can inspect `wla skill list` and `wla skill read <name>` and supply approved excerpts. Workers should request missing instructions from the host. The preset does not grant dedicated skill, plugin, delegation or MCP operations.

## Results and recovery

New preset tasks reject explicit `--slot`, steering and existing conversation URLs. Resume through `jobs resume` with a verified parent receipt. If a probe detects a changed browser identity, restore the original sign-in and recheck the account before dispatch. A mismatched extension build cannot take a job. Changing workspace roots starts a new shell; the working directory can persist between turns within the same root.

For tracked runs, the CLI fingerprints the input files at submission. The service checks their contents again before upload or conversion. A changed input fails with `ATTACHMENT_CHANGED`. An earlier attachment in the batch may have been uploaded already. Inspect the original job before taking further action. A separate dry run does not freeze files for a later invocation. `--pack` is inline and counts toward the 4 MiB JSON request limit. The service needs FFmpeg on its PATH for audio conversion. Temporary conversion files are cleaned up on normal completion, errors and cancellation; a forced process exit can leave temporary files behind.

Native providers accept PNG, JPEG, GIF and WebP up to 10 MiB each and UTF-8 text up to 256 KiB in total, including the generated `--pack` Markdown. Unsupported attachments, unreadable files and over-limit batches fail before the provider call. The CLI also checks these limits during preview. Browser uploads use separate limits.

`jobs resume --async=false` starts one new job asynchronously and waits for that job locally. This prevents a client timeout from canceling the server turn. A relative `--out-report` override resolves against the caller's directory. For a lost acknowledgment, inspect the job list and match `resumedFrom` before observing the new ID. Never submit another resume to recover a missing response.

For `read` and each `read_many` range, resume with `startLine=nextLine` and `offset=nextOffset` (default 0). The offset counts UTF-8 bytes within that line. A partial line continues on the same line. `endLine: 0` means the range contained no lines. Lists, searches and globs use `offset=nextOffset` in records. A `RESULT_TRUNCATED` read without a usable cursor needs a separate, smaller read at its original position. Do not repeat other operations in the batch. Numeric `enum` and `const` constraints compare JSON numbers by exact value, including inside objects and arrays.

Each single-result command writes one UTF-8 JSON document: `{"schemaVersion":"v1","ok":true,"data":{},"error":null}`. On error, `ok` is false, `data` may be null or include the snapshot, and `error` contains `code`, `message`, `stage`, `retryScope` and `nextAction`. Optional snapshot fields may be absent. `get` can read a failed job successfully. `wait` reports that job as a failure. `cancelRequested` acknowledges a request; check terminal `status` and `cleanupStatus` before assuming cleanup succeeded.

| Exit | Action |
|---|---|
| 0 | Command succeeded. Inspect `data.status` for job state. |
| 1 | Inspect `error.code`, including unavailable results and export failures. |
| 2 | Correct the input. A changed attachment or budget conflicts with an existing key. |
| 3 | Check `doctor --ready`, the extension, account or local policy. |
| 4 | Observation timed out. Continue `jobs wait` with the same key. |
| 5 | Job failed, reached its deadline, was canceled or returned invalid business output. Inspect the snapshot. |
| 6 | Outcome requires review. Observe only. Never replay a send, upload or tool with an uncertain receipt. |

JSONL stdout contains only events with `jobId`, `seq`, `type`, `time`, `data`. Save each processed `seq`, then pass it to `--since`. Errors go to stderr as a separate v1 document. `EVENT_GAP` includes `data.earliestSeq`: reconcile with `jobs get` before choosing a new cursor. A closed stream alone says nothing about completion.

`JOB_NOT_FOUND` means no matching record is visible; an in-flight submission can still arrive. `JOB_EXPIRED` means the result expired but the key remains reserved. `JOB_STATE_UNKNOWN` includes interrupted jobs and older receipts without a terminal snapshot. Inspect the last confirmed action. The service does not automatically replay interrupted operations. `opsExecuted` counts started tools; a rejected batch or `done` adds zero. A batch can have completed, failed, unknown and unstarted steps. Earlier effects are not rolled back on a later failure.

Browser upload names must be distinct after audio conversion and including the generated `wla-pack.md`. A collision is rejected before upload. Native providers signal `PROVIDER_OUTPUT_TRUNCATED` when a reply reaches an output limit. Inspect the partial `result.lastReply` before deciding whether to request more work. Resume requires the original account, profile, slot and conversation to agree. The client checks service capabilities before submitting a new turn.

### Retention and export

Set environment variables before starting the service. `WLA_JOB_RETENTION` defaults to `168h` after completion (`0` disables expiry). Presets use temporary sessions. The managed web turn skips the persistent conversation transcript for ephemeral jobs. By default the job journal omits their prompt, reply, report and step bodies on disk. Export while the job remains in memory or opt in with `WLA_JOB_RETAIN_EPHEMERAL=true`. After eviction or restart, `resultOmitted` and `RESULT_NOT_RETAINED` distinguish missing bodies from failures. These settings do not govern separately saved files, existing records or the web service's history.

`jobs artifacts` returns names, sources, byte counts and SHA-256 digests. Export to a new file. `summary.txt`, `reply.txt`, `report.md` and `step-N.txt` use retained outputs. `web-N.bin` identifies a workspace download; export verifies the file against its original digest. `--out-report` can produce a partial report on failure. A failed report write leaves the retained report available for export. Host submissions and scores remain the host's responsibility.

### Upgrading and rolling back

Check `WLA_DESKTOP_EXE` and `WLA_EXTENSION_DIR` before starting the replacement. Valid overrides take priority over bundled components. Check the host's CLI path and `WLA_EXE` for the example clients too. See [version diagnostics](../SUPPORT.md).

Check `wla ps` and `wla jobs list --status running`, then quit the service. Keep the old ZIP, state and receipts. Extract the replacement into a separate directory, start its service and load the matching extension. The first migration of a populated SQLite database creates a `wla.db.before-bridge-jobs-*.bak` backup including committed WAL pages. On rollback, stop the new service and restore the previous binaries and extension together. Keep current receipts; replacing the database with an earlier copy can lose accepted keys. Treat unrecognized jobs as requiring review.

Source checkout verification: `./scripts/verify.ps1 -RequireGuides -PackageOutputRoot .\dist\candidate -PreviousZip <previous-zip>` expects the old `SHA256SUMS.txt` beside its archive. Without `-PreviousZip` this checks same-build replacement. [Tool contribution example](../examples/tools/CONTRIBUTING.md).
