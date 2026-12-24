# runpiper

`runpiper` is a single-binary Go CLI for declaratively deploying and managing bare-metal **GitHub Actions self-hosted runners** on Linux via SSH or locally.

- **GitHub.com & GHES**: supports `org`, `repo`, and `enterprise` scopes across multiple hosts.
- **Agentless**: reuses local `~/.ssh/config` with ControlMaster multiplexing, or runs locally with `local: true`.
- **Zero long-lived PATs**: uses one-time registration/removal tokens reused across hosts per target URL.
- **Managed systemd units**: renders isolated `runpiper-<instance_id>.service` units with crash-safe convergence.

## Installation

### `go install` (Go 1.26+)

```bash
go install github.com/WeakNonsense/runpiper/cmd/runpiper@latest
# or pin a release: ...@v0.0.1
```

### Prebuilt Binaries (Linux & macOS)

Download the `.tar.gz` archive for your platform (`linux`/`darwin`, `amd64`/`arm64`) and `checksums.txt` from [GitHub Releases](https://github.com/WeakNonsense/runpiper/releases). See [Installation & Host Setup](docs/installation.md) for platform commands, SHA256 verification, and target host prerequisites.

### Build from Source

```bash
make check ARGS=-count=1
make build
```

## Quick Start

1. Copy [`config/config.example.yaml`](config/config.example.yaml) to `config/config.yaml` and edit your platforms, hosts, and runners.
2. Validate locally and preview changes:

   ```bash
   runpiper validate
   runpiper status
   runpiper apply --dry-run
   ```

3. Deploy (you will be prompted once per target URL for a short-lived registration token):

   ```bash
   runpiper apply
   runpiper status
   ```

## Documentation

| Document | Scope |
| --- | --- |
| [Installation & Host Setup](docs/installation.md) | Linux/macOS binary install, `go install`, source builds, SSH & `sudo` prerequisites |
| [Configuration Reference](docs/configuration.md) | `config/config.yaml` schema, inheritance, `replicas`, offline/mirror packages, validation rules |
| [CLI & Operations Reference](docs/cli.md) | All commands, flags, exit codes, scaling, `--reconfigure`, orphan removal, and `clean` |
| [Security & Trust Boundaries](docs/security.md) | User/host isolation, token handling, systemd ownership/recovery, and path/symlink guards |
