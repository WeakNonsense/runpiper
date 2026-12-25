# Installation & Host Setup

`runpiper` runs on **Linux**, **macOS**, and **Windows** as the control CLI (`amd64` / `arm64`) and manages **Linux** runner hosts running `systemd`.

## Install the CLI

### Option 1: Homebrew (macOS & Linux)

```bash
brew install WeakNonsense/tap/runpiper
runpiper version
```

To upgrade, run `brew upgrade runpiper`.

### Option 2: Scoop (Windows)

```powershell
scoop bucket add weaknonsense https://github.com/WeakNonsense/scoop-bucket
scoop install weaknonsense/runpiper
runpiper version
```

To upgrade, run `scoop update; scoop update runpiper`.

### Option 3: `go install` (Linux, macOS & Windows)

Requires Go 1.26 or newer:

```bash
go install github.com/WeakNonsense/runpiper/cmd/runpiper@latest
# or pin a release: go install github.com/WeakNonsense/runpiper/cmd/runpiper@v0.0.1
runpiper version
```

Add the `bin` directory under `go env GOPATH` to your `PATH` (`GOPATH/bin` on Linux and macOS, `GOPATH\bin` on Windows). If you set `GOBIN`, add that directory instead.

### Option 4: Prebuilt Release Archive (Linux)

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

### Option 5: Prebuilt Release Archive (macOS)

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

### Option 6: Prebuilt Release Archive (Windows / PowerShell)

Set `$version` to the release version and `$arch` to `amd64` or `arm64`.

```powershell
$version = '0.0.1'
$arch = 'amd64'
$pkg = "runpiper_${version}_windows_${arch}"
$archive = "$pkg.zip"
$release = "https://github.com/WeakNonsense/runpiper/releases/download/v$version"

Invoke-WebRequest -UseBasicParsing "$release/$archive" -OutFile $archive
Invoke-WebRequest -UseBasicParsing "$release/checksums.txt" -OutFile checksums.txt

$entry = Get-Content checksums.txt | Where-Object { $_.EndsWith("  $archive") }
if (-not $entry) { throw "No checksum listed for $archive" }
$expected = ($entry -split '  ', 2)[0].ToLowerInvariant()
$actual = (Get-FileHash -LiteralPath $archive -Algorithm SHA256).Hash.ToLowerInvariant()
if ($actual -ne $expected) { throw "SHA256 mismatch for $archive" }

Expand-Archive -LiteralPath $archive -DestinationPath .
& ".\$pkg\runpiper.exe" version
```

Add the extracted directory containing `runpiper.exe` to your user `PATH` to run `runpiper` from any directory.

### Option 7: Build from Source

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
  - On Linux and macOS, `runpiper` invokes `ssh`, reads `~/.ssh/config`, and uses ControlMaster sockets under `/tmp/rp-*/%C`. SSH settings such as `Host`, `User`, `Port`, `IdentityFile`, and `ProxyJump` come from the local OpenSSH configuration.
  - On Windows, install or enable the built-in OpenSSH Client (`ssh.exe`). It reads `%USERPROFILE%\.ssh\config`. `runpiper` opens direct connections with `ControlMaster=no`, `ControlPersist=no`, and `ControlPath=none`.
  - Interactive token prompts work in Windows Terminal, PowerShell, and CMD. In Git Bash with mintty, use `--token-stdin` or `RUNNER_TOKEN`.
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
  - Run `runpiper` directly on the target Linux host (as `root` or a user with passwordless `sudo`). macOS and Windows reject `local: true`.
