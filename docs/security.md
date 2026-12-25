# Security & Trust Boundaries

## User & Host Isolation

- **Distinct trust domains require isolation**: GitHub Actions jobs running under the same Linux `user` can read each other's `_work` directories, `.runner`, and `.credentials` files.
  - Assign separate non-root Linux `user` accounts when hosting different organizations or trust levels on one machine (e.g., internal GHES vs. public GitHub.com).
  - Use separate Linux hosts when workload-level OS/Docker/kernel isolation is required.
- **No root runners**: `user: root` is rejected during configuration validation.
- **Shared parent directories**: When creating a new runner directory, `runpiper` creates parent directories as `root:root` before applying `user:group` ownership to the leaf `runner_dir` only, preventing one runner user from renaming or swapping sibling runner directories.

## Token & Secret Handling

- **No long-lived admin PATs**: `runpiper` uses short-lived (1-hour) GitHub Web UI registration and removal tokens only when registering, reconfiguring, or removing runners.
- **In-memory reuse & hidden input**: Interactive prompts use `golang.org/x/term.ReadPassword` and cache tokens in memory per `(purpose, target_url)` for the lifetime of a single CLI run. For non-interactive single-target runs, `--token-stdin` or `RUNNER_TOKEN` may be used (`--token-stdin` takes precedence). Tokens are never written to disk, YAML files, or systemd units.
- **Transport isolation**:
  - Static remote shell scripts run via `sh -c <script> -- <args...>`, reserving `stdin` exclusively for secrets (`IFS= read -r`), `curl -K -` headers, or tarball uploads.
  - Error messages redact all collected tokens and `RUNNER_DOWNLOAD_TOKEN` before printing.
  - *Note*: GitHub's official `config.sh` only accepts `--token` as a CLI argument, so the one-time token briefly appears in the remote `config.sh` process argv on the target host during registration/removal.
- **Environment variables**:
  - YAML `env` values are passed to `config.sh` as the runner user and written to `0644` systemd unit files. Store only non-secret settings there, such as proxy URLs without credentials.
  - Root downloads receive only the proxy and TLS allowlist. Keep CA bundles and directories used by root downloads owned by root and writable only by trusted administrators.
  - Store sensitive runtime settings in a root-owned `0600` file on the target host and reference it through `systemd.environment_file`. CI jobs inherit the runner process environment. The environment file applies to the service, and YAML `null` removes matching variables through `UnsetEnvironment=`.

## Ownership, Crash Recovery & Busy Guards

- **Strict unit ownership**: Every unit managed by `runpiper` begins with:
  ```ini
  # Managed by runpiper
  # instance_id=<id>
  # runner_dir=<dir>
  # user=<user>
  ```
  `apply`, `remove`, `service`, and `clean --work` refuse to modify or stop units without a matching ownership header.
- **Crash-safe systemd convergence**: Before updating the managed `.env`, `.path`, or unit file, `runpiper` creates `/run/runpiper/<instance_id>.pending` (in `/run` tmpfs, automatically cleared on host reboot). If SSH disconnects mid-update, the next `apply` detects either `NeedDaemonReload=yes` or the `.pending` marker and completes the reload and restart.
- **Best-effort busy protection**: Busy detection checks both cgroup v2 (`/sys/fs/cgroup<cg>/cgroup.procs`) and cgroup v1 (`/sys/fs/cgroup/systemd<cg>/cgroup.procs`) for `Runner.Worker` (with a `MainPID` process-tree fallback). Unless `--force` is passed, `runpiper` re-checks for `Runner.Worker` immediately before invoking `systemctl stop`/`restart`.
- **Runner file updates**: `runpiper` empties `.env` and writes the configured runtime `PATH` to `.path` using atomic replacement as the runner user. Group changes run as root after checking the runner directory for symlink components, and do not dereference the target file.

## Cleanup & Path Safety

- `clean --work` and `clean --diag` execute strictly as the non-root runner `user` (never root), verify that neither `runner_dir` nor the target subdirectory is a symlink, verify `.runner`'s actual `workFolder` matches config before `--work` cleanup, and use `find -P`.
- `remove --purge-dir` re-validates protected system paths, ensures the target directory does not overlap `base_dir`, `cache_dir`, any other configured instance, or any valid orphan unit on that host, and refuses to delete symlinks.
- `apply --diff` never prints raw `.env` file contents (emitting only a redacted summary) and sanitizes control characters, terminal escape sequences, invalid UTF-8, and binary or oversized remote content before writing to `stdout`.
- `status --json` never emits raw `.env`, `.path`, `.runner`, or unit file contents, and omits `instance_id`, `user`, and `runner_dir` for orphan units that fail ownership metadata validation.

## Host Diagnostics

- `runpiper doctor` performs one read-only probe per target host. It creates no target-side files, changes no configuration or service state, and continues with the login account when passwordless sudo is unavailable.
- HTTP probes run from the target using the download proxy/CA allowlist. For each HTTP probe, the JSON report includes `applied_env_keys` when the probe applies environment settings or unsets variables. The report redacts HTTP, HTTPS, and all-protocol proxy values and known credentials, and sanitizes terminal control characters. Environment file and systemd unit contents are excluded from the report.
- Only hosts probing a custom `download_url` receive `RUNNER_DOWNLOAD_TOKEN`, through stdin. The remote script keeps the authorization header in memory and supplies it to `curl` over a pipe. Redirects are not followed, and `--skip-network` skips HTTP probes without sending the token.
