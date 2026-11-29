# Consumer guide

How an application adopts release-tools. The synthetic app in
[`testdata/fixture-app`](../testdata/fixture-app) follows this guide and is
exercised end to end by `go tool -modfile=tools/go.mod task integration`.

## Requirements

- Go Task, git, and Go (to build `reltool` once per pinned version).
- The release-tools repository checked out next to the app (default `../release-tools`), with its tags fetched.
- A local config at `$XDG_CONFIG_HOME/release-tools/config.json` (default `~/.config/release-tools/config.json`). See [contracts](contracts.md#localv1) and [`examples/local/config.json`](../examples/local/config.json).
- `release.json` committed at the app root. See [contracts](contracts.md#appv1).
- To publish, a credential for the release host: an authenticated `gh` CLI for GitHub, or a Forgejo token (see [Forgejo releases](#forgejo-releases)).

## Taskfile snippet

Pin a release-tools tag **and** the commit it must resolve to. The
installer refuses to build if the tag has moved, builds only the pinned
commit's tracked content, and caches the binary per commit. The installer
itself is read from the pinned commit, never from the working tree.

```yaml
vars:
  RELTOOL_TAG: v0.1.0
  RELTOOL_COMMIT: 0123456789abcdef0123456789abcdef01234567 # commit of RELTOOL_TAG
  RELTOOL_SRC: ../release-tools
  RELTOOL:
    sh: echo "${XDG_CACHE_HOME:-$HOME/.cache}/release-tools/{{.RELTOOL_COMMIT}}/reltool"

tasks:
  reltool:install:
    internal: true
    status:
      - test -x "{{.RELTOOL}}"
    cmds:
      - git -C "{{.RELTOOL_SRC}}" show "{{.RELTOOL_COMMIT}}:scripts/install-reltool.sh" | sh -s -- "{{.RELTOOL_SRC}}" "{{.RELTOOL_TAG}}" "{{.RELTOOL_COMMIT}}"

  release:check:
    deps: [reltool:install]
    cmds:
      - '"{{.RELTOOL}}" release check --task-exe "{{.TASK_EXE}}" {{.CLI_ARGS}}'

  release:prepare:
    deps: [reltool:install]
    cmds:
      - '"{{.RELTOOL}}" release prepare --task-exe "{{.TASK_EXE}}" {{.CLI_ARGS}}'

  release:
    deps: [reltool:install]
    cmds:
      - '"{{.RELTOOL}}" release run --task-exe "{{.TASK_EXE}}" {{.CLI_ARGS}}'

  release:resume:
    deps: [reltool:install]
    cmds:
      - '"{{.RELTOOL}}" release resume --task-exe "{{.TASK_EXE}}" {{.CLI_ARGS}}'

  release:abandon:
    deps: [reltool:install]
    cmds:
      - '"{{.RELTOOL}}" release abandon {{.CLI_ARGS}}'
```

Apps with a `deploy` block add the `deploy` task from [operations](operations.md#deployment). To
upgrade, change `RELTOOL_TAG` and `RELTOOL_COMMIT` together in one reviewed
commit.

## App-owned tasks

reltool calls the tasks named in `release.json` with Go Task, inside an
isolated checkout of the selected commit (submodules and LFS content
included). The app's working tree is never used for a release build.

| Task | Called by | Contract |
|---|---|---|
| each `checks[]` entry | `prepare` | Exit non-zero to block the release. |
| `targets[].build_task` | `prepare` | Write exactly the declared artifacts into `$RELEASE_OUT`; anything else there fails the build. |
| `targets[].validate_task` | `prepare` | Runtime validation; only runs on a host with the target's OS/arch. |

Environment provided to every app task:

| Variable | Example |
|---|---|
| `RELEASE_VERSION` | `2026.11.05.1` |
| `RELEASE_TAG` | `v2026.11.05.1` |
| `RELEASE_DATE` | `2026-11-05T09:15:00Z` (reservation time) |
| `RELEASE_COMMIT` | full commit hash |
| `MACOS_SHORT_VERSION`, `MACOS_BUNDLE_VERSION` | `2026.1105.1` (`YYYY.MMDD.N`, see below) |
| `RPM_VERSION`, `RPM_RELEASE` | `2026.11.05.1`, `1` |
| `RELEASE_OUT` | build tasks only: output directory |
| `RELEASE_TARGET`, `RELEASE_OS`, `RELEASE_ARCH`, `RELEASE_MIN_OS` | build/validate tasks only |
| `TMPDIR` | per-step temporary directory, removed afterwards |

App tasks otherwise inherit the caller's environment, minus credentials:
any variable whose name contains `TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`,
`PASSPHRASE`, `CREDENTIAL`, `API_KEY`, `APIKEY`, `ACCESS_KEY`,
`PRIVATE_KEY` or `SIGNING_KEY`, ends in `_AUTH` or `_PAT`, or is a git
credential channel (`GIT_ASKPASS`, `SSH_ASKPASS`, `GIT_CONFIG_*`), plus the
signing variables, which only signed build tasks get. So `FORGEJO_TOKEN`,
`GH_TOKEN` and `GITHUB_TOKEN` never reach `check` or build tooling. A task
that needs a credential must fetch it itself.

Go apps pass the version with `-ldflags "-X main.version=$RELEASE_VERSION"`.
Xcode apps pass `MARKETING_VERSION="$MACOS_SHORT_VERSION"` and
`CURRENT_PROJECT_VERSION="$MACOS_BUNDLE_VERSION"`.

Apple bundle versions allow at most three integers, so the four-part
version cannot go into `CFBundleShortVersionString` or `CFBundleVersion`.
Both get `YYYY.MMDD.N` (`2026.11.05.1` -> `2026.1105.1`,
`2026.01.05.2` -> `2026.105.2`), which increases with every release. To
show the real version (About window, menu, logs), write `RELEASE_VERSION`
into an Info.plist key of your own and read that, e.g. with
`INFOPLIST_KEY_ReleaseVersion="$RELEASE_VERSION"` or
`/usr/libexec/PlistBuddy -c "Add :ReleaseVersion string $RELEASE_VERSION" Info.plist`
before signing, then in Swift
`Bundle.main.object(forInfoDictionaryKey: "ReleaseVersion") as? String`,
falling back to `CFBundleShortVersionString` for development builds.

## macOS signing and notarization

Code must be signed before it is packaged, so the build task signs.
Only the build task of a target listed in `signing.macos.targets` receives:

| Variable | Value |
|---|---|
| `MACOS_SIGNING_IDENTITY` | `signing.<app>.identity` from the local config |
| `MACOS_ENTITLEMENTS` | absolute path of `signing.macos.entitlements` in the build checkout; unset when not configured |

No other task (checks, validation, unsigned targets, workers) sees these;
values inherited from your shell are removed. The build task must sign
every executable with the hardened runtime and a secure timestamp before
packaging, for example
`codesign --force --options runtime --timestamp --sign "$MACOS_SIGNING_IDENTITY" ${MACOS_ENTITLEMENTS:+--entitlements "$MACOS_ENTITLEMENTS"} App.app`,
and sign a dmg or pkg container itself (`productsign` for pkg).

After all targets are built, `prepare` runs these steps per artifact of
each signed target; each is a manifest step, so a resumed run skips
finished ones:

1. `sign:<artifact>` verifies the signature: `codesign --verify --strict --deep` on each `.app` and Mach-O file inside a zip (extracted with `ditto -x -k`) or tar.gz, or on a `binary`; `codesign --verify --strict` on a dmg; `pkgutil --check-signature` on a pkg. An unsigned artifact fails the release.
2. `notarize:<artifact>` (with `notarize: true`) submits with `xcrun notarytool submit --keychain-profile <notary_profile>`, records the submission id in the manifest, then runs `notarytool wait`. Binaries and tarballs are submitted as a temporary zip. If the run is interrupted after submitting, `release:resume` waits on the recorded id and never submits again. `Invalid` or `Rejected` fails the release and saves the notary log as `logs/notary-<artifact>.json`; such a version can only be abandoned.
3. `staple:<artifact>` (with `staple: true`) staples a copy of each zip, dmg or pkg (a zip through its single top-level `.app`, re-zipped with `ditto -c -k --keepParent`), runs `stapler validate`, then replaces the artifact. Binaries and tarballs cannot be stapled and are left as they are.

`sha256`/`size` then describe the final bytes; `input_sha256` keeps the
build output. Tool output goes to `logs/sign-<artifact>.log`.

## Commands and state transitions

| Command | Writes | Result |
|---|---|---|
| `release:check` | nothing | Prints commit and next version; fails on a dirty tree, an unfinished reservation for another commit, unplaceable targets, missing signing identity or notary profile, missing `codesign`/`xcrun`, a non-darwin coordinator for signing, or low disk. |
| `release:prepare` | ledger, run directory | Reserves the version (or resumes the matching one), runs checks, builds every target, then verifies, notarizes and staples signed targets. Ends in `signed`. Creates no release and makes no tap change. |
| `release` | ledger, run directory, release host, tap | Everything `release:prepare` does, then: requires the commit to be on the release host, creates a **draft** release, uploads every artifact plus `SHA256SUMS` and `<app>-<version>.manifest.json`, verifies each asset's SHA-256 (GitHub's digest; on Forgejo, a hash of the downloaded asset), publishes, checks the tag points at the commit, and updates the tap. |
| `release:resume` | run directory, and GitHub/tap if publication had started | Continues the unfinished release from its recorded commit, skipping succeeded steps. A run that never started publishing stops at `signed`; one that did (including a published release whose tap step failed) continues to `done` without rebuilding or re-allocating. |
| `release:abandon VERSION` | ledger, run directory | Only before publication. The counter stays consumed; local artifacts are deleted. |

## Workers

SSH build workers are optional and configured only in the local config
(`workers[]`; see [contracts](contracts.md#localv1)). Targets with
`runs: worker` always build on a capable worker. `runs: any` targets stay
on the coordinator unless you opt in for the run with `--workers`:

```sh
task release:prepare -- --workers
```

With `--workers`, an unreachable worker is skipped with a note and the
target builds on the coordinator. The worker needs `git`, `sh`, Go Task
(`task`, or the worker's `task` command) and `sha256sum` or `shasum`, plus
whatever the build task uses. The coordinator connects with
`BatchMode=yes`, so key-based SSH access must already work. The worker
receives a bundle of the pinned commit and the build environment only.
Worker names appear in the terminal and private build logs, never in the
manifest.

## Errors

| Error | Meaning | Action |
|---|---|---|
| `working tree is not clean` | Uncommitted or untracked files. | Commit or remove them. |
| `version X is reserved for C and unfinished` | Another commit's release is pending. | `release:resume` or `release:abandon X`. |
| `ledger belongs to another coordinator` | State was created on another machine. | Hand over state explicitly. |
| `lock is held by another release run` | A concurrent run for this app. | Wait for it to finish. |
| `unexpected output` / `missing artifact` | The build wrote other files than declared. | Fix the build task or `release.json`. |
| `requires a worker` | `runs: worker` target and no enabled, capable, reachable worker. | Configure or fix a worker, or use `runs: any` if the coordinator can build it. |
| `self-contained repository` | Worker builds do not support submodules or LFS yet. | Build that target on the coordinator. |
| `does not match manifest` / `transfer hash mismatch` | The worker checked out other content, or an artifact changed in transfer. | Inspect the worker and the build log, then `release:resume`. |
| `is not on <host> (...); push it before publishing` | The release commit is not on the release host. | Push it there, then `release:resume`. |
| `release destination already holds something else` | The tag or a release for this version exists with other content. | Investigate; never overwritten. Abandon the version if it cannot be reconciled. |
| `tap already has a newer version` | The tap's updater reported a regression (exit 3). | Nothing to do for this version; the tap is unchanged. |
| `tap has this version with different assets` | Exit 4 from the tap updater. | Investigate the tap; it is never overwritten. |
| `is not validly signed` | The build task did not sign (or packaged unsigned code). | Fix the build task, abandon the version and prepare again. |
| `notarization ... resume waits on the same submission` | Interrupted or still in progress after submitting. | `release:resume`. |
| `notarization ... is Invalid` | Apple rejected the submission. | Read `logs/notary-<artifact>.json`, fix, abandon and prepare again. |

## Where things are

```
$XDG_STATE_HOME/release-tools/<app>/
  app.lock                  per-app lock (all worktrees)
  ledger.json               version reservations
  runs/<version>/
    manifest.json           release record
    artifacts/              final distributables
    logs/                   per-step task output
    work/                   temporary checkouts (removed after each step)
```

## Publication and reconciliation

- Every remote write is preceded by a lookup, so a retry after a lost response adopts what was created instead of duplicating it:
  - an existing draft for the tag and commit is reused
  - a published release is adopted only if its assets match exactly and the tag points at the commit
- Assets are only replaced while the release is still a draft, for example after an interrupted upload. Once published, assets are never modified.
- A draft cannot be abandoned while it exists. Delete it on the release host first, or resume.
- The tap update runs under a machine-wide tap lock, in a managed clone under the state directory, reset to the tap's default branch before every attempt. A rejected push (concurrent tap change) is retried on a fresh clone. An update that is already present is a no-op.

## Forgejo releases

To publish to a Forgejo instance instead of GitHub, set `host` in `release.json`. `repo` is then the repository on that instance, and the release commit must be pushed there:

```json
"repo": "owner/app",
"host": {"kind": "forgejo", "url": "https://forgejo.example.net"}
```

reltool calls the Forgejo REST API (`/api/v1/repos/{owner}/{repo}/releases`) and follows the same steps as for GitHub:

1. Check the tag for collisions.
2. Create a `draft=true` release that targets the commit.
3. Upload assets.
4. Verify each asset's SHA-256 by downloading it, since Forgejo reports no digests.
5. Publish with `PATCH draft=false`, which creates the tag.
6. Check that the tag points at the commit.

reltool hashes each asset by looking it up through the API asset endpoint (`/releases/<id>/assets/<asset id>`) and downloading `<url>/attachments/<uuid>`. That works for a draft before its tag exists and ignores the `browser_download_url` Forgejo builds from its `ROOT_URL`, so a `ROOT_URL` that differs from the configured URL (a trailing slash, another host name) does not matter. The token is sent only to the configured origin: a redirect elsewhere (another scheme, host or port) is followed without it, and a redirect off https is refused.

Forgejo has no immutable releases. reltool never uploads, replaces or deletes an asset once a release is published, and refuses to adopt a published release whose assets differ. Anyone with write access to the repository can still edit a published release by hand.

**Token.** Create a Forgejo access token under *Settings → Applications* with the **`write:repository`** scope. It covers releases, release assets and tags; reading the repository is included. Store it in one of these places. reltool checks them in this order and never prints or logs the token:

1. The `FORGEJO_TOKEN` environment variable, for one-off use.
2. The forgejo-cli (`fj`) key store. Run `fj -H forgejo.example.net auth add-key <user>` and paste the token, or `fj -H forgejo.example.net auth login`. reltool reads the token `fj` saved for that host from `keys.json` (macOS: `~/Library/Application Support/forgejo-cli.forgejo-cli/keys.json`).
3. The macOS Keychain: `security add-generic-password -s release-tools-forgejo -a forgejo.example.net -w` (it prompts for the token).

`release:check` does not contact the host. `release` and `release:resume` fail early with these instructions if no token is found.

**Tap.** The tap update document carries `"host": "<url>"`, and asset URLs are `<url>/<owner>/<repo>/releases/download/<tag>/<name>`. The tap's `scripts/apply-release-update` must accept that host (see [the tap updater contract](contracts.md#tap-updater-contract)). The cask can then only be installed from machines that can reach the Forgejo instance.

Read-only check of the client against a real instance:

```sh
RELTOOL_FJ_URL=https://forgejo.example.net RELTOOL_LIVE_REPO=owner/app RELTOOL_LIVE_TAG=v1.0.0 \
  go test -tags fjlive -run TestForgejoReadOnly ./internal/release/
```
