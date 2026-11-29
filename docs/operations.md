# Operations

Running release-tools on the coordinator over time: retention, backup and
recovery, moving the coordinator, and deployment.

## Retention

| Data | Kept | Removed by |
|---|---|---|
| Ledger and manifests (release records, final checksums) | Forever | Never |
| Artifacts of unpublished or interrupted runs | Until resumed to completion or abandoned | `release:abandon` |
| Artifacts of published releases | Newest 3 per app | `reltool state prune --apply`, only after the release host confirms the published assets still match the recorded SHA-256 hashes |
| Step logs of finished runs | 30 days | `reltool state prune --apply` |
| Temporary checkouts and worker directories | Until the step ends | Removed automatically; `state prune` also removes leftovers of finished runs |

`reltool state prune` without `--apply` only lists what would be removed.
It refuses to run when the state does not verify, and it never touches a
run that is not finished (`done` or `abandoned`). Published release assets
are the durable copy; local artifacts are a cache.

Logs contain task output only. reltool never writes environment values,
signing identities or notary profile names into logs or public manifests.

## Backup

Back up the state directory (default `$XDG_STATE_HOME/release-tools`) and
the local config (`$XDG_CONFIG_HOME/release-tools/config.json`). What
matters is:

- `<app>/ledger.json`: version allocation; losing it risks reusing a counter.
- `<app>/runs/<version>/manifest.json`: release records.
- `<app>/runs/<version>/artifacts/`: only needed for unpublished runs.

Skip `taps/` (a managed clone that is recreated on demand), `*.lock` and
`runs/*/work/`.

Back up when no release is running: every write is atomic, but a backup
taken mid-run can hold a manifest that is behind the remote state. That is
recoverable, because resume reconciles with the release host and the tap before
writing again.

## Verifying a backup or restore

```sh
reltool state verify --app release.json
```

For each app this checks:

- The ledger and every manifest pass schema validation.
- Every ledger entry marked published has a manifest at least `published`.
- Every artifact still on disk matches its recorded SHA-256.

Run it against a restored copy by pointing `state_dir` in a temporary local
config at the restored directory. Verification writes nothing.

## Recovery

| Situation | Action |
|---|---|
| Interrupted run (crash, reboot, network) | `release:resume`. Steps that succeeded are skipped; remote writes are reconciled first. |
| Lost or partial state for a version that is **not** published | `release:abandon VERSION`, then `release` again. The counter stays consumed. |
| Lost state for a **published** version | Restore from backup. Without a backup, reconstruct the ledger by hand so the counter is above every published tag; never retag. |
| Draft release left behind | `release:resume` adopts it. To discard it instead, delete it on the release host, then `release:abandon VERSION`. |

## Moving the coordinator

The ledger records the coordinator that owns it, and any other machine is
refused. To move:

1. Finish or abandon every unfinished run on the old coordinator.
2. Run `reltool state verify` there, then copy the state directory.
3. On the new machine, set `coordinator` in the local config to the old value, or edit `coordinator` in every `ledger.json` deliberately. That edit is the handover.
4. Run `reltool state verify` on the new machine.

## Deployment

Apps with a `deploy` block in `release.json` get:

```yaml
  deploy:
    deps: [reltool:install]
    cmds:
      - '"{{.RELTOOL}}" deploy {{.CLI_ARGS}} --task-exe "{{.TASK_EXE}}"'
```

`reltool deploy [VERSION]` runs the app's deploy task from a clean checkout
of a published version's commit, defaulting to the newest finished release.

- The task receives the release environment, plus `RELEASE_ARTIFACTS` when local artifacts exist.
- Deployment logic, targets and credentials belong to the app.
- Each deployment is recorded as a `deploy@<time>` step in the manifest.
- Deployment is never triggered from CI.
