package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

const (
	releasesAPI     = "https://api.github.com/repos/actions/runner/releases/"
	releasesWebBase = "https://github.com/actions/runner/releases/"
)

var (
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	digestPattern  = regexp.MustCompile(`^[[:xdigit:]]{64}$`)
	tarballArch    = regexp.MustCompile(`linux-(x64|arm64|arm)-`)
	tarballPattern = regexp.MustCompile(`^actions-runner-linux-(x64|arm64|arm)-([0-9]+\.[0-9]+\.[0-9]+)\.tar\.gz$`)
)

type ReleaseAsset struct {
	Version     string
	DownloadURL string
	SHA256      string
}

func tarballName(arch, version string) string {
	return "actions-runner-linux-" + arch + "-" + version + ".tar.gz"
}

func (m *Manager) resolveRelease(ctx context.Context, spec config.RunnerSpec) (ReleaseAsset, error) {
	endpoint := "latest"
	if spec.Version != "latest" {
		endpoint = "tags/v" + spec.Version
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesAPI+endpoint, nil)
	if err != nil {
		return ReleaseAsset{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "runpiper")
	client := m.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ReleaseAsset{}, ctx.Err()
		}
		return m.fallbackRelease(ctx, client, spec, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden {
		return m.fallbackRelease(ctx, client, spec, fmt.Errorf("GitHub Releases API: %s", resp.Status))
	}
	if resp.StatusCode != http.StatusOK {
		return ReleaseAsset{}, fmt.Errorf("GitHub Releases API: %s", resp.Status)
	}

	var release struct {
		Tag    string `json:"tag_name"`
		Body   string `json:"body"`
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&release); err != nil {
		return ReleaseAsset{}, fmt.Errorf("decode GitHub release: %w", err)
	}
	version := strings.TrimPrefix(release.Tag, "v")
	if !versionPattern.MatchString(version) || (spec.Version != "latest" && version != spec.Version) {
		return ReleaseAsset{}, fmt.Errorf("unexpected GitHub release tag %q", release.Tag)
	}
	base := tarballName(spec.Arch, version)
	for _, asset := range release.Assets {
		if asset.Name != base || asset.URL == "" {
			continue
		}
		digest, ok := strings.CutPrefix(asset.Digest, "sha256:")
		if !ok || !digestPattern.MatchString(digest) {
			digest = releaseBodyDigest(release.Body, spec.Arch)
		}
		if digest == "" && spec.SHA256 == "" {
			return ReleaseAsset{}, fmt.Errorf("GitHub release %s has no SHA256 for %s", release.Tag, base)
		}
		return ReleaseAsset{Version: version, DownloadURL: asset.URL, SHA256: strings.ToLower(digest)}, nil
	}
	return ReleaseAsset{}, fmt.Errorf("GitHub release %s has no %s asset", release.Tag, base)
}

func releaseBodyDigest(body, arch string) string {
	_, section, found := strings.Cut(body, "<!-- BEGIN SHA linux-"+arch+" -->")
	if !found {
		return ""
	}
	section, _, found = strings.Cut(section, "<!-- END SHA")
	if !found {
		return ""
	}
	for _, field := range strings.FieldsFunc(section, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n`|", r)
	}) {
		if digestPattern.MatchString(field) {
			return field
		}
	}
	return ""
}

func (m *Manager) fallbackRelease(ctx context.Context, client *http.Client, spec config.RunnerSpec, cause error) (ReleaseAsset, error) {
	version := spec.Version
	if version == "latest" {
		resolved, err := resolveLatestViaRedirect(ctx, client)
		if err != nil {
			return ReleaseAsset{}, fmt.Errorf("resolve latest runner version: %w (redirect fallback: %v)", cause, err)
		}
		version = resolved
	}
	if spec.SHA256 == "" {
		_, _ = fmt.Fprintf(m.stderr(), "warning: GitHub Releases API unavailable for v%s; downloading without an upstream SHA256\n", version)
	}
	return ReleaseAsset{
		Version: version, SHA256: strings.ToLower(spec.SHA256),
		DownloadURL: releasesWebBase + "download/v" + version + "/" + tarballName(spec.Arch, version),
	}, nil
}

func resolveLatestViaRedirect(ctx context.Context, base *http.Client) (string, error) {
	noRedirect := *base
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesWebBase+"latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "runpiper")
	resp, err := noRedirect.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return "", fmt.Errorf("expected redirect from %slatest, got %s", releasesWebBase, resp.Status)
	}
	location := strings.TrimSpace(resp.Header.Get("Location"))
	_, tag, found := strings.Cut(location, "/releases/tag/")
	if !found {
		return "", fmt.Errorf("unexpected redirect location %q", location)
	}
	version := strings.TrimPrefix(strings.TrimRight(tag, "/"), "v")
	if !versionPattern.MatchString(version) {
		return "", fmt.Errorf("unexpected redirect release tag %q", tag)
	}
	return version, nil
}

type localTarball struct {
	path, base, digest string
}

func readLocalTarball(filename string) (localTarball, error) {
	file, err := os.Open(filename)
	if err != nil {
		return localTarball{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return localTarball{}, err
	}
	if !info.Mode().IsRegular() {
		return localTarball{}, fmt.Errorf("tarball must be a regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return localTarball{}, err
	}
	return localTarball{path: filename, base: filepath.Base(filename), digest: hex.EncodeToString(hash.Sum(nil))}, nil
}

func (local localTarball) validate(spec config.RunnerSpec) error {
	if match := tarballArch.FindStringSubmatch(local.base); match != nil && match[1] != spec.Arch {
		return fmt.Errorf("tarball architecture %s differs from target architecture %s", match[1], spec.Arch)
	}
	if spec.SHA256 != "" && !strings.EqualFold(local.digest, spec.SHA256) {
		return fmt.Errorf("local tarball SHA256 mismatch: got %s, want %s", local.digest, spec.SHA256)
	}
	return nil
}

// EnsureTarball returns the verified target-side path. The spec architecture
// must be resolved before calling it.
func (m *Manager) EnsureTarball(ctx context.Context, t transport.Transport, spec config.RunnerSpec, filename string) (string, error) {
	var local localTarball
	if filename != "" {
		var err error
		local, err = readLocalTarball(filename)
		if err != nil {
			return "", err
		}
	}
	return m.ensureTarball(ctx, t, spec, local)
}

func (m *Manager) ensureTarball(ctx context.Context, t transport.Transport, spec config.RunnerSpec, local localTarball) (string, error) {
	if spec.Arch != "x64" && spec.Arch != "arm64" && spec.Arch != "arm" {
		return "", fmt.Errorf("unsupported runner architecture %q", spec.Arch)
	}
	if local.path != "" {
		if err := local.validate(spec); err != nil {
			return "", err
		}
		dest := path.Join(spec.CacheDir, local.base)
		hit, err := checkCached(ctx, t, dest, local.digest)
		if err != nil || hit {
			return dest, err
		}
		if err := t.UploadFile(ctx, local.path, dest, 0o644, true); err != nil {
			return "", err
		}
		return dest, execRoot(ctx, t, checksumScript+verifyUploadScript, dest, local.digest)
	}

	if spec.Version != "latest" && !versionPattern.MatchString(spec.Version) {
		return "", fmt.Errorf("invalid runner version %q", spec.Version)
	}
	if spec.DownloadURL != "" && spec.Version == "latest" {
		return "", fmt.Errorf("download_url requires a pinned version")
	}
	expected := strings.ToLower(spec.SHA256)
	if spec.Version != "latest" {
		dest := path.Join(spec.CacheDir, tarballName(spec.Arch, spec.Version))
		if hit, err := checkCached(ctx, t, dest, expected); err != nil || hit {
			return dest, err
		}
	}

	asset := ReleaseAsset{Version: spec.Version, SHA256: expected}
	if spec.DownloadURL != "" {
		asset.DownloadURL = strings.NewReplacer("{arch}", spec.Arch, "{version}", spec.Version).Replace(spec.DownloadURL)
		if expected == "" {
			_, _ = fmt.Fprintln(m.stderr(), "warning: custom runner download has no configured SHA256; recording the downloaded checksum")
		}
	} else {
		var err error
		asset, err = m.resolveRelease(ctx, spec)
		if err != nil {
			return "", err
		}
		if expected != "" {
			if asset.SHA256 != "" && asset.SHA256 != expected {
				return "", fmt.Errorf("configured SHA256 differs from GitHub release SHA256")
			}
			asset.SHA256 = expected
		}
	}
	dest := path.Join(spec.CacheDir, tarballName(spec.Arch, asset.Version))
	if spec.Version == "latest" || (asset.SHA256 != "" && asset.SHA256 != expected) {
		if hit, err := checkCached(ctx, t, dest, asset.SHA256); err != nil || hit {
			return dest, err
		}
	}
	req := transport.ExecRequest{
		Script: checksumScript + downloadScript, AsRoot: true,
		Args: []string{dest, strings.ToLower(asset.SHA256), asset.DownloadURL},
		Env:  make(map[string]string),
	}
	for key, value := range spec.Env {
		if isDownloadEnv(key) {
			req.Env[key] = value
		}
	}
	for _, key := range spec.UnsetEnv {
		if isDownloadEnv(key) {
			req.UnsetEnv = append(req.UnsetEnv, key)
		}
	}
	if raw := os.Getenv("RUNNER_DOWNLOAD_TOKEN"); spec.DownloadURL != "" && raw != "" {
		auth, err := transport.BuildCurlAuthConfig(raw)
		if err != nil {
			return "", err
		}
		req.Stdin = strings.NewReader(auth)
		req.Redact = []string{raw}
		req.Args = append(req.Args, "auth")
	}
	_, err := t.Exec(ctx, req)
	return dest, err
}

func isDownloadEnv(key string) bool {
	switch key {
	case "http_proxy", "https_proxy", "all_proxy", "no_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE":
		return true
	default:
		return false
	}
}

const checksumScript = `set -eu
dest=$1
expected=$2
dir=${dest%/*}
base=${dest##*/}
prepare_cache() {
	[ "$(realpath -m -- "$dir")" = "$dir" ]
	mkdir -p -- "$dir"
	[ -d "$dir" ] && [ ! -L "$dir" ]
	chmod 0755 -- "$dir"
}
digest_file() {
	sum=$(sha256sum < "$1") || return 1
	printf '%s\n' "${sum%% *}"
}
write_checksum() {
	part=$(mktemp -- "$dir/.$base.sha256.part.XXXXXXXX")
	( trap 'rm -f -- "$part"' EXIT
		printf '%s\n' "$1" > "$part" &&
		chmod 0644 -- "$part" &&
		mv -fT -- "$part" "$dest.sha256"
	)
}
`

const checkCacheScript = `
prepare_cache
[ -f "$dest" ] && [ ! -L "$dest" ] || exit 0
recorded=
if [ -f "$dest.sha256" ] && [ ! -L "$dest.sha256" ]; then
	{ IFS=' ' read -r recorded rest || :; } < "$dest.sha256"
fi
[ -n "$expected" ] || expected=$(printf '%s' "$recorded" | tr 'A-F' 'a-f')
[ -n "$expected" ] || exit 0
actual=$(digest_file "$dest")
[ "$actual" = "$expected" ] || exit 0
chmod 0644 -- "$dest"
if [ "$recorded" = "$actual" ]; then chmod 0644 -- "$dest.sha256"; else write_checksum "$actual"; fi
printf 'hit\n'
`

const verifyUploadScript = `
actual=$(digest_file "$dest")
if [ "$actual" != "$expected" ]; then
	printf 'uploaded runner tarball SHA256 mismatch\n' >&2
	exit 1
fi
write_checksum "$actual"
`

const downloadScript = `
prepare_cache
part=$(mktemp -- "$dir/.$base.part.XXXXXXXX")
trap 'rm -f -- "$part"' EXIT
trap 'exit 1' HUP INT TERM
url=$3
if [ "${4:-}" = auth ]; then set -- -K -; else set --; fi
curl -q -fsSL --connect-timeout 30 --speed-limit 1024 --speed-time 60 --globoff --proto '=http,https' --proto-redir '=http,https' "$@" -o "$part" -- "$url"
actual=$(digest_file "$part")
if [ -n "$expected" ] && [ "$actual" != "$expected" ]; then
	printf 'downloaded runner tarball SHA256 mismatch\n' >&2
	exit 1
fi
chmod 0644 -- "$part"
mv -fT -- "$part" "$dest"
write_checksum "$actual"
`

func checkCached(ctx context.Context, t transport.Transport, dest, digest string) (bool, error) {
	res, err := t.Exec(ctx, transport.ExecRequest{
		Script: checksumScript + checkCacheScript, Args: []string{dest, digest}, AsRoot: true,
	})
	return strings.TrimSpace(res.Stdout) == "hit", err
}

func execRoot(ctx context.Context, t transport.Transport, script string, args ...string) error {
	_, err := t.Exec(ctx, transport.ExecRequest{Script: script, Args: args, AsRoot: true})
	return err
}
