package packaging

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const checksums004 = `d0ee41b8437779e1333423e4d7d1dc906c2fa8f086e9a6c168e404aaed9f841a  runpiper_0.0.4_darwin_amd64.tar.gz
EB01D6CDB424F058F3EA7926F924F29DAA54B69AD3892E8704A64E6A963E0002  runpiper_0.0.4_darwin_arm64.tar.gz
2c0f6f39dbd2e57156f43b0c60605ea508716dd3fd9500446ad918344b4f120c  runpiper_0.0.4_linux_amd64.tar.gz
dd1b13f0ce2c63e3ee45cc4eeff52baf20c8d6560504225badc45e9394615270  runpiper_0.0.4_linux_arm64.tar.gz
6ec140c6d919f0b31d93c592a2b15270589e104f6b67068341a976ad7ca70e94  runpiper_0.0.4_windows_amd64.zip
0D9A6CCA5074CE88CCD549FCEABF24A7C57DBF965582DE9344CDA52217A16566  runpiper_0.0.4_windows_arm64.zip
`

const wantFormula = `class Runpiper < Formula
  desc "Deploy and manage bare-metal GitHub Actions self-hosted runners"
  homepage "https://github.com/WeakNonsense/runpiper"
  license "Apache-2.0"

  on_macos do
    on_arm do
      url "https://github.com/WeakNonsense/runpiper/releases/download/v0.0.4/runpiper_0.0.4_darwin_arm64.tar.gz"
      sha256 "eb01d6cdb424f058f3ea7926f924f29daa54b69ad3892e8704a64e6a963e0002"
    end
    on_intel do
      url "https://github.com/WeakNonsense/runpiper/releases/download/v0.0.4/runpiper_0.0.4_darwin_amd64.tar.gz"
      sha256 "d0ee41b8437779e1333423e4d7d1dc906c2fa8f086e9a6c168e404aaed9f841a"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/WeakNonsense/runpiper/releases/download/v0.0.4/runpiper_0.0.4_linux_arm64.tar.gz"
      sha256 "dd1b13f0ce2c63e3ee45cc4eeff52baf20c8d6560504225badc45e9394615270"
    end
    on_intel do
      url "https://github.com/WeakNonsense/runpiper/releases/download/v0.0.4/runpiper_0.0.4_linux_amd64.tar.gz"
      sha256 "2c0f6f39dbd2e57156f43b0c60605ea508716dd3fd9500446ad918344b4f120c"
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

const wantScoop = `{
  "version": "0.0.4",
  "description": "Deploy and manage bare-metal GitHub Actions self-hosted runners",
  "homepage": "https://github.com/WeakNonsense/runpiper",
  "license": "Apache-2.0",
  "architecture": {
    "64bit": {
      "url": "https://github.com/WeakNonsense/runpiper/releases/download/v0.0.4/runpiper_0.0.4_windows_amd64.zip",
      "hash": "6ec140c6d919f0b31d93c592a2b15270589e104f6b67068341a976ad7ca70e94",
      "extract_dir": "runpiper_0.0.4_windows_amd64"
    },
    "arm64": {
      "url": "https://github.com/WeakNonsense/runpiper/releases/download/v0.0.4/runpiper_0.0.4_windows_arm64.zip",
      "hash": "0d9a6cca5074ce88ccd549fceabf24a7c57dbf965582de9344cda52217a16566",
      "extract_dir": "runpiper_0.0.4_windows_arm64"
    }
  },
  "bin": "runpiper.exe",
  "checkver": {
    "github": "https://github.com/WeakNonsense/runpiper"
  },
  "autoupdate": {
    "architecture": {
      "64bit": {
        "url": "https://github.com/WeakNonsense/runpiper/releases/download/v$version/runpiper_$version_windows_amd64.zip",
        "extract_dir": "runpiper_$version_windows_amd64"
      },
      "arm64": {
        "url": "https://github.com/WeakNonsense/runpiper/releases/download/v$version/runpiper_$version_windows_arm64.zip",
        "extract_dir": "runpiper_$version_windows_arm64"
      }
    },
    "hash": {
      "url": "$baseurl/checksums.txt"
    }
  }
}
`

func TestRenderGolden(t *testing.T) {
	for _, tc := range []struct {
		name     string
		version  string
		checksum string
	}{
		{"LF", "0.0.4", checksums004},
		{"CRLF", "v0.0.4", strings.ReplaceAll(checksums004, "\n", "\r\n")},
		{"sha256sum variants", "0.0.4", "\n \t\n" + strings.NewReplacer(
			"  runpiper_0.0.4_darwin_amd64", " *runpiper_0.0.4_darwin_amd64",
			"  runpiper_0.0.4_darwin_arm64", "  ./runpiper_0.0.4_darwin_arm64",
			"  runpiper_0.0.4_linux_amd64", " *./runpiper_0.0.4_linux_amd64",
		).Replace(strings.TrimSuffix(checksums004, "\n"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Render(tc.version, DefaultRepo, strings.NewReader(tc.checksum))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(got.Homebrew, []byte("\n  version \"")) {
				t.Error("Homebrew formula declared a version explicitly")
			}
			if string(got.Homebrew) != wantFormula {
				t.Errorf("Homebrew formula:\n%s\nwant:\n%s", got.Homebrew, wantFormula)
			}
			if string(got.Scoop) != wantScoop {
				t.Errorf("Scoop manifest:\n%s\nwant:\n%s", got.Scoop, wantScoop)
			}
		})
	}
}

func TestRenderInvalidMetadata(t *testing.T) {
	for _, version := range []string{
		"0.0.5-rc.1", "0.0.4+build", "v0.0", "v01.0.4", "0.00.4", "0.0.04",
		"vv0.0.4", "0.0.4 ", "0.0.4\n", "",
	} {
		want := "invalid version " + strconv.Quote(version) + ":"
		if _, err := Render(version, DefaultRepo, strings.NewReader(checksums004)); err == nil ||
			!strings.Contains(err.Error(), want) {
			t.Errorf("Render with version %q returned %v, want error containing %q", version, err, want)
		}
	}
	for _, repo := range []string{
		"https://github.com/owner/repo", "owner/repo/extra", "owner/", "/repo",
		"owner/#{version}", "owner/repo\n", "./repo", "../repo", "owner/.", "owner/..", "",
		"owner/runpiper.git", "owner/runpiper.GIT",
	} {
		if _, err := Render("0.0.4", repo, strings.NewReader(checksums004)); err == nil ||
			!strings.Contains(err.Error(), "invalid repository") {
			t.Errorf("Render with repo %q returned %v, want invalid repository error", repo, err)
		}
	}
}

func TestRenderInvalidChecksums(t *testing.T) {
	firstLine, rest, _ := strings.Cut(checksums004, "\n")
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"short digest", firstLine[1:] + "\n" + rest, "malformed checksum on line 1"},
		{"long digest", "0" + checksums004, "malformed checksum on line 1"},
		{"non-hex digest", "z" + checksums004[1:], "malformed checksum on line 1"},
		{"missing filename", checksums004 + firstLine[:64] + "  \n", "malformed checksum on line 7"},
		{"missing separator", checksums004 + strings.Replace(firstLine, "  ", " ", 1), "malformed checksum on line 7"},
		{"unexpected line", checksums004 + "unexpected\n", "malformed checksum on line 7"},
		{"duplicate", checksums004 + firstLine, "duplicate checksum for runpiper_0.0.4_darwin_amd64.tar.gz"},
		{"duplicate with prefix", checksums004 + strings.Replace(firstLine, "  ", " *./", 1), "duplicate checksum for runpiper_0.0.4_darwin_amd64.tar.gz"},
		{"wrong release", strings.Replace(checksums004, "runpiper_0.0.4", "runpiper_0.0.5", 1), "missing checksum for runpiper_0.0.4_darwin_amd64.tar.gz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Render("0.0.4", DefaultRepo, strings.NewReader(tc.text)); err == nil ||
				!strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Render returned %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRenderRequiresEveryArchive(t *testing.T) {
	lines := strings.Split(strings.TrimSuffix(checksums004, "\n"), "\n")
	for i, line := range lines {
		_, name, _ := strings.Cut(line, "  ")
		t.Run(name, func(t *testing.T) {
			input := strings.Join(slices.Delete(slices.Clone(lines), i, i+1), "\n")
			if _, err := Render("0.0.4", DefaultRepo, strings.NewReader(input)); err == nil ||
				!strings.Contains(err.Error(), "missing checksum for "+name) {
				t.Fatalf("Render returned %v, want missing checksum for %s", err, name)
			}
		})
	}
}

func TestScoopRoundTrip(t *testing.T) {
	const repo = "Another-Owner/runpiper_fork"
	const homepage = "https://github.com/" + repo
	const base = homepage + "/releases/download/"
	got, err := Render("v0.0.4", repo, strings.NewReader(checksums004))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(got.Homebrew, []byte("homepage \""+homepage+"\"")) ||
		!bytes.Contains(got.Homebrew, []byte("url \""+base+"v0.0.4/runpiper_0.0.4_darwin_arm64.tar.gz\"")) {
		t.Errorf("Homebrew formula did not use the requested repository:\n%s", got.Homebrew)
	}

	var manifest scoopManifest
	decoder := json.NewDecoder(bytes.NewReader(got.Scoop))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected trailing JSON: %v", err)
	}
	if manifest.Version != "0.0.4" || manifest.Homepage != homepage || manifest.Bin != "runpiper.exe" ||
		!maps.Equal(manifest.Checkver, map[string]string{"github": homepage}) ||
		!maps.Equal(manifest.Autoupdate.Hash, map[string]string{"url": "$baseurl/checksums.txt"}) {
		t.Errorf("unexpected Scoop metadata: %+v", manifest)
	}
	wantArchitecture := map[string]scoopDownload{
		"64bit": {
			URL:        base + "v0.0.4/runpiper_0.0.4_windows_amd64.zip",
			Hash:       "6ec140c6d919f0b31d93c592a2b15270589e104f6b67068341a976ad7ca70e94",
			ExtractDir: "runpiper_0.0.4_windows_amd64",
		},
		"arm64": {
			URL:        base + "v0.0.4/runpiper_0.0.4_windows_arm64.zip",
			Hash:       "0d9a6cca5074ce88ccd549fceabf24a7c57dbf965582de9344cda52217a16566",
			ExtractDir: "runpiper_0.0.4_windows_arm64",
		},
	}
	wantAutoupdate := map[string]scoopDownload{
		"64bit": {URL: base + "v$version/runpiper_$version_windows_amd64.zip", ExtractDir: "runpiper_$version_windows_amd64"},
		"arm64": {URL: base + "v$version/runpiper_$version_windows_arm64.zip", ExtractDir: "runpiper_$version_windows_arm64"},
	}
	if !maps.Equal(manifest.Architecture, wantArchitecture) {
		t.Errorf("architecture = %+v, want %+v", manifest.Architecture, wantArchitecture)
	}
	if !maps.Equal(manifest.Autoupdate.Architecture, wantAutoupdate) {
		t.Errorf("autoupdate architecture = %+v, want %+v", manifest.Autoupdate.Architecture, wantAutoupdate)
	}

	var roundTrip bytes.Buffer
	encoder := json.NewEncoder(&roundTrip)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(manifest); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(roundTrip.Bytes(), got.Scoop) {
		t.Errorf("re-encoded Scoop manifest:\n%s\nwant:\n%s", roundTrip.Bytes(), got.Scoop)
	}
}

func TestWriteFileRenameFailureCleansUp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "existing-directory")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(target, []byte("manifest")); err == nil {
		t.Fatal("WriteFile replaced a directory")
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || !files[0].IsDir() || files[0].Name() != filepath.Base(target) {
		t.Fatalf("unexpected directory entries after failed write: %v", files)
	}
}

func TestRenderManifestsCLI(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "render-manifests")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", exe, "./cmd/render-manifests").CombinedOutput(); err != nil {
		t.Fatalf("build render-manifests: %v\n%s", err, out)
	}
	checksums := filepath.Join(dir, "checksums.txt")
	if err := os.WriteFile(checksums, []byte(checksums004), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := []string{"--version", "v0.0.4", "--checksums", checksums}

	checkOutput := func(t *testing.T, path, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("render-manifests wrote %s:\n%s\nwant:\n%s", path, got, want)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if mode := info.Mode().Perm(); mode != 0o644 {
				t.Errorf("%s mode = %#o, want 0o644", path, mode)
			}
		}
	}

	for _, tc := range []struct {
		name string
		flag string
		path string
		want string
	}{
		{"Homebrew only", "--homebrew-out", filepath.Join("homebrew", "Formula", "runpiper.rb"), wantFormula},
		{"Scoop only", "--scoop-out", filepath.Join("scoop", "bucket", "runpiper.json"), wantScoop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), tc.path)
			args := append(slices.Clone(valid), tc.flag, target)
			for _, overwrite := range []bool{false, true} {
				if overwrite {
					if err := os.WriteFile(target, []byte("old manifest"), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(target, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if out, err := exec.Command(exe, args...).CombinedOutput(); err != nil {
					t.Fatalf("render-manifests (overwrite=%t): %v\n%s", overwrite, err, out)
				}
				checkOutput(t, target, tc.want)
			}
		})
	}

	t.Run("both outputs with custom repository", func(t *testing.T) {
		const repo = "Another-Owner/runpiper_fork"
		dir := t.TempDir()
		homebrew := filepath.Join(dir, "Formula", "runpiper.rb")
		scoop := filepath.Join(dir, "bucket", "runpiper.json")
		args := append(slices.Clone(valid), "--repo", repo, "--homebrew-out", homebrew, "--scoop-out", scoop)
		if out, err := exec.Command(exe, args...).CombinedOutput(); err != nil {
			t.Fatalf("render-manifests: %v\n%s", err, out)
		}
		checkOutput(t, homebrew, strings.ReplaceAll(wantFormula, DefaultRepo, repo))
		checkOutput(t, scoop, strings.ReplaceAll(wantScoop, DefaultRepo, repo))
	})

	target := filepath.Join(dir, "missing-input", "runpiper.json")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no output", valid, "at least one of --homebrew-out or --scoop-out is required"},
		{"missing version", []string{"--checksums", checksums, "--scoop-out", target}, "--version and --checksums are required"},
		{"missing checksums", []string{"--version", "0.0.4", "--scoop-out", target}, "--version and --checksums are required"},
		{"unknown flag", []string{"--unexpected"}, "flag provided but not defined"},
		{"positional argument", append(slices.Clone(valid), "unexpected"), "unexpected positional argument"},
		{"unreadable checksums", []string{"--version", "0.0.4", "--checksums", target, "--scoop-out", target}, target},
		{"output directory", append(slices.Clone(valid), "--homebrew-out", dir), "write "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command(exe, tc.args...).Output()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("render-manifests returned %v, want a nonzero exit status", err)
			}
			if len(out) != 0 || !bytes.Contains(exitErr.Stderr, []byte(tc.want)) {
				t.Fatalf("render-manifests stdout=%q, stderr=%q, want an error containing %q on stderr", out, exitErr.Stderr, tc.want)
			}
		})
	}
}
