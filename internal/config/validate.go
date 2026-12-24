package config

import (
	"fmt"
	"maps"
	"math"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	identifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	accountPattern    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	versionPattern    = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	sha256Pattern     = regexp.MustCompile(`^[A-Fa-f0-9]{64}$`)
	envKeyPattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (h rawHost) validate(name string) error {
	if !identifierPattern.MatchString(name) {
		return fmt.Errorf("invalid host key %q", name)
	}
	if h.SSH != nil && (*h.SSH == "" || strings.HasPrefix(*h.SSH, "-") || hasSpaceOrControl(*h.SSH)) {
		return fmt.Errorf("invalid ssh destination")
	}
	if h.Local == (h.SSH != nil) {
		return fmt.Errorf("set exactly one of local: true or ssh")
	}
	if h.Local && (h.Port != nil || h.SSHOptions != nil) {
		return fmt.Errorf("local hosts cannot set port or ssh_options")
	}
	if h.Port != nil && (*h.Port < 1 || *h.Port > 65535) {
		return fmt.Errorf("port must be in [1, 65535]")
	}
	for i, option := range h.SSHOptions {
		if option == nil || *option == "" || hasControl(*option) {
			return fmt.Errorf("invalid ssh_options[%d]", i)
		}
	}
	return h.rawSettings.validate()
}

func (p rawPlatform) validate() (string, error) {
	host := p.Host
	if scheme, rest, ok := strings.Cut(host, "://"); ok && isHTTPScheme(scheme) {
		host = rest
	}
	host = strings.TrimRight(host, "/")
	if host == "" || hasSpaceOrControl(host) || strings.Contains(host, "/") {
		return "", fmt.Errorf("invalid platform host")
	}
	origin, err := url.Parse("https://" + host)
	if err != nil || origin.Host != host || origin.Hostname() == "" {
		return "", fmt.Errorf("invalid platform host")
	}
	if _, err := p.rawRelease.validate(); err != nil {
		return "", err
	}
	return host, validateEnv(p.Env)
}

func (r rawRelease) validate() (string, error) {
	version := valueOr(r.Version, "")
	if version != "latest" {
		version = strings.TrimPrefix(version, "v")
		if !versionPattern.MatchString(version) {
			return "", fmt.Errorf("version must be latest or a major.minor.patch version")
		}
	}
	if r.DownloadURL != nil {
		if version == "latest" {
			return "", fmt.Errorf("download_url requires a pinned version")
		}
		template := strings.NewReplacer("{arch}", "x64", "{version}", version).Replace(*r.DownloadURL)
		u, err := url.Parse(template)
		if err != nil || !isHTTPScheme(u.Scheme) || u.Hostname() == "" || hasSpaceOrControl(template) {
			return "", fmt.Errorf("download_url must be an HTTP(S) URL without whitespace or control characters")
		}
	}
	if r.SHA256 != nil && !sha256Pattern.MatchString(*r.SHA256) {
		return "", fmt.Errorf("sha256 must contain 64 hex characters")
	}
	return version, nil
}

func isHTTPScheme(scheme string) bool {
	return strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
}

func (s rawSettings) validate() error {
	if err := validateAbsolutePath("base_dir", s.BaseDir); err != nil {
		return err
	}
	if err := validateAbsolutePath("cache_dir", s.CacheDir); err != nil {
		return err
	}
	if s.User != nil && !accountPattern.MatchString(*s.User) {
		return fmt.Errorf("invalid user %q", *s.User)
	}
	if s.User != nil && *s.User == "root" {
		return fmt.Errorf("runner user must be non-root")
	}
	if s.Group != nil && !accountPattern.MatchString(*s.Group) {
		return fmt.Errorf("invalid group %q", *s.Group)
	}
	if s.Arch != nil {
		switch *s.Arch {
		case "auto", "x64", "arm64", "arm":
		default:
			return fmt.Errorf("invalid arch %q", *s.Arch)
		}
	}
	if s.WorkFolder != nil {
		if err := validateWorkFolder(*s.WorkFolder); err != nil {
			return err
		}
	}
	if s.Path != nil && hasControl(*s.Path) {
		return fmt.Errorf("path contains a control character")
	}
	if err := validateEnv(s.Env); err != nil {
		return err
	}
	return s.Systemd.validate()
}

func (r rawRunner) validate() error {
	if !identifierPattern.MatchString(r.ID) {
		return fmt.Errorf("invalid id %q", r.ID)
	}
	if r.Scope == "repo" && r.RunnerGroup.Kind != 0 {
		return fmt.Errorf("runner_group is forbidden for repo scope")
	}
	if err := validateScopeTarget(r.Scope, r.Target); err != nil {
		return err
	}
	for i, label := range r.Labels {
		if label == nil || *label == "" || strings.Contains(*label, ",") || hasControl(*label) {
			return fmt.Errorf("invalid labels[%d]", i)
		}
	}
	if r.Replicas == nil {
		if r.NamePrefix != nil || r.StartIndex != nil {
			return fmt.Errorf("name_prefix and start_index require replicas")
		}
	} else {
		if r.Name != nil || r.Dir != nil {
			return fmt.Errorf("name and dir are forbidden with replicas")
		}
		if *r.Replicas < 1 {
			return fmt.Errorf("replicas must be at least 1")
		}
		start := valueOr((*int)(r.StartIndex), 1)
		if start < 1 {
			return fmt.Errorf("start_index must be at least 1")
		}
		if int(*r.Replicas)-1 > math.MaxInt-start {
			return fmt.Errorf("start_index and replicas exceed the supported index range")
		}
	}
	return r.rawSettings.validate()
}

func validateScopeTarget(scope, target string) error {
	if target == "" || hasSpaceOrControl(target) || strings.Contains(target, "%") {
		return fmt.Errorf("invalid target %q", target)
	}
	switch scope {
	case "repo":
		owner, repo, ok := strings.Cut(target, "/")
		if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
			return fmt.Errorf("repo target must be owner/repo")
		}
	case "org", "enterprise":
		if strings.Contains(target, "/") {
			return fmt.Errorf("%s target must be a single segment", scope)
		}
	default:
		return fmt.Errorf("invalid scope %q", scope)
	}
	return nil
}

func validateRunnerGroup(group *string) error {
	if group != nil && (strings.HasPrefix(*group, "-") || hasControl(*group)) {
		return fmt.Errorf("invalid runner_group")
	}
	return nil
}

func (r RunnerSpec) validateInstance() error {
	if !identifierPattern.MatchString(r.InstanceID) {
		return fmt.Errorf("invalid instance_id %q", r.InstanceID)
	}
	if n := utf8.RuneCountInString(r.RunnerName); n < 1 || n > 64 ||
		strings.HasPrefix(r.RunnerName, "-") || hasControl(r.RunnerName) {
		return fmt.Errorf("invalid runner_name %q", r.RunnerName)
	}
	if err := ValidateRunnerDir(r.RunnerDir); err != nil {
		return err
	}
	if r.RunnerDir == r.BaseDir {
		return fmt.Errorf("runner_dir must not equal base_dir %q", r.BaseDir)
	}
	return nil
}

func validateEnv(env map[string]*string) error {
	for _, key := range slices.Sorted(maps.Keys(env)) {
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("invalid env key %q", key)
		}
		if key == "PATH" {
			return fmt.Errorf("env key %q is reserved; use the path field", key)
		}
		value := env[key]
		if value == nil {
			continue
		}
		if strings.ContainsAny(*value, "\r\n") {
			return fmt.Errorf("env value for %q contains a line break", key)
		}
		if strings.ContainsRune(*value, '\x00') {
			return fmt.Errorf("env value for %q contains a NUL character", key)
		}
	}
	return nil
}

func (s rawSystemd) validate() error {
	fields := []struct{ name, value string }{
		{"timeout_stop_sec", s.TimeoutStopSec},
		{"memory_max", s.MemoryMax},
		{"cpu_quota", s.CPUQuota},
		{"tasks_max", s.TasksMax},
	}
	for _, field := range fields {
		if hasControl(field.value) {
			return fmt.Errorf("systemd.%s contains a control character", field.name)
		}
	}
	if s.EnvironmentFile != "" {
		if err := validateAbsolutePath("systemd.environment_file", &s.EnvironmentFile); err != nil {
			return err
		}
	}
	if s.LimitNOFILE != nil && *s.LimitNOFILE <= 0 {
		return fmt.Errorf("systemd.limit_nofile must be positive")
	}
	if s.Nice != nil && (*s.Nice < -20 || *s.Nice > 19) {
		return fmt.Errorf("systemd.nice must be in [-20, 19]")
	}
	return nil
}

func validateWorkFolder(folder string) error {
	if folder == "" || path.IsAbs(folder) || path.Clean(folder) != folder || hasUnsafePathChars(folder) {
		return fmt.Errorf("work_folder must be a clean relative POSIX path")
	}
	first, _, _ := strings.Cut(folder, "/")
	switch first {
	case "bin", "externals", "_diag":
		return fmt.Errorf("work_folder starts with reserved segment %q", first)
	}
	if strings.HasPrefix(first, ".") {
		return fmt.Errorf("work_folder starts with reserved segment %q", first)
	}
	return nil
}

func validateAbsolutePath(field string, p *string) error {
	if p != nil && (!path.IsAbs(*p) || path.Clean(*p) != *p || hasUnsafePathChars(*p)) {
		return fmt.Errorf("%s must be a clean absolute POSIX path", field)
	}
	return nil
}

func hasUnsafePathChars(p string) bool {
	return strings.ContainsAny(p, "%'\"") || hasSpaceOrControl(p)
}

func hasSpaceOrControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsSpace) || hasControl(s)
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

// ValidateRunnerDir checks a runner directory independently of its host.
func ValidateRunnerDir(dir string) error {
	if err := validateAbsolutePath("runner_dir", &dir); err != nil {
		return err
	}
	switch dir {
	case "/", "/mnt", "/etc", "/usr", "/var", "/home", "/root", "/tmp":
		return fmt.Errorf("runner_dir %q is a protected path", dir)
	}
	return nil
}

func (cfg *Config) validateCollisions() error {
	type registration struct{ target, name string }
	registered := make(map[registration]string)
	for _, host := range cfg.Hosts {
		ids := make(map[string]bool)
		dirs := make(map[string]string)
		caches := make(map[string]bool)
		if host.CacheDir != "" {
			caches[host.CacheDir] = true
		}
		for _, r := range host.Instances {
			if ids[r.InstanceID] {
				return fmt.Errorf("hosts.%s: duplicate instance_id %q", host.Name, r.InstanceID)
			}
			ids[r.InstanceID] = true
			if previous, ok := dirs[r.RunnerDir]; ok {
				return fmt.Errorf("hosts.%s: runner_dir %q is shared by %q and %q", host.Name, r.RunnerDir, previous, r.InstanceID)
			}
			dirs[r.RunnerDir] = r.InstanceID
			caches[r.CacheDir] = true

			key := registration{r.NormalizeURL(), strings.ToLower(r.RunnerName)}
			if previous, ok := registered[key]; ok {
				return fmt.Errorf("duplicate runner_name %q for %s on %s and %s/%s",
					r.RunnerName, key.target, previous, r.Host, r.InstanceID)
			}
			registered[key] = r.Host + "/" + r.InstanceID
		}
		for _, r := range host.Instances {
			for dir := r.RunnerDir; ; dir = path.Dir(dir) {
				if caches[dir] {
					return fmt.Errorf("hosts.%s: runner_dir %q overlaps cache_dir %q", host.Name, r.RunnerDir, dir)
				}
				if parent, ok := dirs[dir]; ok && dir != r.RunnerDir {
					return fmt.Errorf("hosts.%s: runner_dir %q for %q nests within %q for %q", host.Name, r.RunnerDir, r.InstanceID, dir, parent)
				}
				if dir == "/" {
					break
				}
			}
		}
		for _, cache := range slices.Sorted(maps.Keys(caches)) {
			for dir := path.Dir(cache); dir != "/"; dir = path.Dir(dir) {
				if _, ok := dirs[dir]; ok {
					return fmt.Errorf("hosts.%s: runner_dir %q overlaps cache_dir %q", host.Name, dir, cache)
				}
			}
		}
	}
	return nil
}
