package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/WeakNonsense/runpiper/internal/packaging"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "render-manifests:", err)
		os.Exit(1)
	}
}

func run() error {
	version := flag.String("version", "", "stable release version")
	repo := flag.String("repo", packaging.DefaultRepo, "GitHub release repository (owner/repo)")
	checksums := flag.String("checksums", "", "path to checksums.txt")
	homebrew := flag.String("homebrew-out", "", "output path for the Homebrew formula")
	scoop := flag.String("scoop-out", "", "output path for the Scoop manifest")
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected positional argument %q", flag.Arg(0))
	}
	if *version == "" || *checksums == "" {
		return errors.New("--version and --checksums are required")
	}
	if *homebrew == "" && *scoop == "" {
		return errors.New("at least one of --homebrew-out or --scoop-out is required")
	}

	input, err := os.ReadFile(*checksums)
	if err != nil {
		return err
	}
	manifests, err := packaging.Render(*version, *repo, bytes.NewReader(input))
	if err != nil {
		return err
	}
	for _, output := range []struct {
		path string
		data []byte
	}{
		{*homebrew, manifests.Homebrew},
		{*scoop, manifests.Scoop},
	} {
		if output.path != "" {
			if err := packaging.WriteFile(output.path, output.data); err != nil {
				return fmt.Errorf("write %q: %w", output.path, err)
			}
		}
	}
	return nil
}
