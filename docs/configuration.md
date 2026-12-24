# Configuration Reference

`runpiper` loads `config/config.yaml` by default. Override it via `RUNPIPER_CONFIG` or `-c`/`--config` (flag takes precedence over environment variable).

See [`config/config.example.yaml`](../config/config.example.yaml) for a complete, validated example.

## Top-Level Sections

```yaml
defaults:     # Base values inherited by platforms, hosts, and runners
platforms:    # Named GitHub.com / GHES endpoints
hosts:        # Target Linux machines (SSH or local) and their runners
```

Parsing is strict: UTF-8 BOM is stripped, unknown keys fail validation (`KnownFields`), and multi-document YAML files are rejected.

## Inheritance Precedence

Settings merge in 4 layers (later overrides earlier):

1. `defaults`
2. `platforms.<name>` (`version`, `download_url`, `sha256`, `env`)
3. `hosts.<name>` (`base_dir`, `cache_dir`, `user`, `group`, `arch`, `work_folder`, `env`, `path`, `systemd`)
4. `hosts.<name>.runners[i]` (all runner settings plus `env`, `path`, and `systemd` overrides)

Special merge rules:
- `env`: later layers set or unset individual keys. YAML `null` or a bare `KEY:` unsets the variable. A later string sets it again, including `KEY: ""` for an empty value.
- `path`: inherits across `defaults` → `host` → `runner`. Both omission and `path: null` inherit. Use `path: ""` to clear an inherited value and leave the runner's `.path` unmanaged.
- `systemd`: field-level override across `defaults` -> `host` -> `runner`.
- `cache_dir`: defaults to `<effective base_dir>/.cache` when omitted.
- `group`: if omitted, resolves to the runner user's primary group (`id -gn <user>`) on the target host.
- `runner_group` with `scope: repo`: disallowed on the raw runner entry; `defaults.runner_group` is ignored for repository runners.

## Field Reference

### `defaults`

Fields marked `—` have no built-in default and must be set via `defaults`, `hosts.<name>`, or `hosts.<name>.runners[i]`.

| Field | Default | Notes |
| --- | --- | --- |
| `base_dir` | — | Clean absolute POSIX path for expanded runner directories (required unless every runner sets `dir` and `cache_dir` is set) |
| `cache_dir` | `<base_dir>/.cache` | Clean absolute POSIX path for cached tarballs (`0755`) |
| `user` | — | Non-root POSIX username (`root` is rejected) |
| `group` | *(primary group)* | Optional POSIX group name |
| `work_folder` | — | Clean relative POSIX path (e.g. `_work`); first segment cannot be `bin`, `externals`, `_diag`, or `.`-prefixed |
| `runner_group` | `""` | Optional; used for `org` and `enterprise` scopes only (empty omits `--runnergroup`) |
| `arch` | — | `auto`, `x64`, `arm64`, or `arm` |
| `replace` | `false` | Pass `--replace` to `config.sh` on registration |
| `ephemeral` | `false` | Pass `--ephemeral` to `config.sh` |
| `disable_update` | `false` | Pass `--disableupdate` to `config.sh` |
| `env` | `{}` | Non-secret variables for runner setup and runtime. Proxy and CA settings also apply to downloads. |
| `path` | `""` | Runtime `PATH` written to the runner's `.path` when non-empty |
| `systemd` | `{}` | See `systemd` directives below |

### `systemd` Directives

| Field | Example | Notes |
| --- | --- | --- |
| `timeout_stop_sec` | `5min` | Defaults to `5min` when omitted |
| `memory_max` | `16G` | Maps to `MemoryMax=` |
| `cpu_quota` | `400%` | Maps to `CPUQuota=` |
| `tasks_max` | `4096` | Maps to `TasksMax=` |
| `limit_nofile` | `65536` | Positive integer; maps to `LimitNOFILE=` |
| `nice` | `0` | Integer in `[-20, 19]`; maps to `Nice=` |
| `environment_file` | `/etc/runpiper/app.env` | Clean absolute path; maps to `EnvironmentFile=` |

### `platforms.<name>`

| Field | Required | Notes |
| --- | --- | --- |
| `host` | Yes | Hostname only (optional `http(s)://` and trailing `/` are stripped) |
| `version` | Yes | `latest` or pinned `major.minor.patch` (e.g. `2.338.2`, optional leading `v` stripped) |
| `download_url` | No | Custom `http(s)://` tarball URL supporting `{arch}` and `{version}`; requires a pinned `version` (cannot use `latest`) |
| `sha256` | No | 64-character hex SHA256 digest |
| `env` | No | Merged into runner `env` |

### `hosts.<name>`

Also accepts per-host overrides for `base_dir`, `cache_dir`, `user`, `group`, `arch`, `work_folder`, `env`, `path`, and `systemd`.

| Field | Required | Notes |
| --- | --- | --- |
| `ssh` | Mutually exclusive with `local` | `~/.ssh/config` alias or `user@host`; must not start with `-` |
| `local` | Mutually exclusive with `ssh` | Set `true` to execute directly on the local Linux host |
| `port` | No | SSH port override (forbidden when `local: true`) |
| `ssh_options` | No | Extra OpenSSH `-o` options (forbidden when `local: true`) |
| `sudo` | No | Defaults to `true`; skipped automatically when remote UID is `0` |
| `runners` | No | List of runner entries; may be empty (`[]`) to inspect or remove orphan units and clean caches |

### `hosts.<name>.runners[i]`

Also accepts per-runner overrides for `base_dir`, `cache_dir`, `user`, `group`, `arch`, `work_folder`, `runner_group`, `version`, `download_url`, `sha256`, `replace`, `ephemeral`, `disable_update`, `env`, `path`, and `systemd`.

| Field | Required | Notes |
| --- | --- | --- |
| `id` | Yes | Identifier matching `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` |
| `platform` | Yes | Key defined under `platforms` |
| `scope` | Yes | `org`, `repo`, or `enterprise` |
| `target` | Yes | Org/enterprise slug (no `/`), or `owner/repo` for `scope: repo` |
| `labels` | No | Non-empty strings without commas or control characters |
| `replicas` | No | Integer `>= 1`; enables replica expansion |
| `start_index` | No | Replica mode only; defaults to `1` |
| `name_prefix` | No | Replica mode only; defaults to `id` |
| `name` | No | Single-instance mode only; defaults to `id` |
| `dir` | No | Single-instance mode only; defaults to `<base_dir>/<instance_id>` |

## Runner Environment, Proxy & PATH

- **Registration and removal** apply the resolved `env` as the runner user before invoking `config.sh`. Orphan removal uses the current defaults and host settings, with the platform layer in between when the recorded GitHub URL matches exactly one configured platform host.
- **Target-host downloads** apply only `http_proxy`, `https_proxy`, `all_proxy`, `no_proxy`, their uppercase equivalents, `SSL_CERT_FILE`, `SSL_CERT_DIR`, and `CURL_CA_BUNDLE`. Set or unset both cases for consistent behavior across clients, including `no_proxy` and `NO_PROXY` for bypass lists. curl only recognizes lowercase `http_proxy`. [curl proxy variables](https://everything.curl.dev/usingcurl/proxies/env.html)
- **Release metadata lookups** run in the process that invokes `runpiper` and use that process's proxy and trust configuration. YAML `env` controls the target host.
- **Runtime** passes values through systemd `Environment=`. The optional `systemd.environment_file` takes precedence for duplicate keys. Explicit unsets become `UnsetEnvironment=` and also remove values supplied by the environment file. [systemd.exec](https://www.freedesktop.org/software/systemd/man/systemd.exec.html)

Use `path` to configure runtime `PATH` on Linux. `env.PATH` is invalid, including with a `null` value. A non-empty `path` is written as one line in `.path`, which the runner service reads at startup. With an empty resolved `path`, `apply` leaves the runner-generated `.path` in place.

`apply` manages `.env` as an empty regular file so stale entries cannot override the service environment. Put settings such as `LANG` in `defaults.env` if runners need them. Both managed files use mode `0644` and the runner's resolved user and group.

For private TLS roots, use trusted, root-owned CA paths on the target host with `SSL_CERT_FILE`, `SSL_CERT_DIR`, or `CURL_CA_BUNDLE` as appropriate. Set `NODE_EXTRA_CA_CERTS` for Node processes that need the CA bundle during runner setup or service execution.

## Replica Expansion

When `replicas` is set (`name` and `dir` are forbidden):
- Suffixes use fixed minimum 2-digit zero-padding (`01`..`99`, `100`...), so scaling past 99 never renames existing instances.
- `instance_id` = `<id>-<suffix>`, `group_id` = `<id>`, `runner_name` = `<name_prefix>-<suffix>`, `runner_dir` = `<base_dir>/<instance_id>`.

When `replicas` is omitted (`name_prefix` and `start_index` are forbidden):
- `instance_id` = `id`, `group_id` = `id`, `runner_name` = `name` (or `id`), `runner_dir` = `dir` (or `<base_dir>/<id>`).

## Package Acquisition & Mirrors

1. **Public GitHub Releases (default)**:
   - Reuses `<cache_dir>/actions-runner-linux-<arch>-<version>.tar.gz` when already present with a matching SHA256.
   - Resolves release metadata and upstream SHA256 from `api.github.com/repos/actions/runner/releases/...`.
   - If the GitHub API is rate-limited (`403`/`429`) or unreachable:
     - For `version: latest`, falls back to the unthrottled `https://github.com/actions/runner/releases/latest` redirect to resolve the latest version tag and download directly.
     - For pinned versions, falls back to the standard release download URL.
     - If no `sha256` is configured in YAML during fallback, `runpiper` emits a warning and downloads without an upstream SHA256 check.
2. **Custom intranet mirror (`download_url`)**:
   - Requires a pinned `version`; optionally configure `sha256`.
   - If the mirror requires authentication, set `RUNNER_DOWNLOAD_TOKEN` in the local `runpiper` process environment (passed to `curl -K -` via stdin and redacted from errors).
3. **Offline local package (`--tarball <path>`)**:
   - Verifies local SHA256 and target architecture compatibility, skips upload if already cached on target, otherwise streams atomically into `<cache_dir>`.

## Collision & Safety Checks

- Within each host: `instance_id` must be unique; no two `runner_dir` paths may equal or nest inside each other or overlap `cache_dir`; protected system paths (`/`, `/mnt`, `/etc`, `/usr`, `/var`, `/home`, `/root`, `/tmp`) are rejected.
- Across all hosts: `(target_url, lower(runner_name))` must be globally unique.
