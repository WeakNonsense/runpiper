package packaging

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	DefaultRepo = "WeakNonsense/runpiper"
	description = "Deploy and manage bare-metal GitHub Actions self-hosted runners"
	license     = "Apache-2.0"
)

var (
	stableVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	checksumLine  = regexp.MustCompile(`^([0-9a-fA-F]{64}) [ *](?:\./)?([A-Za-z0-9_.-]+)$`)
)

type Manifests struct {
	Homebrew []byte
	Scoop    []byte
}

// Render validates the release metadata and renders both package manifests.
func Render(rawVersion, repo string, checksums io.Reader) (Manifests, error) {
	version := strings.TrimPrefix(rawVersion, "v")
	if !stableVersion.MatchString(version) {
		return Manifests{}, fmt.Errorf("invalid version %q: expected stable SemVer", rawVersion)
	}
	owner, name, _ := strings.Cut(repo, "/")
	if !repoPattern.MatchString(repo) || owner == "." || owner == ".." ||
		name == "." || name == ".." || strings.HasSuffix(strings.ToLower(name), ".git") {
		return Manifests{}, fmt.Errorf("invalid repository %q: expected owner/repo", repo)
	}

	hashes, err := parseChecksums(checksums)
	if err != nil {
		return Manifests{}, err
	}
	for _, platform := range []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64", "windows_amd64", "windows_arm64"} {
		name := archiveName(version, platform)
		if _, ok := hashes[name]; !ok {
			return Manifests{}, fmt.Errorf("missing checksum for %s", name)
		}
	}

	homepage := "https://github.com/" + repo
	scoop, err := renderScoop(homepage, version, hashes)
	if err != nil {
		return Manifests{}, err
	}
	return Manifests{
		Homebrew: renderHomebrew(homepage, version, hashes),
		Scoop:    scoop,
	}, nil
}

func parseChecksums(input io.Reader) (map[string]string, error) {
	hashes := make(map[string]string)
	scanner := bufio.NewScanner(input)
	for line := 1; scanner.Scan(); line++ {
		entry := scanner.Text()
		if strings.TrimSpace(entry) == "" {
			continue
		}
		fields := checksumLine.FindStringSubmatch(entry)
		if fields == nil || fields[2] == "." || fields[2] == ".." {
			return nil, fmt.Errorf("malformed checksum on line %d: expected a SHA256 and archive filename", line)
		}
		name := fields[2]
		if _, ok := hashes[name]; ok {
			return nil, fmt.Errorf("duplicate checksum for %s on line %d", name, line)
		}
		hashes[name] = strings.ToLower(fields[1])
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read checksums: %w", err)
	}
	return hashes, nil
}

func archiveName(version, platform string) string {
	ext := ".tar.gz"
	if strings.HasPrefix(platform, "windows_") {
		ext = ".zip"
	}
	return "runpiper_" + version + "_" + platform + ext
}

func downloadBase(homepage, version string) string {
	return homepage + "/releases/download/v" + version + "/"
}

const formula = `class Runpiper < Formula
  desc %q
  homepage %q
  license %q

  on_macos do
    on_arm do
      url %q
      sha256 %q
    end
    on_intel do
      url %q
      sha256 %q
    end
  end

  on_linux do
    on_arm do
      url %q
      sha256 %q
    end
    on_intel do
      url %q
      sha256 %q
    end
  end

  def install
    bin.install "runpiper"
  end

  test do
    assert_equal "runpiper v#{version}", shell_output("#{bin}/runpiper version").strip
  end
end
`

func renderHomebrew(homepage, version string, hashes map[string]string) []byte {
	base := downloadBase(homepage, version)
	darwinARM := archiveName(version, "darwin_arm64")
	darwinAMD := archiveName(version, "darwin_amd64")
	linuxARM := archiveName(version, "linux_arm64")
	linuxAMD := archiveName(version, "linux_amd64")
	return fmt.Appendf(nil, formula, description, homepage, license,
		base+darwinARM, hashes[darwinARM],
		base+darwinAMD, hashes[darwinAMD],
		base+linuxARM, hashes[linuxARM],
		base+linuxAMD, hashes[linuxAMD],
	)
}

type scoopDownload struct {
	URL        string `json:"url"`
	Hash       string `json:"hash,omitempty"`
	ExtractDir string `json:"extract_dir"`
}

type scoopAutoupdate struct {
	Architecture map[string]scoopDownload `json:"architecture"`
	Hash         map[string]string        `json:"hash"`
}

type scoopManifest struct {
	Version      string                   `json:"version"`
	Description  string                   `json:"description"`
	Homepage     string                   `json:"homepage"`
	License      string                   `json:"license"`
	Architecture map[string]scoopDownload `json:"architecture"`
	Bin          string                   `json:"bin"`
	Checkver     map[string]string        `json:"checkver"`
	Autoupdate   scoopAutoupdate          `json:"autoupdate"`
}

func scoopDownloads(homepage, version string, hashes map[string]string) map[string]scoopDownload {
	base := downloadBase(homepage, version)
	amd64 := archiveName(version, "windows_amd64")
	arm64 := archiveName(version, "windows_arm64")
	return map[string]scoopDownload{
		"64bit": {URL: base + amd64, Hash: hashes[amd64], ExtractDir: strings.TrimSuffix(amd64, ".zip")},
		"arm64": {URL: base + arm64, Hash: hashes[arm64], ExtractDir: strings.TrimSuffix(arm64, ".zip")},
	}
}

func renderScoop(homepage, version string, hashes map[string]string) ([]byte, error) {
	manifest := scoopManifest{
		Version:      version,
		Description:  description,
		Homepage:     homepage,
		License:      license,
		Architecture: scoopDownloads(homepage, version, hashes),
		Bin:          "runpiper.exe",
		Checkver:     map[string]string{"github": homepage},
		Autoupdate: scoopAutoupdate{
			Architecture: scoopDownloads(homepage, "$version", nil),
			Hash:         map[string]string{"url": "$baseurl/checksums.txt"},
		},
	}
	var output bytes.Buffer
	encoder := json.NewEncoder(&output)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(manifest); err != nil {
		return nil, fmt.Errorf("encode Scoop manifest: %w", err)
	}
	return output.Bytes(), nil
}

// WriteFile replaces an output using a temporary file in the same directory.
func WriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".render-manifests-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temp.Name()) }()

	_, writeErr := temp.Write(data)
	chmodErr := temp.Chmod(0o644)
	// Close the temporary file before renaming it on Windows.
	closeErr := temp.Close()
	if writeErr != nil {
		return writeErr
	}
	if chmodErr != nil {
		return chmodErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(temp.Name(), path)
}
