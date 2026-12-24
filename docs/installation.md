# Installation & Host Setup

`runpiper` runs on **Linux** and **macOS** as the control CLI (`amd64` / `arm64`) and manages **Linux** runner hosts running `systemd`.

## Install the CLI

### Option 1: `go install` (Linux & macOS)

Requires Go 1.26 or newer:

```bash
go install github.com/WeakNonsense/runpiper/cmd/runpiper@latest
# or pin a release: go install github.com/WeakNonsense/runpiper/cmd/runpiper@v0.0.1
runpiper version
```

Ensure `$(go env GOPATH)/bin` (or `GOBIN`) is on your `PATH`.

### Option 2: Prebuilt Release Archive (Linux)

Replace `VERSION` and `ARCH` (`amd64` or `arm64`) as needed:

```bash
VERSION=0.0.1
ARCH=amd64   # or arm64
PKG="runpiper_${VERSION}_linux_${ARCH}"

curl -fsSLO "https://github.com/WeakNonsense/runpiper/releases/download/v${VERSION}/${PKG}.tar.gz"
curl -fsSLO "https://github.com/WeakNonsense/runpiper/releases/download/v${VERSION}/checksums.txt"
sha256sum --ignore-missing -c checksums.txt

tar -xzf "${PKG}.tar.gz"
sudo install -m 0755 "${PKG}/runpiper" /usr/local/bin/runpiper
runpiper version
```

### Option 3: Prebuilt Release Archive (macOS)

Replace `VERSION` and `ARCH` (`arm64` for Apple Silicon, `amd64` for Intel):

```bash
VERSION=0.0.1
ARCH=arm64   # or amd64
PKG="runpiper_${VERSION}_darwin_${ARCH}"

curl -fsSLO "https://github.com/WeakNonsense/runpiper/releases/download/v${VERSION}/${PKG}.tar.gz"
curl -fsSLO "https://github.com/WeakNonsense/runpiper/releases/download/v${VERSION}/checksums.txt"
grep -F "  ${PKG}.tar.gz" checksums.txt | shasum -a 256 -c -

tar -xzf "${PKG}.tar.gz"
sudo install -m 0755 "${PKG}/runpiper" /usr/local/bin/runpiper
runpiper version
```

### Option 4: Build from Source

Requires Go 1.26+ and `golangci-lint` v2 (for `make check`):

```bash
git clone https://github.com/WeakNonsense/runpiper.git
cd runpiper
make check ARGS=-count=1
make build   # writes bin/runpiper, bin/runpiper-linux-amd64, bin/runpiper-linux-arm64
```

## Target Linux Host Prerequisites

Each managed Linux host requires:

- **OS & init**: Linux (`x64`, `arm64`, or `arm`) with `systemd`.
- **Standard utilities**: `sh`, `curl`, `tar`, `sha256sum`, `systemctl`, `journalctl`, and `runuser` (or `su`).
- **SSH access** (when `hosts.<name>.ssh` is used):
  - Key-based, non-interactive SSH (`BatchMode=yes`).
  - `runpiper` invokes the local `ssh` binary and inherits `~/.ssh/config` (`Host`, `User`, `Port`, `IdentityFile`, `ProxyJump`).
  - Control sockets are multiplexed under `/tmp/rp-*/%C`.
- **Privileges for mutating commands** (`apply`, `remove`, `service`, `clean`):
  - Either SSH directly as `root`, **or** log in as a regular user with passwordless sudo (`sudo -n`):
    ```sudoers
    deploy ALL=(root) NOPASSWD: ALL
    ```
  - Read-only `status` works without sudo when runner directories are readable; unreadable directories or `.runner` files are reported as `unreadable`.
- **Runner Linux user**:
  - Must be a non-root account (`user: root` is rejected).
  - Pre-create accounts (and add them to groups such as `docker` if needed), or pass `runpiper apply --create-users` to create missing users via `useradd -m -s /bin/bash`.
- **Local mode (`local: true`)**:
  - Run `runpiper` directly on the target Linux host (as `root` or a user with passwordless `sudo`). `local: true` is rejected on non-Linux hosts.
