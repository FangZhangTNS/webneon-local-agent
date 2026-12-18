# Changelog

## V0.1 Preview (unreleased)

- A local agent can delegate a bounded task to Neon in Chrome using the `wla` CLI and verify its output. The desktop guide connects the extension and checks the selected profile.
- CLI contract `v1` supports request IDs, asynchronous receipts, event cursors and artifact export. Uncertain operations require review.
- The Windows package includes the host skill, an English and Simplified Chinese interface, and offline integration examples.
- Worker manuals and fallback instructions keep delegation with the host. The default rules explain when GUI and CLI sessions load them.
- Restricted source bundles accept Windows short and long names for the same workspace. Protected paths and files outside the workspace remain excluded.
- Existing WLA data and configuration paths remain in use. See [upgrade and rollback](docs/cli-contract.md#upgrading-and-rolling-back).
