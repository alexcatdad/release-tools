# Agent instructions

- Go only; standard library unless a dependency is clearly justified. Dev tools are pinned in `tools/go.mod` (`go tool -modfile=tools/go.mod task check`).
- Contracts in `internal/contract` are versioned. Changing a field's meaning needs a new schema version; update `docs/contracts.md` and `examples/` with every contract change.
- Releases are local and explicit. Never add code that is triggered by CI, waits on CI status, downloads CI artifacts or dispatches workflows. CI in this repo validates only.
- Tests use synthetic fixtures and isolated destinations only. Never publish real releases, push to a real tap or contact real workers from tests.
- Keep host names, account names, credential references and personal paths out of committed files; they belong in the local config.
