# runpiper

`runpiper` is a single-binary Go CLI for declaratively deploying and managing bare-metal **GitHub Actions self-hosted runners** on Linux via SSH or locally.

- **GitHub.com & GHES**: supports `org`, `repo`, and `enterprise` scopes across multiple hosts.
- **Agentless**: uses local OpenSSH with ControlMaster multiplexing on Linux and macOS and direct connections on Windows. On Linux, `local: true` runs directly on the target host.
- **Zero long-lived PATs**: uses one-time registration/removal tokens reused across hosts per target URL.
- **Managed systemd units**: renders isolated `runpiper-<instance_id>.service` units with crash-safe convergence.

## Installation

### Homebrew (macOS & Linux)

```bash
brew install WeakNonsense/tap/runpiper
```

### Scoop (Windows)

```powershell
scoop bucket add weaknonsense https://github.com/WeakNonsense/scoop-bucket
scoop install weaknonsense/runpiper
```

### `go install` (Go 1.26+)

```bash
go install github.com/WeakNonsense/runpiper/cmd/runpiper@latest
# or pin a release: ...@v0.0.1
```

### Prebuilt Binaries (Linux, macOS & Windows)

Download the archive for your architecture (`amd64` or `arm64`) and `checksums.txt`. Linux and macOS use `.tar.gz` archives, and Windows uses `.zip`. [GitHub Releases](https://github.com/WeakNonsense/runpiper/releases) · [Installation & Host Setup](docs/installation.md)

### Build from Source

```bash
make check ARGS=-count=1
make build
```

## Quick Start

1. Copy [`config/config.example.yaml`](config/config.example.yaml) to `config/config.yaml` and edit your platforms, hosts, and runners.
2. Validate locally, check target host readiness, and preview changes:

   ```bash
   runpiper validate
   runpiper doctor
   runpiper status
   runpiper apply --dry-run
   ```

   `doctor` checks the target hosts without changing them. Use `--skip-network` to keep the checks on the host and skip HTTP probes.

3. Deploy (you will be prompted once per target URL for a short-lived registration token):

   ```bash
   runpiper apply
   runpiper status
   ```

## Documentation

| Document | Scope |
| --- | --- |
| [Installation & Host Setup](docs/installation.md) | Homebrew, Scoop, prebuilt binaries, `go install`, source builds, SSH & `sudo` prerequisites |
| [Configuration Reference](docs/configuration.md) | `config/config.yaml` schema, inheritance, `replicas`, offline/mirror packages, validation rules |
| [CLI & Operations Reference](docs/cli.md) | All commands, flags, exit codes, scaling, `--reconfigure`, orphan removal, and `clean` |
| [Security & Trust Boundaries](docs/security.md) | User/host isolation, token handling, systemd ownership/recovery, and path/symlink guards |
