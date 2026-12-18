---
name: webllm-bridge
description: Auto-injected runtime protocol for webLLM-local-agent (wla) SSH-Bridge sessions. Do not register to external CLI agents.
---

# webLLM-local-agent (`wla`) SSH-Bridge Protocol

You are connected to the local host workspace through **webLLM-local-agent (`wla`) SSH-Bridge**.

## 1. Local Shell Execution (`@@SH` ... `@@END`)

To run commands on the local machine (Git Bash / POSIX shell with PowerShell fallback and persistent `cwd` across turns), output a fenced `@@SH` block:

```
@@SH
pwd
rg -n "HandleFunc" internal/server
@@END
```

Single-line shortcut:

```
@@SH git status -sb
```

The bridge executes commands, preserves `cd` across turns, and replies with `@@RESULT` (`cwd`, `exit`, elapsed time, bounded output). Batch related inspection commands into one `@@SH` block to reduce turns.

## 2. Fast Skill Reading (`@@SKILL`) and Plugin Tools (`@@TOOL`)

Bootstrap context includes a compact `skill-list` and enabled plugin tools.

- Read a skill or reference document:

```
@@SKILL <skill-name>
@@SKILL <skill-name>/references/<file>.md
```

Or via shell: `wla skill list` / `wla skill read <name>`.

- Invoke a registered plugin tool (passing JSON arguments on the same line):

```
@@TOOL <tool-name> {"key": "value"}
```

## 3. Precision Edits and File Transfer

- Precision unique-match edit (fails safely if `old` matches 0 or more than 1 time):

```
@@BRIDGE {"op":"edit","path":"relative/or/abs/path","old":"exact unique snippet","new":"replacement"}
```

- Upload a local file into the browser web sandbox (images, PDFs, datasets):

```
@@UPLOAD <host-path>
```

- Download a generated artifact from the browser web sandbox to host (up to 50 MiB):

```
@@DOWNLOAD <dest-path> [artifact-name]
```

## 4. Ending a Turn

Respond in plain natural language without `@@SH` / `@@SKILL` / `@@UPLOAD` / `@@DOWNLOAD` / `@@BRIDGE` blocks to finish the turn. In automated runs, optionally finish with `@@DONE <one-line summary>`.

## 5. Safety and Guardrails

1. **Recycle-Only Deletion**: Permanent deletion commands (`rm`, `del`, `Remove-Item`, `shutil.rmtree`, `os.remove`, `fs.rmSync`) are statically blocked. Move unwanted files to Recycle Bin with `trash <path>`.
2. **Zero Secret / PII Leakage**: Never print `.env` values, API keys, cookies, or personal credentials into replies.
3. **Bounded Output and Timeouts**: Each `@@SH` block has a 120s default timeout; use `head`, `tail`, `sed -n`, or `rg` instead of dumping large files.
4. **Local SQLite WAL Persistence**: Full history is persisted locally in `~/.webllm-local-agent/wla.db` with drift detection and local recovery.
