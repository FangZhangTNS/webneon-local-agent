# How a delegated task runs

The calling agent owns task scope and final verification. The recommended entry point is `wla run` with an explicit preset.

1. **Preview.** `cmd/wla` resolves inputs, estimates context and shows the tool list locally. The caller saves a request ID before submission.
2. **Admission.** The CLI contacts the local HTTP service in `internal/server`. The service checks policy, inputs, account and browser availability. Accepted jobs use a SQLite journal in `internal/state`.
3. **Browser.** `internal/extbridge` connects to the extension over loopback WebSocket. `extension/background.js` manages worker tabs. `dom_contracts.js` and `dom_adapter.js` locate controls and observe the page. The browser handles the web conversation.
4. **Local tools.** `internal/shellbridge` interprets directives, checks the task's tool set and local policy, and returns permitted results to the conversation. A configured native provider uses a separate transport. The [permissions guide](../SECURITY.md) covers the data involved.
5. **Observation.** The caller uses the original request ID to retrieve progress and results. A wait timeout leaves execution independent. After an interruption, inspect the receipt and actual workspace before deciding what remains unresolved. [Recovery contract](cli-contract.md#results-and-recovery)

`cmd/wla-desktop` hosts the service, tray and WebView2 interface built from `web/`. The headless `wla serve` command runs the service without a window. Keep host instructions in `host-skills/` separate from worker manuals in `skill/`.
