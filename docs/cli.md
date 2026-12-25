# CLI & Operations Reference

## Global Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-c, --config <path>` | `config/config.yaml` | Config file path (overrides `RUNPIPER_CONFIG`) |
| `--host <name>` | *(all hosts)* | Limit execution to named host(s); repeatable or comma-separated |

Invalid `--host` or `--only` filters that match zero targets fail immediately with a nonzero exit code.

## Commands

### `runpiper validate`

Validates YAML locally and prints the expanded multi-host topology without making SSH or network calls.

```bash
runpiper validate [--only <id|group>]...
```

### `runpiper status`

Concurrently probes all selected hosts (read-only) and prints `HOST`, `INSTANCE`, `CONFIG`, `VER`, `BUSY`, `SERVICE`, and `_WORK`, or structured JSON with `--json`.

```bash
runpiper status [--only <id|group>]... [--json]
```

- `CONFIG` states: `matched`, `drifted`, `conflict`, `unconfigured`, `broken`, `unreadable`.
- `VER` shows `<installed>` or `<installed> (cfg <pinned>)` when an auto-updated runner differs from the pinned config version.
- Also reports undeclared `runpiper-*.service` units (**Orphan runpiper units**, including busy status, per-unit `remove:` commands, and a per-host `remove all:` command when 2+ removable orphans exist) and non-runpiper units (`actions.runner.*.service`, `gh-runner-*.service`) as **Unmanaged runner services**.
- `--json` outputs a machine-readable JSON document containing `hosts`, `instances`, `orphan_units`, and `unmanaged_units` (empty slices serialize as `[]`). On partial host probe failures, `stdout` still contains valid JSON with per-host `error` entries while `stderr` prints the error summary and the command exits nonzero.
- Exits `0` when all host probes succeed (even if runners are stopped or drifted); exits nonzero on probe/transport errors.

### `runpiper doctor`

Checks Linux host readiness before applying a configuration. Each selected host is probed once, concurrently, and reported in topology order by host name. Checks cover SSH and privileges, systemd and required tools, paths and free space, runner accounts and groups, proxy/CA connectivity, and service ownership.

```bash
runpiper doctor [--only <id|group>]... [--json] [--strict] [--skip-network]
                [--min-disk-warn 10GiB] [--min-disk-fail 2GiB]
```

- `--only` selects instances by ID or group. Orphan detection still considers every declared instance on each selected host. Hosts with `runners: []` can also be checked.
- `--skip-network` skips HTTP probes from the target while still checking configured CA paths.
- Disk thresholds accept bytes, binary units such as `1.5GiB` or `2G`, and decimal units such as `2GB`. Set a threshold to `0` to disable it. When both are enabled, the failure threshold must be at or below the warning threshold. When both are disabled, the report still shows free space.
- Exit code `1` indicates a failed check or preflight. `--strict` also exits `1` on warnings. Otherwise the exit code is `0`.
- `--json` writes the full report to stdout, including per-host errors and counts, even when a host fails preflight. A concise error summary goes to stderr.

### `runpiper apply`

Idempotently converges runner binaries, registrations, metadata (`.runpiper-meta.json`), `runsvc.sh`, an empty `.env`, the configured `.path`, and systemd units.

```bash
runpiper apply [flags]
```

| Flag | Description |
| --- | --- |
| `--only <id\|group>` | Select specific instance or group IDs (repeatable) |
| `--dry-run` | Print planned actions (including token URLs) without prompting or mutating |
| `--diff` | Print unified diffs for planned systemd unit and `.path` changes, plus redacted `.env` change summaries |
| `--upgrade` | Upgrade runner binaries only when installed version is older than target (never downgrades; mutually exclusive with `--reinstall-binary`) |
| `--reconfigure` | Unregister and re-register already-configured runners (prompts for removal + registration tokens) |
| `--reinstall-binary` | Re-extract the runner package even if `bin/Runner.Listener` exists |
| `--replace` | Pass `--replace` to `config.sh` during registration |
| `--create-users` | Create missing Linux runner users (`useradd -m -s /bin/bash`) |
| `--tarball <path>` | Upload and use a local `actions-runner-*.tar.gz` instead of downloading |
| `--wait-idle` | Wait for active `Runner.Worker` jobs to finish before interrupting a service |
| `--wait-timeout <dur>` | Maximum wait time for `--wait-idle` (default `30m`) |
| `--force` | Proceed even if a runner is busy |
| `--token-stdin` | Read one non-interactive token from stdin (valid only when 1 distinct token is required) |

For non-interactive `apply` / `remove`, you can also pass a single token via the `RUNNER_TOKEN` environment variable (`--token-stdin` takes precedence over `RUNNER_TOKEN`; both require that the operation needs only 1 distinct token).

Environment and path changes converge on normal `apply` without registration tokens. The first apply after upgrading may restart existing services once to empty `.env` or to set `.path` when `path` is configured. Busy runners skip these changes by default. Use `--wait-idle` to apply them after jobs finish or `--force` to proceed immediately. See [runner environment configuration](configuration.md#runner-environment-proxy--path).

`apply` (including `--dry-run`) never deletes runners removed from configuration. When run without `--only`, it warns on `stderr` about orphaned `runpiper-*.service` units discovered on inspected hosts and prints copy-pasteable `runpiper remove` commands (plus a bulk `runpiper remove --orphans` command when 2+ removable orphans exist) without changing the exit code. Passing `--only` suppresses these host-wide orphan notices.

### `runpiper remove`

Stops and deletes managed systemd units, unregisters runners, and optionally deletes runner directories. Supports removing one or more explicit instance IDs, a configured `--only` selection, or all discovered `--orphans` in a single invocation (reusing one-time removal tokens per normalized GitHub URL).

```bash
runpiper remove <instance_id>... [flags]
runpiper remove --only <id|group>... [flags]
runpiper remove --orphans [flags]
```

Flags: `[--wait-idle] [--wait-timeout 30m] [--force] [--local-only] [--purge-dir] [--dry-run] [--token-stdin]`

- Target selection modes (`<instance_id>...`, `--only`, and `--orphans`) are mutually exclusive; specify exactly one.
- Positional `<instance_id>` refuses cross-host ambiguity (pass `--host` to disambiguate); `--only <id|group>` selects all matching configured instances across the selected hosts (consistent with `apply`, `service`, and `clean`).
- **Orphan removal**: if you already removed instances from `config/config.yaml`, `runpiper remove <id>... --host <host>` or `runpiper remove --orphans [--host <host>...]` discovers `runner_dir` and `user` from the `# Managed by runpiper` header in `/etc/systemd/system/runpiper-<instance_id>.service`. The recorded GitHub URL selects the platform environment when it matches a single platform host. Healthy hosts with zero orphans print `<host>: no orphan units` and exit `0`.
- `--local-only` skips `config.sh remove` and clears local credential files (`.runner`, `.credentials`, `.credentials_rsaparams`, `.runpiper-meta.json`).
- `--purge-dir` deletes `runner_dir` after validating safety and non-overlap with `base_dir`, `cache_dir`, configured instances, and all valid orphan units on the host.

### `runpiper service <start|stop|restart>`

Starts, stops, or restarts managed `runpiper-*.service` units.

```bash
runpiper service <start|stop|restart> [--only <id|group>]... [--wait-idle] [--wait-timeout 30m] [--force]
```

### `runpiper logs <instance_id>`

Streams `journalctl -u runpiper-<instance_id>.service` from the target host.

```bash
runpiper logs <instance_id> [-f|--follow] [-n|--lines 100] [--since <spec>]
```

### `runpiper clean`

Reclaims disk space safely. Requires at least one of `--work`, `--diag`, `--cache`, or `--all`.

```bash
runpiper clean [--only <id|group>]... [--work] [--diag] [--cache] [--all] [--diag-days 7] [--wait-idle] [--wait-timeout 30m] [--dry-run]
```

- `--work`: verifies `.runner`'s actual `workFolder` matches config; for active units, checks idle (respecting `--wait-idle`), stops the unit, confirms no residual `Runner.Worker`, clears work directory contents as the runner user, and restarts the unit.
- `--diag`: removes `_diag/` files older than `--diag-days` (default `7`) as the runner user, skipping busy instances.
- `--cache`: removes unreferenced tarballs in `cache_dir` (keeping pinned versions plus the newest per arch when `latest` is used), orphan `.sha256` sidecars, and stale `.part.*` files older than 24 hours.

### `runpiper version`

Prints the build version (`-ldflags` version on release binaries, or Go module version when installed via `go install ...@vX.Y.Z`).

## Common Workflows

### Scaling Up Replicas

Increase `replicas` in `config/config.yaml` (e.g., `2` -> `4`) and run:

```bash
runpiper apply --host build-east
```

Existing `-01` and `-02` are skipped (`no changes`); new `-03` and `-04` share a single registration token prompt.

### Applying Label or Group Changes

Editing `labels`, `runner_group`, `work_folder`, `ephemeral`, or `disable_update` causes `status` and `apply` to report `drifted` without disrupting running jobs. Apply the change explicitly when ready:

```bash
runpiper apply --host build-east --only internal-build-01 --reconfigure --wait-idle
```

### Upgrading Binaries

Normal `apply` leaves existing binaries untouched (avoiding downgrade loops against runner self-updates). To upgrade only outdated runners without touching instances already at or newer than the target version:

```bash
runpiper apply --host build-east --only internal-build --upgrade --wait-idle
```

With `--upgrade`, instances whose installed version is newer than the configured version emit a warning and are skipped. To force-replace binaries unconditionally (including downgrading), use `--reinstall-binary`:

```bash
runpiper apply --host build-east --only internal-build --reinstall-binary --wait-idle
```

To inspect exact unit and `.path` changes before applying:

```bash
runpiper apply --host build-east --dry-run --diff
```
