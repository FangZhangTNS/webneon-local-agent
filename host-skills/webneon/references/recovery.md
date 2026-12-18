# Observe a saved request

Restore the original request ID, executable path and environment. Use `--contract v1 --non-interactive` before each command. If only the job ID is known, replace `--request-id <key>` with the positional job ID. Never recreate a request to look up its outcome. `jobs resume` starts a new turn.

| Condition | Action |
|---|---|
| Interrupted or missing receipt | `jobs get --request-id <key>`; inspect `data.status` even on exit 0. |
| Queued or running | `jobs wait --request-id <key> --wait-timeout 2m`. Exit 4 stops observation only. Repeat within the original budget. |
| Exit 6, `SUBMIT_UNKNOWN`, `UPLOAD_UNKNOWN`, lost acknowledgment | Observe only. Never repeat a send, upload or tool action. Report unresolved effects. |
| Other errors | Check `error.code`, `error.stage`, `error.nextAction` and partial results. A failed task may have changed files. |

For diagnostics, use `jobs logs --request-id <key> --since 0 --jsonl`, then resume from the last processed `seq`. Stream errors go to stderr. A missing job or closed stream does not prove rejection. Filter locally; return only relevant diagnostics.

Read `data.result.summary` or `data.result.lastReply`. When needed, list `jobs artifacts --request-id <key>` and export a listed item with `--export summary.txt --out <new-path>` before service restart. Temporary results may expire. Recheck the actual workspace before reporting success.
