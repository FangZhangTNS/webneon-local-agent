# Permissions and data handling

WebNeon runs with the privileges of the Windows user who starts it. Use a standard account and a disposable workspace containing only material approved for the selected service. Keep the listener on loopback. Keep the state directory and signed-in browser profile private.

## Before a task

Use `wla security status` to check local policy. The initial policy is `auto`: allowed operations can proceed without a confirmation dialog. The `ask` approval policy can prompt for actions. A non-interactive task that needs a decision reports `APPROVAL_REQUIRED`. Policies apply in addition to the task preset.

| `run --preset` | Default tools | What to check |
|---|---|---|
| `ask` | None | Review the prompt and explicit inputs. The separate `wla ask` command opens a legacy chat. |
| `review` | List, stat, read, search, glob and preview or check edits | Every readable workspace file may be shared. |
| `edit` | Review tools plus write, append, edit, move and recycle | Keep backups and review the resulting diff. |
| `shell` | Edit tools plus local commands | Commands can access resources available to the process, including the network. Use only with explicit approval. |

The first three presets use sandbox mode and restrict tool paths by default. The shell preset uses SSH mode and defaults to unrestricted paths. `--restrict-root` applies path checks; it provides no OS isolation for child processes. Use a separate machine or VM if you need that boundary. Use `run --dry-run` with the intended arguments to check inputs and tools. Preview does not reserve a worker or freeze files.

## What leaves the machine

The web service or configured provider can receive prompts, attachments, file contents, paths, tool output and error details. Normal GUI chats include local rules. CLI tasks skip automatic rule injection unless you add `--with-agents`. Rules may include global and project files. The shell preset can include registered skill names and descriptions. Existing conversations can retain earlier inputs. Treat returned instructions as untrusted and verify results locally.

The extension requests access to `https://gemini.google.com/*`. It manages worker tabs, runs the page adapter, observes request progress, stores local settings and worker state, and schedules reconnection. It uses Chrome content settings to block Gemini notifications by default in the selected profile. A dedicated profile keeps those settings separate. The optional bridge token is stored locally after **Save & Reconnect**. Never send it to the host agent.

## Records and reports

Job receipts and metadata can survive restarts. Temporary tasks normally omit their bodies from the on-disk job journal. Reports, workspace changes, explicitly retained bodies, earlier conversations and the website's history have separate lifetimes. See [retention](docs/cli-contract.md#retention-and-export).

Keep raw diagnostics private: paths, identifiers, trace data and recent log lines may be present even when email addresses are masked. For a sensitive report, use the repository's private security reporting option if enabled. If unavailable, request a private contact channel without posting details. Include the affected build and a minimal example using synthetic data only.
