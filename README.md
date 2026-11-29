# release-tools

`reltool` is a Go CLI that each application's Taskfile ([Go Task](https://taskfile.dev)) invokes to release software. Applications own their build, test and package recipes as Taskfile tasks; reltool owns the release mechanics: version allocation, state, signing, publication and the Homebrew tap update.

## Rules

- Releases start only from an explicit local invocation on the coordinator. GitHub Actions validates this repository and nothing else: no CI job builds, publishes, dispatches or updates the tap. reltool never waits on or reads CI status.
- Tap writes use local `gh`/git authentication (git push). There is no GitHub App.
- Workers are optional SSH build machines. A release must be able to complete using only the coordinator when targets allow it. A target's `runs` is `local`, `any` or `worker`. The coordinator always initiates connections. Workers never allocate versions, sign or publish. Manifests say only `coordinator` or `worker`; worker names stay in private logs.
- Versions are CalVer `YYYY.MM.DD.N` (UTC date with zero-padded month and day, per-app counter from 1 that resets each UTC day); tags are `vYYYY.MM.DD.N`, e.g. `v2026.11.05.1`, `v2026.11.05.2`, `v2026.11.06.1`. Retries keep the reserved version. Versions compare numerically per component (leading zeros ignored), so `1.12.3 < 2026.9.17.5 < 2026.10.3 < 2026.11.05.1`. Versions reserved by v0.2.x (`YYYY.M.N`) stay readable and every new version sorts above them.
- Publication goes to the app's release host: GitHub (default, via the local `gh` CLI) or a Forgejo instance (`host` in `release.json`, REST API with a local token). reltool creates a draft release, uploads all assets, verifies them by SHA-256 and publishes. It never changes assets after publishing; on GitHub, immutable releases also enforce this. Then the tap update is applied and pushed.
- State lives outside checkouts, in `$XDG_STATE_HOME/release-tools/<app>/` (`ledger.json`, `runs/<version>/manifest.json`, artifacts, logs). Machine-specific config is `$XDG_CONFIG_HOME/release-tools/config.json` and references secrets by name only.
- Consumers pin a tagged reltool version (e.g. `v0.1.0`), never a floating branch.

## Task entry points

See the [consumer guide](docs/consumer.md) for the Taskfile snippet, app-owned task contract, environment, errors and state layout. Implemented: `release:check`, `release:prepare`, `release`, `release:resume`, `release:abandon` and, for apps with a deploy target, `deploy`.

| Task | Behaviour |
|---|---|
| `check` | App checks. |
| `release:check` | Read-only; allocates no version. |
| `release:prepare` | Builds, signs and notarizes; no publication, no tap. |
| `release` | Full release. |
| `release:resume` | Resume a reserved run. |
| `deploy` | Only with an explicit deploy target; local only. |

Build tasks receive the reserved version as environment variables (`RELEASE_VERSION`, `MACOS_SHORT_VERSION`, `MACOS_BUNDLE_VERSION`, `RPM_VERSION`, and others). `RELEASE_VERSION` and `RELEASE_TAG` carry the full four-part version; Apple bundle versions are limited to three integers and get `YYYY.MMDD.N` (e.g. `2026.1105.1`); see [contracts](docs/contracts.md#build-environment).

## Status

Done:

- M0 bootstrap
- M1 contracts (`app/v1`, `local/v1`, `ledger/v1`, `manifest/v1`, `tap-update/v1`) with `reltool config validate` and `reltool manifest validate`
- M2 CalVer allocator and migration floors, native build identifiers, ledger with `flock` locking and atomic writes, `reltool version next` and `reltool version encode`
- M3 read-only preflight, version reservation, app checks and builds from an isolated checkout of the selected commit, resumable steps, owned cleanup, pinned installer and consumer Taskfile interface
- M4/M5 draft release with SHA-256 verification, publish, reconciliation of uncertain remote outcomes, resume, tap update through the tap's updater with local git push
- M6 macOS signing (identity passed to signed builds), signature verification, resumable notarization and stapling
- M7 optional SSH workers: preflight placement and reachability, opt-in `--workers` for `runs: any`, bundle-pinned remote builds with tree and transfer hash verification, per-worker `max_jobs`, owned remote cleanup
- M8 retention (`reltool state prune`), backup verification (`reltool state verify`), `reltool deploy`, operations guide

## Development

Task is pinned in `tools/go.mod`; no global install is needed.

```sh
go tool -modfile=tools/go.mod task check              # fmt, vet, race tests
go tool -modfile=tools/go.mod task build              # bin/reltool
go tool -modfile=tools/go.mod task validate-examples  # validate examples/
go tool -modfile=tools/go.mod task integration        # consumer Taskfile lifecycle with real Task
```

## Documentation

- [Consumer guide](docs/consumer.md): adopting release-tools in an app Taskfile.
- [Operations](docs/operations.md): retention, backup and recovery, moving the coordinator, deployment.
- [Contracts](docs/contracts.md): field-level reference for every schema and the manifest state machine.
- Synthetic examples: `examples/`.
