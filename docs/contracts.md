# Contracts

release-tools exchanges five versioned JSON documents. Source of truth: `internal/contract/*.go`. All documents are decoded strictly: unknown fields and trailing data are errors. Validation reports every problem at once.

Identifier rules used below:

- **id**: `^[a-z0-9][a-z0-9-]{0,62}$`
- **owner/name**: `^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
- **sha256**: 64 lowercase hex characters
- **commit / tree**: 40 lowercase hex characters
- **version**: `YYYY.MM.DD.N` (UTC date, month and day zero-padded to two digits and a real calendar date, counter from 1 without leading zeros); tag is `v` + version. A legacy `YYYY.M.N` (month 1-12 without leading zero) reserved by reltool v0.2.x is still accepted wherever a version is read, so existing ledgers and manifests stay valid; it is never allocated again.

Implemented commands: `reltool config validate [--app FILE] [--local FILE]`, `reltool manifest validate FILE`, `reltool version next [--app FILE] [--local FILE]` (read-only preview of the next version; writes nothing) and `reltool version encode VERSION`. The tap-update document has a validator in the package but no command yet.

## app/v1

- **Purpose**: declares what an application releases: checks, targets, artifacts, signing, tap, deploy.
- **Lives in**: `release.json` at the root of the application repository. Public, non-identifying content only.
- **Example**: `examples/app/release.json`
- **Schema value**: `release-tools/app/v1`

| Field | Type | Required | Rule |
|---|---|---|---|
| `schema` | string | yes | Must equal `release-tools/app/v1`. |
| `app` | string | yes | id. |
| `repo` | string | yes | owner/name of the repository on the release host. |
| `host` | object | no | Release host. Default GitHub. `{"kind": "github"}` or `{"kind": "forgejo", "url": "https://forgejo.example.net"}`. For `forgejo`, `url` is required and must be an https origin with no path, credentials, query or fragment. For `github`, `url` may be omitted or must be `https://github.com`. |
| `checks` | string[] | no | Task names; none may be empty. |
| `targets` | Target[] | yes | At least one. |
| `migration` | object | no | See below. |
| `signing` | object | no | See below. |
| `tap` | object | no | See below. |
| `taps` | object[] | no | Additional tap entries, same fields as `tap` (e.g. a cask for macOS plus a formula for Linux). Each entry is updated as its own resumable step. |
| `deploy` | object | no | `{ "task": string }`; `task` required when `deploy` is set. |

Target:

| Field | Type | Required | Rule |
|---|---|---|---|
| `id` | string | yes | id; unique within the file. |
| `os` | string | yes | `darwin` or `linux`. |
| `arch` | string | yes | `arm64`, `amd64` or `universal`; `universal` only with `darwin`. |
| `min_os` | string | yes | Non-empty; the minimum OS must be declared explicitly. |
| `runs` | string | no | `local`, `any` or `worker`; empty means `local`. |
| `requires` | string[] | no | Capability tokens a worker must have to build this target. |
| `build_task` | string | yes | Taskfile task that builds the target and writes artifacts to `$RELEASE_OUT`. |
| `validate_task` | string | no | Taskfile task that validates the build. |
| `packages` | string[] | no | Package names; not validated further. |
| `artifacts` | ArtifactSpec[] | yes | At least one. |

ArtifactSpec: `name` (required; characters `A-Za-z0-9._{}+-`; `{version}` is optional and replaced with the reserved version, so existing unversioned names that package definitions expect can be kept; unique across all targets; `SHA256SUMS` and `*.manifest.json` are reserved) and `kind` (required; `binary`, `tar.gz`, `zip`, `dmg`, `pkg` or `rpm`).

`runs` semantics: `local` builds only on the coordinator; `any` builds on the coordinator or on a worker that can build it; `worker` builds only on a worker. A worker can build a target when it is not disabled and its capabilities include the target's `os`, its `arch` (unless `universal`), and every `requires` token.

Placement (decided by the preflight for each run):

- `local`: the coordinator.
- `any`: the coordinator, unless the run passes `--workers`; then the least-loaded reachable worker that can build it, falling back to the coordinator with a note.
- `worker`: a reachable worker that can build it; otherwise a preflight problem.
- A `validate_task` for an OS/arch other than the coordinator's needs a worker; without one it is a preflight problem.
- Only workers that would be used are probed (`ssh -o BatchMode=yes -o ConnectTimeout=10 <ssh> true`). An unreachable worker is a problem only when a target requires it.
- Worker builds currently require a self-contained repository: a source with submodules or LFS cannot be placed on a worker.

A worker build receives a git bundle of the pinned commit (its tree is verified against `source.tree`), runs `build_task` and `validate_task` with the same environment as a coordinator build (remote `RELEASE_OUT` and `TMPDIR`), and nothing else: no signing identities and no local config. Artifacts must be exactly the declared regular files; they are copied back and must hash identically on the worker and the coordinator. The run's remote directory `<work_dir>/<app>-<version>-<target>-<random>` is always removed afterwards.

`migration` (seeds CalVer above existing releases):

| Field | Type | Required | Rule |
|---|---|---|---|
| `floor` | string | yes | 1 to 4 dotted numbers, no prefix or suffix, padded or not (e.g. `1.12.3`, `0.1.1` for `v0.1.0-rc.6`, `2026.10.3`, `2026.9.17.5`). The numeric core of the highest existing release. |
| `start_counter` | int | no | Not negative. |

Versions compare numerically per dotted component, ignoring leading zeros, so `1.12.3 < 2026.9.17.5 < 2026.10.3 < 2026.11.05.1 < 2026.11.05.2 < 2026.11.06.1`.

`signing.macos`:

| Field | Type | Required | Rule |
|---|---|---|---|
| `targets` | string[] | yes | At least one; each must be a declared `darwin` target whose `runs` is not `worker` and whose artifacts are `binary`, `tar.gz`, `zip`, `dmg` or `pkg`. |
| `entitlements` | string | no | Repository-relative path inside the repository. |
| `notarize` | bool | no | Requires `notary_profile` in the local config (preflight). |
| `staple` | bool | no | Requires `notarize`, and every signed target needs at least one `zip`, `dmg` or `pkg` artifact. |

The signing identity and notary profile are never in this file; they come from the local config. The build task of a signed target signs (it receives `MACOS_SIGNING_IDENTITY` and `MACOS_ENTITLEMENTS`); the `signed` stage then verifies each artifact's signature, notarizes it when `notarize` is set and staples zip, dmg and pkg artifacts when `staple` is set. See the [consumer guide](consumer.md#macos-signing-and-notarization).

`tap` and each `taps[]` entry:

| Field | Type | Required | Rule |
|---|---|---|---|
| `repo` | string | yes | owner/name of the tap repository. |
| `kind` | string | yes | `formula` or `cask`. A cask only ever receives `darwin` targets. |
| `package` | string | yes | id. Must be owned by this `app` in the tap's package mapping. |
| `targets` | string[] | no | Target ids whose artifacts this entry receives; default: every eligible target. Each entry must end up with at least one target. |

The same repo, kind and package may not appear twice.

## local/v1

- **Purpose**: machine-specific coordinator settings, optional SSH workers, and references to signing material.
- **Lives in**: `$XDG_CONFIG_HOME/release-tools/config.json` (default `~/.config/release-tools/config.json`). Never inside a checkout.
- **Secrets**: only names are stored (keychain identity, notarytool profile), never secret values.
- **Example**: `examples/local/config.json`
- **Schema value**: `release-tools/local/v1`

| Field | Type | Required | Rule |
|---|---|---|---|
| `schema` | string | yes | Must equal `release-tools/local/v1`. |
| `coordinator` | string | yes | id; must not equal any worker name. |
| `state_dir` | string | no | Absolute path. Default `$XDG_STATE_HOME/release-tools` (`~/.local/state/release-tools`). |
| `limits.max_parallel` | int | yes | At least 1. |
| `limits.min_free_disk_mb` | int | yes | Not negative. |
| `workers` | Worker[] | no | Names unique. |
| `signing` | map app id -> LocalSigning | no | Keys must be ids. |

Worker:

| Field | Type | Required | Rule |
|---|---|---|---|
| `name` | string | yes | id; unique. Appears only in private logs. |
| `ssh` | string | yes | Non-empty SSH destination. The coordinator always initiates the connection. |
| `work_dir` | string | yes | Absolute path on the worker. Workers are used only when it contains just `A-Za-z0-9._/+-`. |
| `task` | string | no | Go Task command on the worker, inserted verbatim into the remote shell command (e.g. `nix run nixpkgs#go-task --`). Default `task`. A single non-blank line. |
| `capabilities` | string[] | yes | Must include an OS (`linux` or `darwin`) and an arch (`amd64` or `arm64`); other tokens match target `requires`. |
| `max_jobs` | int | yes | At least 1. Concurrent builds on this worker, in addition to `limits.max_parallel`. |
| `disabled` | bool | no | A disabled worker builds nothing. |

LocalSigning: `identity` (required) and `notary_profile` (optional; `release check` requires it when the app sets `notarize`), both names that resolve through the local keychain. They are passed only to signed targets' build tasks and to `notarytool` on the coordinator, never to workers or into step errors.

## ledger/v1

- **Purpose**: per-app record of allocated versions. Written only by the coordinator that owns it. Prevents version reuse and lets retries keep the reserved version.
- **Lives in**: `$XDG_STATE_HOME/release-tools/<app>/ledger.json`
- **Example**: none yet.
- **Schema value**: `release-tools/ledger/v1`
- **Status**: implemented in `internal/state` (allocation) and `internal/calver` (ordering, encoders).

| Field | Type | Required | Rule |
|---|---|---|---|
| `schema` | string | yes | Must equal `release-tools/ledger/v1`. |
| `app` | string | yes | id. |
| `coordinator` | string | yes | id. |
| `floor` | string | no | Migration floor copied from the app config on first reservation. Later reservations use the higher of this and the app config floor, so removing `migration` never lowers it. |
| `counters` | map string -> int | yes | `YYYY-MM-DD` -> last counter allocated on that UTC day. Abandoned counters stay consumed. `YYYY-MM` keys written by v0.2.x are kept and ignored. |
| `reservations` | Reservation[] | yes | Each version appears once. |

Reservation:

| Field | Type | Required | Rule |
|---|---|---|---|
| `version` | string | yes | version (daily or legacy); unique. |
| `commit` | string | yes | Full 40-character commit hash. |
| `reserved_at` | timestamp | yes (by type) | RFC 3339, UTC. |
| `state` | string | yes | `reserved`, `published` or `abandoned`. |

### Allocation rules

- All ledger writes happen under an exclusive `flock` on `<state>/<app>/app.lock`, so concurrent worktrees serialize. The kernel releases the lock if a process dies, so there are no stale locks. Tap mutations use a separate `<state>/tap.lock`.
- Ledger and manifest files are replaced atomically: temp file, fsync, rename, directory fsync.
- The next version is `YYYY.MM.DD.(counter+1)` for the current UTC day. It must sort strictly above the floor and every version in `reservations` (any state, any scheme), using numeric per-component comparison that ignores `v`, leading zeros and pre-release suffixes. A floor on the same day raises the counter (floor `2026.11.5.3` gives `2026.11.05.4`). A floor on a later day is an error; so is a legacy `YYYY.M.N` reservation whose counter `N` exceeds today's day of the month (e.g. `2026.11.7` blocks allocation until 7 November, when `2026.11.07.1` sorts above it).
- `start_counter` sets a minimum first counter.
- Reserving again for the same commit returns the existing unfinished reservation, even on a later day, so retries keep their version. An unfinished legacy reservation resumes with its legacy version and identifiers.
- An unfinished reservation for a different commit blocks new reservations (`ErrPending`) until it is published or abandoned.
- A ledger owned by a different coordinator is refused. Moving the coordinator requires explicit state handover.

### Build environment

App build tasks receive the reserved identity as environment variables. The encoders check each format's limits in one place: a real calendar date, at most three integer components for Apple bundle versions, each integer within 32-bit range, and the RPM `Version` character set.

Apple's `CFBundleShortVersionString` and `CFBundleVersion` are at most three period-separated integers, so the four-part version is mapped to `YYYY.MMDD.N`, with `MMDD` written as one integer without a leading zero (`2026.11.05.1` -> `2026.1105.1`, `2026.01.05.2` -> `2026.105.2`). Integer comparison of `MMDD` orders exactly like (month, day), so the mapping is monotonic and every release gets a higher bundle version than the previous one, including several releases on one day. It also sorts above every existing legacy version (`1.12.3`, `2026.9.17.5`, `2026.10.3`). Both keys get the same value: `YYYY.M.D` would drop the counter, so two releases on one day would share a marketing version. Apps show the full version by writing `RELEASE_VERSION` into their own Info.plist key (see the [consumer guide](consumer.md#app-owned-tasks)). A legacy `YYYY.M.N` version (an unfinished v0.2.x reservation) keeps its old identifiers.

| Variable | Value |
|---|---|
| `RELEASE_VERSION` | `2026.11.05.1` |
| `RELEASE_TAG` | `v2026.11.05.1` |
| `RELEASE_DATE` | Reservation time, RFC 3339 UTC |
| `RELEASE_COMMIT` | Full commit hash |
| `MACOS_SHORT_VERSION` | `CFBundleShortVersionString`: `2026.1105.1` |
| `MACOS_BUNDLE_VERSION` | `CFBundleVersion` (same value) |
| `RPM_VERSION` / `RPM_RELEASE` | `2026.11.05.1` / `1` (rpmvercmp compares digit runs numerically, so padding is harmless) |

Go apps pass `RELEASE_VERSION` through their own `-ldflags -X`.

## Tap updater contract

The tap repository provides an executable `scripts/apply-release-update`. release-tools runs it from the tap root with one argument: the path of a `tap-update/v1` document. The updater edits only the named package's files, validates them, and never commits or pushes. release-tools commits and pushes with local git credentials when the tree changed; an unchanged tree means the update was already applied.

| Exit | Meaning |
|---|---|
| 0 | Applied, or already identical (tree unchanged). |
| 2 | Invalid document. |
| 3 | Regression: the tap has a newer version (numeric per-component comparison ignoring leading zeros; legacy semver and `YYYY.M.N` sort below `YYYY.MM.DD.N`). |
| 4 | Same version present with different URLs or hashes. |
| other | Failure. |

Only distributable artifacts are sent: RPMs, `SHA256SUMS` and the manifest are excluded, and a cask receives only darwin assets.

For a Forgejo host the document carries `host`, and asset URLs are `<host>/<repo>/releases/download/<tag>/<name>`. An updater that only accepts `https://github.com/` URLs rejects them with exit 2. It must accept `host` and use it as the URL prefix, after checking it against an allowlist.

## manifest/v1

- **Purpose**: record of one release version from reservation to completion: pinned inputs, per-target results, hashes, notarization, GitHub release, tap result, steps.
- **Lives in**: `$XDG_STATE_HOME/release-tools/<app>/runs/<version>/manifest.json`, next to the run's artifacts and logs. A redacted copy (see Public form) may be published as a release asset.
- **Example**: `examples/manifest.json`
- **Schema value**: `release-tools/manifest/v1`

| Field | Type | Required | Rule |
|---|---|---|---|
| `schema` | string | yes | Must equal `release-tools/manifest/v1`. |
| `app` | string | yes | id. |
| `repo` | string | yes | owner/name. |
| `version` | string | yes | version. |
| `tag` | string | yes | Must equal `v` + `version`. |
| `reserved_at` | timestamp | yes | Non-zero; its UTC date must match `version` (year and month only for a legacy version). |
| `state` | string | yes | One of the states below. |
| `provenance` | string | yes | Always `local`; these builds carry no CI attestation. |
| `tool.version`, `tool.commit` | string | yes (by type) | reltool version and commit; not otherwise validated. |
| `source.commit` | string | yes | 40-character commit hash. |
| `source.tree` | string | yes | 40-character tree hash. |
| `source.submodules` | {path, commit}[] | no | |
| `source.lfs` | bool | no | |
| `source.locks` | {path, sha256}[] | yes (by type) | Each `sha256` valid. |
| `source.target_ids` | string[] | yes | Non-empty: the required target list. |
| `toolchains` | {name, version}[] | yes (by type) | |
| `targets` | TargetResult[] | yes (by type) | See below. |
| `checks` | {task, status, log?}[] | yes (by type) | `log` is a private log path. |
| `notarization` | {artifact, submission_id, status, stapled}[] | no | One entry per notarized artifact. `submission_id` is recorded before waiting and never replaced; `status` is notarytool's (`In Progress`, `Accepted`, `Invalid`, `Rejected`); `stapled` is true once the ticket is stapled and validated. |
| `release` | Release | required from `staged` | See below. |
| `taps` | {repo, kind, package, commit?, status}[] | one per configured tap entry | Every entry must be `succeeded` from `tap-updated`. |
| `tap` | {repo, commit?, status} | no | Single-entry result written by v0.1.0; still validated if present. |
| `steps` | Step[] | yes (by type) | `{name, status, started, finished?, error?}`. |

TargetResult: `id`, `builder` (`coordinator` or `worker`; worker names never appear), `status`, `artifacts`. Artifact: `name`, `kind`, `size`, `input_sha256` (optional, the build task's output; for signed targets already code-signed by the build), `sha256` and `size` (final distributable bytes after stapling, validated).

Release: `id`, `url`, `draft`, `assets` (`{id, name, sha256, url}`, each `sha256` validated). `draft` must be `false` from `published`.

Cross-field rules enforced by `Validate()`:

- from `built`: every target result has `status` `succeeded`, and the number of results equals `len(source.target_ids)`;
- from `staged`: `release` is present;
- from `published`: `release.draft` is `false`;
- from `tap-updated`: `tap.status` is `succeeded`.

### State machine

```
reserved -> built -> signed -> staged -> published -> tap-updated -> done
    \          \         \         \
     +----------+---------+---------+--> abandoned   (only before published)
```

- A manifest moves forward only. `abandoned` is terminal and is entered from any state before `published`.
- `Validate()` checks that the state is known and that the per-state requirements above hold. Enforcement of transitions belongs to the state code in a later milestone.
- A retry of a reserved or abandoned-before-publish run keeps its reserved version.
- `staged` means the draft release exists with all assets uploaded; `published` means the assets were verified by SHA-256 and the draft was published. reltool never changes the assets of a published release. GitHub immutable releases also enforce this; Forgejo has no immutable releases, so there it is reltool's guarantee only.

### Public form

`Manifest.Public()` returns a copy for publication that drops the `log` of every check and the `error` of every step. Worker names are never recorded in the manifest in the first place (`builder` is `coordinator` or `worker`).

## tap-update/v1

- **Purpose**: the input handed to the tap repository's updater. It describes only a published release.
- **Lives in**: generated per release; applied in the tap repository, then committed and pushed with local `gh`/git authentication. Not committed to the application repository.
- **Example**: none yet.
- **Schema value**: `release-tools/tap-update/v1`
- **Status**: document and validator exist; the tap step is planned.

| Field | Type | Required | Rule |
|---|---|---|---|
| `schema` | string | yes | Must equal `release-tools/tap-update/v1`. |
| `app` | string | yes | |
| `kind` | string | yes | `formula` or `cask`. |
| `package` | string | yes | |
| `version` | string | yes | version. |
| `tag` | string | yes | Must equal `v` + `version`. |
| `repo` | string | yes | owner/name of the application repository. |
| `host` | string | no | Release host origin when it is not GitHub, e.g. `https://forgejo.example.net` (https, no trailing slash, not `https://github.com`). Omitted for GitHub. |
| `assets` | TapAsset[] | yes | At least one. |

TapAsset: `os`, `arch`, `kind`, `url`, `sha256`. The `url` must start with `<host>/<repo>/releases/download/<tag>/`, where `<host>` is `host` or `https://github.com`. `sha256` must be valid, and a cask carries only `darwin` assets.
