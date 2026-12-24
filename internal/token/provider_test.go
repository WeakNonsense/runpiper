package token

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestNonInteractiveTokenReuse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		useStdin bool
		input    string
	}{
		{"stdin", true, " stdin-secret\r\n"},
		{"stdin without newline", true, "stdin-secret"},
		{"env", false, "stdin-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.input
			if tc.useStdin {
				env = "ignored-env"
			}
			t.Setenv("RUNNER_TOKEN", env)
			stdin := strings.NewReader(tc.input)
			p := New(Options{
				TokenStdin: tc.useStdin, Stdin: stdin,
				IsTerminal: func() bool { t.Fatal("TTY should not be consulted"); return false },
			})
			for _, url := range []string{"https://GitHub.com/Team/", " https://github.com/team/// "} {
				got, err := p.Get("registration", url, "ignored", 1)
				if err != nil || got != "stdin-secret" {
					t.Fatalf("Get(%q) = %q, %v", url, got, err)
				}
			}
			if !tc.useStdin && stdin.Len() != len(tc.input) {
				t.Fatal("env token unexpectedly read stdin")
			}
			if _, err := p.Get("removal", "https://github.com/team", "ignored", 1); err == nil {
				t.Fatal("reused the single token for a different purpose")
			}
			if got := p.Secrets(); !slices.Equal(got, []string{"stdin-secret"}) {
				t.Fatalf("Secrets = %q", got)
			}
		})
	}
}

func TestRejectMultipleNonInteractiveTokensBeforeReading(t *testing.T) {
	t.Setenv("RUNNER_TOKEN", "env-secret")
	for _, useStdin := range []bool{false, true} {
		stdin := strings.NewReader("stdin-secret\n")
		size := stdin.Len()
		p := New(Options{TokenStdin: useStdin, Stdin: stdin})
		got, err := p.Get("registration", "https://github.com/team", "", 2)
		if err == nil || got != "" || stdin.Len() != size || len(p.Secrets()) != 0 {
			t.Fatalf("Get with distinctNeeded=2 and TokenStdin=%t = %q, %v", useStdin, got, err)
		}
	}
}

func TestRejectEmptyTokens(t *testing.T) {
	t.Run("env", func(t *testing.T) {
		t.Setenv("RUNNER_TOKEN", "")
		p := New(Options{})
		if _, err := p.Get("removal", "https://github.com/team", "", 1); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("empty env token error = %v", err)
		}
	})
	t.Run("stdin", func(t *testing.T) {
		t.Setenv("RUNNER_TOKEN", "ignored")
		for _, raw := range []string{"", " \r\n"} {
			p := New(Options{TokenStdin: true, Stdin: strings.NewReader(raw)})
			if _, err := p.Get("removal", "https://github.com/team", "", 1); err == nil || !strings.Contains(err.Error(), "empty") {
				t.Fatalf("empty stdin token error = %v", err)
			}
		}
	})
	t.Run("TTY", func(t *testing.T) {
		unsetTokenEnv(t)
		p := New(Options{
			Stdout: &bytes.Buffer{}, IsTerminal: func() bool { return true },
			ReadPassword: func() ([]byte, error) { return []byte(" "), nil },
		})
		if _, err := p.Get("removal", "https://github.com/team", "https://github.com/settings", 1); err == nil || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("empty TTY token error = %v", err)
		}
	})
}

func TestInteractivePromptCachesPerPurposeAndNormalizedURL(t *testing.T) {
	unsetTokenEnv(t)
	var stdout bytes.Buffer
	responses := []string{"registration-secret", "removal-secret", "other-registration-secret"}
	var reads int
	p := New(Options{
		Stdin: strings.NewReader(""), Stdout: &stdout, IsTerminal: func() bool { return true },
		ReadPassword: func() ([]byte, error) {
			if reads >= len(responses) {
				return nil, errors.New("unexpected password prompt")
			}
			value := responses[reads]
			reads++
			return []byte(value), nil
		},
	})
	for _, tc := range []struct {
		purpose, targetURL, uiURL, want string
	}{
		{"registration", "https://github.com/Team", "https://github.com/organizations/Team/settings/actions/runners/new", responses[0]},
		{"registration", " https://GITHUB.COM/team/ ", "https://cached.invalid/", responses[0]},
		{"removal", "https://github.com/Team", "https://github.com/organizations/Team/settings/actions/runners", responses[1]},
		{"registration", "https://github.com/Other", "https://github.com/organizations/Other/settings/actions/runners/new", responses[2]},
	} {
		got, err := p.Get(tc.purpose, tc.targetURL, tc.uiURL, 3)
		if err != nil || got != tc.want {
			t.Fatalf("Get(%q, %q) = %q, %v; want %q", tc.purpose, tc.targetURL, got, err, tc.want)
		}
	}
	prompt := stdout.String()
	if reads != 3 || strings.Count(prompt, "Open ") != 3 || strings.Contains(prompt, "cached.invalid") ||
		!strings.Contains(prompt, "https://github.com/organizations/Team/settings/actions/runners/new\nEnter registration token: ") ||
		!strings.Contains(prompt, "\nEnter removal token: ") {
		t.Fatalf("unexpected output after %d prompts: %q", reads, prompt)
	}
	for _, value := range responses {
		if strings.Contains(prompt, value) {
			t.Fatal("prompt exposed a token")
		}
	}
	secrets := p.Secrets()
	if !slices.Equal(secrets, responses) {
		t.Fatalf("Secrets = %q; want %q", secrets, responses)
	}
	secrets[0] = "changed"
	if !slices.Equal(p.Secrets(), responses) {
		t.Fatal("Secrets exposed the provider's slice")
	}
}

func TestGetWithoutTokenSource(t *testing.T) {
	unsetTokenEnv(t)
	var stdout bytes.Buffer
	p := New(Options{Stdin: strings.NewReader(""), Stdout: &stdout})
	if _, err := p.Get("registration", "https://github.com/team", "", 1); err == nil ||
		!strings.Contains(err.Error(), "terminal is required") || stdout.Len() != 0 {
		t.Fatalf("missing token source error = %v, prompt = %q", err, stdout.String())
	}
}

func TestValidate(t *testing.T) {
	t.Run("zero needed always succeeds", func(t *testing.T) {
		unsetTokenEnv(t)
		p := New(Options{Stdin: strings.NewReader(""), IsTerminal: func() bool { return false }})
		if err := p.Validate(0); err != nil {
			t.Fatalf("Validate(0) = %v", err)
		}
	})
	t.Run("non-interactive single succeeds and multiple fails", func(t *testing.T) {
		t.Setenv("RUNNER_TOKEN", "secret")
		for _, useStdin := range []bool{false, true} {
			p := New(Options{
				TokenStdin: useStdin,
				Stdin:      strings.NewReader("stdin-secret\n"),
				IsTerminal: func() bool { t.Fatal("TTY should not be checked in non-interactive mode"); return false },
			})
			if err := p.Validate(1); err != nil {
				t.Fatalf("Validate(1) TokenStdin=%t = %v", useStdin, err)
			}
			if err := p.Validate(2); err == nil || !strings.Contains(err.Error(), "one distinct token") {
				t.Fatalf("Validate(2) TokenStdin=%t = %v", useStdin, err)
			}
		}
	})
	t.Run("interactive requires TTY", func(t *testing.T) {
		unsetTokenEnv(t)
		nonTTY := New(Options{Stdin: strings.NewReader(""), IsTerminal: func() bool { return false }})
		if err := nonTTY.Validate(1); err == nil || !strings.Contains(err.Error(), "terminal is required") {
			t.Fatalf("Validate(1) without TTY = %v", err)
		}
		tty := New(Options{Stdin: strings.NewReader(""), IsTerminal: func() bool { return true }})
		if err := tty.Validate(3); err != nil {
			t.Fatalf("Validate(3) with TTY = %v", err)
		}
	})
}

func TestRemovalUIURLFromGitHubURL(t *testing.T) {
	for input, want := range map[string]string{
		" https://github.com/Org/ ":                       "https://github.com/organizations/Org/settings/actions/runners",
		"https://github.com/Owner/Repo?query=1#fragment":  "https://github.com/Owner/Repo/settings/actions/runners",
		"https://ghe.example.com:8443/enterprises/MyOrg/": "https://ghe.example.com:8443/enterprises/MyOrg/settings/actions/runners",
		"https://ghe.example.com/Org%2DOne":               "https://ghe.example.com/organizations/Org%2DOne/settings/actions/runners",
		"https://github.com/":                             "",
		"github.com/Org":                                  "",
		"https://account:password@github.com/Org":         "",
		"": "",
	} {
		if got := RemovalUIURLFromGitHubURL(input); got != want {
			t.Errorf("RemovalUIURLFromGitHubURL(%q) = %q; want %q", input, got, want)
		}
	}
}

func unsetTokenEnv(t *testing.T) {
	t.Helper()
	t.Setenv("RUNNER_TOKEN", "")
	if err := os.Unsetenv("RUNNER_TOKEN"); err != nil {
		t.Fatal(err)
	}
}
