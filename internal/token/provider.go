package token

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"

	"golang.org/x/term"

	"github.com/WeakNonsense/runpiper/internal/config"
)

type Options struct {
	TokenStdin   bool
	Stdin        io.Reader
	Stdout       io.Writer
	IsTerminal   func() bool
	ReadPassword func() ([]byte, error)
}

type cacheKey struct {
	purpose   string
	targetURL string
}

type Provider struct {
	options   Options
	envToken  string
	hasEnv    bool
	mu        sync.Mutex
	tokens    map[cacheKey]string
	collected []string
}

func New(options Options) *Provider {
	if options.Stdin == nil {
		options.Stdin = os.Stdin
	}
	if options.Stdout == nil {
		options.Stdout = os.Stdout
	}
	file, hasFD := options.Stdin.(interface{ Fd() uintptr })
	if options.IsTerminal == nil {
		options.IsTerminal = func() bool { return hasFD && term.IsTerminal(int(file.Fd())) }
	}
	if options.ReadPassword == nil {
		options.ReadPassword = func() ([]byte, error) {
			if !hasFD {
				return nil, errors.New("token prompt requires a terminal file descriptor")
			}
			return term.ReadPassword(int(file.Fd()))
		}
	}
	envToken, hasEnv := os.LookupEnv("RUNNER_TOKEN")
	return &Provider{options: options, envToken: envToken, hasEnv: hasEnv, tokens: make(map[cacheKey]string)}
}

// Validate checks before mutating any target that the configured token source
// can supply distinctNeeded distinct tokens.
func (p *Provider) Validate(distinctNeeded int) error {
	if distinctNeeded <= 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	nonInteractive := p.options.TokenStdin || p.hasEnv
	if nonInteractive {
		if distinctNeeded > 1 {
			return singleTokenError()
		}
		return nil
	}
	if !p.options.IsTerminal() {
		return errors.New("a terminal is required; supply --token-stdin or RUNNER_TOKEN for a single token")
	}
	return nil
}

// Get returns the token for one purpose and target URL. distinctNeeded is the
// total number of distinct purpose/URL pairs in the planned operation.
func (p *Provider) Get(purpose, targetURL, uiURL string, distinctNeeded int) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	key := cacheKey{purpose: purpose, targetURL: config.NormalizeURL(targetURL)}
	nonInteractive := p.options.TokenStdin || p.hasEnv
	if nonInteractive && distinctNeeded > 1 {
		return "", singleTokenError()
	}
	if value, ok := p.tokens[key]; ok {
		return value, nil
	}
	if nonInteractive && len(p.tokens) != 0 {
		return "", singleTokenError()
	}

	var raw string
	var err error
	switch {
	case p.options.TokenStdin:
		raw, err = bufio.NewReader(p.options.Stdin).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
	case p.hasEnv:
		raw = p.envToken
	default:
		raw, err = p.prompt(purpose, uiURL)
	}
	if err != nil {
		return "", fmt.Errorf("read %s token: %w", purpose, err)
	}
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", fmt.Errorf("%s token is empty", purpose)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("%s token contains a line break or NUL", purpose)
	}
	p.tokens[key] = value
	if !slices.Contains(p.collected, value) {
		p.collected = append(p.collected, value)
	}
	return value, nil
}

func singleTokenError() error {
	return errors.New("--token-stdin and RUNNER_TOKEN support one distinct token; use an interactive terminal for multiple tokens")
}

func (p *Provider) prompt(purpose, uiURL string) (string, error) {
	if !p.options.IsTerminal() {
		return "", errors.New("a terminal is required; supply --token-stdin or RUNNER_TOKEN for a single token")
	}
	if _, err := fmt.Fprintf(p.options.Stdout, "Open %s\nEnter %s token: ", uiURL, purpose); err != nil {
		return "", err
	}
	value, err := p.options.ReadPassword()
	_, newlineErr := fmt.Fprintln(p.options.Stdout)
	return string(value), errors.Join(err, newlineErr)
}

func (p *Provider) Secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.collected)
}

func RemovalUIURLFromGitHubURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return ""
	}
	targetPath := strings.Trim(u.EscapedPath(), "/")
	if targetPath == "" {
		return ""
	}
	if !strings.Contains(targetPath, "/") {
		targetPath = "organizations/" + targetPath
	}
	return u.Scheme + "://" + u.Host + "/" + targetPath + "/settings/actions/runners"
}
