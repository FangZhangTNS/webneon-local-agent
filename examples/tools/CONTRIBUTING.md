# Adding a workspace tool

Use `read_many` as a working example. From the ZIP root, run:

```powershell
wla tools describe read_many --contract v1
wla tools validate --preset review --file examples/tools/review.json --contract v1
wla tools validate --preset review --file examples/tools/rejected.json --contract v1
wla tools call read --input-file examples/tools/read.json --contract v1
```

The valid batch reports two operations. The second batch returns `INVALID_BATCH` (exit 2) because `review` excludes `write`. Validation executes neither batch. The last command reads three lines without starting a service.

In a source checkout:

1. In `internal/shellbridge/catalog.go`, register a canonical name, an optional native name, permission, arguments, output and working example. `files!` means the field is required. The `read` permission also exposes the implementation to offline CLI callers.
2. Define typed arguments in `protocol.go`. Apply bounds and path checks to every array element in `tool_validation.go` before execution. In `workspace_tools.go`, use `Workspace.Resolve`, check cancellation and limit the encoded result. `readMany` splits the result budget across ranges and preserves input order.
3. Route the operation in `Runner.executeOp`. Keep the native adapter and CLI on the same implementation. List unsupported backends by omitting them from `backends`. Return a stable error code for invalid input and a continuation field for truncated output.
4. Add a valid example, a rejected batch with a valid first operation, and tests for cancellation, maximum size and continuation. Run `go test ./internal/shellbridge -run 'TestDirectoryExamplesAndBackendParity|TestBatchValidationBeforeAnyWrite'` and `./scripts/verify.ps1 -RequireGuides` in PowerShell. The parity test compares the serialized outputs of the CLI operation and both scripted backends.
