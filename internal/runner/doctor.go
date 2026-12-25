package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/WeakNonsense/runpiper/internal/config"
	"github.com/WeakNonsense/runpiper/internal/systemd"
	"github.com/WeakNonsense/runpiper/internal/transport"
)

type CheckStatus string

const (
	CheckPass CheckStatus = "PASS"
	CheckWarn CheckStatus = "WARN"
	CheckFail CheckStatus = "FAIL"
	CheckSkip CheckStatus = "SKIP"
)

type DoctorCheck struct {
	Category       string      `json:"category"`
	ID             string      `json:"id"`
	Target         string      `json:"target,omitempty"`
	Status         CheckStatus `json:"status"`
	Summary        string      `json:"summary"`
	Detail         string      `json:"detail,omitempty"`
	Hint           string      `json:"hint,omitempty"`
	AppliedEnvKeys []string    `json:"applied_env_keys,omitempty"`
}

type DoctorCounts struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

type HostDoctorResult struct {
	Host       string        `json:"host"`
	OS         string        `json:"os,omitempty"`
	Arch       string        `json:"arch,omitempty"`
	RemoteUID  *int          `json:"remote_uid,omitempty"`
	RemoteUser string        `json:"remote_user,omitempty"`
	CanSudo    *bool         `json:"can_sudo,omitempty"`
	Error      string        `json:"error,omitempty"`
	Checks     []DoctorCheck `json:"checks"`
	Summary    DoctorCounts  `json:"summary"`
}

type DoctorSummary struct {
	Hosts           int `json:"hosts"`
	PreflightFailed int `json:"preflight_failed"`
	DoctorCounts
}

type DoctorReport struct {
	Hosts   []HostDoctorResult `json:"hosts"`
	Summary DoctorSummary      `json:"summary"`
}

type DoctorOptions struct {
	SkipNetwork  bool
	MinDiskWarn  uint64
	MinDiskFail  uint64
	OrphanRemove func(host string, instanceIDs []string) string
}

var byteSizePattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)([a-z]*)$`)

// ParseByteSize converts a decimal quantity to bytes, rounding down to a whole byte.
func ParseByteSize(input string) (uint64, error) {
	invalid := func() error { return fmt.Errorf("invalid byte size %q", input) }
	parts := byteSizePattern.FindStringSubmatch(strings.ToLower(strings.TrimSpace(input)))
	if parts == nil {
		return 0, invalid()
	}
	multipliers := map[string]uint64{
		"": 1, "b": 1,
		"k": 1 << 10, "ki": 1 << 10, "kib": 1 << 10, "kb": 1000,
		"m": 1 << 20, "mi": 1 << 20, "mib": 1 << 20, "mb": 1000 * 1000,
		"g": 1 << 30, "gi": 1 << 30, "gib": 1 << 30, "gb": 1000 * 1000 * 1000,
		"t": 1 << 40, "ti": 1 << 40, "tib": 1 << 40, "tb": 1000 * 1000 * 1000 * 1000,
	}
	multiplier, ok := multipliers[parts[2]]
	if !ok || (parts[2] == "" && strings.Contains(parts[1], ".")) {
		return 0, invalid()
	}
	size, _ := new(big.Rat).SetString(parts[1])
	size.Mul(size, new(big.Rat).SetUint64(multiplier))
	if size.Cmp(new(big.Rat).SetUint64(^uint64(0))) > 0 {
		return 0, invalid()
	}
	return new(big.Int).Quo(size.Num(), size.Denom()).Uint64(), nil
}

func (d *DoctorCounts) count(status CheckStatus) {
	switch status {
	case CheckPass:
		d.Pass++
	case CheckWarn:
		d.Warn++
	case CheckFail:
		d.Fail++
	case CheckSkip:
		d.Skip++
	}
}

// Doctor probes the selected hosts concurrently and returns results in input order.
// selected is nil when all instances are selected. HostSpec.Instances is always
// the complete declaration for orphan detection.
func (m *Manager) Doctor(ctx context.Context, hosts []config.HostSpec, selected map[string]map[string]bool, options DoctorOptions) DoctorReport {
	report := DoctorReport{Hosts: make([]HostDoctorResult, len(hosts))}
	token := os.Getenv("RUNNER_DOWNLOAD_TOKEN")
	var wg sync.WaitGroup
	for i, host := range hosts {
		wg.Go(func() {
			instances := host.Instances
			if selected != nil {
				instances = nil
				for _, spec := range host.Instances {
					if selected[host.Name][spec.InstanceID] {
						instances = append(instances, spec)
					}
				}
			}
			report.Hosts[i] = m.doctorHost(ctx, host, instances, options, token)
		})
	}
	wg.Wait()
	report.Summary.Hosts = len(report.Hosts)
	for _, host := range report.Hosts {
		if host.Error != "" {
			report.Summary.PreflightFailed++
		}
		for _, check := range host.Checks {
			report.Summary.count(check.Status)
		}
	}
	return report
}

type doctorPath struct {
	kind, target string
	users        []string
}

type doctorEnv struct {
	Unset []string
	Set   [][2]string
}

func (e doctorEnv) keys() []string {
	keys := slices.Clone(e.Unset)
	for _, pair := range e.Set {
		keys = append(keys, pair[0])
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

type doctorNetwork struct {
	kind, url, id string
	expandArch    bool
	public        bool
	env           doctorEnv
}

type doctorPlan struct {
	users, groups []string
	paths         []doctorPath
	network       []doctorNetwork
	secrets       []string
}

func newDoctorPlan(host config.HostSpec, instances []config.RunnerSpec, skipNetwork bool, token string) doctorPlan {
	p := doctorPlan{}
	seenPath := make(map[[2]string]int)
	addPath := func(kind, target, user string) {
		if target == "" {
			return
		}
		key := [2]string{kind, target}
		i, exists := seenPath[key]
		if !exists {
			i = len(p.paths)
			seenPath[key] = i
			p.paths = append(p.paths, doctorPath{kind: kind, target: target})
		}
		if user != "" && !slices.Contains(p.paths[i].users, user) {
			p.paths[i].users = append(p.paths[i].users, user)
		}
	}
	addPath("dir", host.BaseDir, "")
	addPath("dir", host.CacheDir, "")
	p.secrets = doctorSecrets(host, token)
	seenNet := make(map[[4]string]int)
	for _, spec := range instances {
		p.users = append(p.users, spec.User)
		if spec.Group != "" {
			p.groups = append(p.groups, spec.Group)
		}
		for _, target := range []string{spec.BaseDir, spec.CacheDir, spec.RunnerDir} {
			addPath("dir", target, "")
		}
		addPath("envfile", spec.Systemd.EnvironmentFile, "")
		for _, kind := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"} {
			user := ""
			if kind == "NODE_EXTRA_CA_CERTS" {
				user = spec.User
			}
			addPath(kind, spec.Env[kind], user)
		}
		if skipNetwork {
			continue
		}
		env := doctorEnv{}
		for _, key := range spec.UnsetEnv {
			if isDownloadEnv(key) {
				env.Unset = append(env.Unset, key)
			}
		}
		slices.Sort(env.Unset)
		env.Unset = slices.Compact(env.Unset)
		for _, key := range slices.Sorted(maps.Keys(spec.Env)) {
			if isDownloadEnv(key) {
				env.Set = append(env.Set, [2]string{key, spec.Env[key]})
			}
		}
		signature, _ := json.Marshal(env)
		addNetwork := func(kind, endpoint, id string, expand bool) {
			key := [4]string{kind, endpoint, strconv.FormatBool(expand), string(signature)}
			isPublic := strings.EqualFold(spec.PlatformHost, "github.com")
			if i, ok := seenNet[key]; ok {
				p.network[i].public = p.network[i].public || isPublic
				return
			}
			seenNet[key] = len(p.network)
			p.network = append(p.network, doctorNetwork{kind, endpoint, "network." + kind + ":" + id, expand, isPublic, env})
		}
		platform := strings.ToLower(spec.PlatformHost)
		addNetwork("platform", "https://"+platform, platform, false)
		if spec.DownloadURL == "" {
			addNetwork("releases", releasesWebBase+"latest", "github.com", false)
		} else {
			endpoint := strings.ReplaceAll(spec.DownloadURL, "{version}", spec.Version)
			if spec.Arch != "auto" {
				endpoint = strings.ReplaceAll(endpoint, "{arch}", spec.Arch)
			}
			addNetwork("download", endpoint, endpoint, spec.Arch == "auto")
		}
	}
	slices.Sort(p.users)
	p.users = slices.Compact(p.users)
	slices.Sort(p.groups)
	p.groups = slices.Compact(p.groups)
	return p
}

func doctorSecrets(host config.HostSpec, token string) []string {
	var secrets []string
	if token != "" {
		secrets = append(secrets, token)
		if auth, err := transport.BuildCurlAuthConfig(token); err == nil {
			secrets = append(secrets, auth, strings.TrimSuffix(auth, "\n"))
			value := token
			for _, prefix := range []string{"authorization:", "bearer ", "token "} {
				if strings.HasPrefix(strings.ToLower(value), prefix) {
					value = strings.TrimSpace(value[len(prefix):])
				}
			}
			secrets = append(secrets, value)
		}
	}
	addURL := func(raw string) {
		if !strings.Contains(raw, "://") {
			raw = "//" + raw
		}
		u, err := url.Parse(raw)
		if err != nil || u.User == nil {
			return
		}
		authority := strings.TrimPrefix(raw, "//")
		if _, rest, ok := strings.Cut(authority, "://"); ok {
			authority = rest
		}
		if i := strings.IndexAny(authority, "/?#"); i >= 0 {
			authority = authority[:i]
		}
		rawUserInfo := u.User.String()
		if i := strings.LastIndex(authority, "@"); i >= 0 {
			rawUserInfo = authority[:i]
		}
		secrets = append(secrets, rawUserInfo, u.User.String())
		if password, ok := u.User.Password(); ok {
			_, rawPassword, _ := strings.Cut(rawUserInfo, ":")
			secrets = append(secrets, u.User.Username()+":"+password, password, rawPassword)
		} else {
			secrets = append(secrets, u.User.Username())
		}
	}
	addProxy := func(env map[string]string) {
		for key, value := range env {
			if value == "" {
				continue
			}
			switch strings.ToLower(key) {
			case "http_proxy", "https_proxy", "all_proxy":
				secrets = append(secrets, value)
				addURL(value)
			}
		}
	}
	addProxy(host.Env)
	if host.Local {
		proxies := make(map[string]string)
		for _, entry := range os.Environ() {
			if key, value, ok := strings.Cut(entry, "="); ok {
				proxies[key] = value
			}
		}
		addProxy(proxies)
	}
	for _, spec := range host.Instances {
		addProxy(spec.Env)
		if spec.DownloadURL != "" {
			addURL(spec.DownloadURL)
			for _, arch := range []string{"x64", "arm64", "arm"} {
				addURL(strings.NewReplacer("{arch}", arch, "{version}", spec.Version).Replace(spec.DownloadURL))
			}
		}
	}
	slices.Sort(secrets)
	return slices.Compact(secrets)
}

func (p doctorPlan) args(nonce string, host config.HostSpec, instances []config.RunnerSpec, auth bool) []string {
	var declared strings.Builder
	declared.WriteByte('|')
	for _, spec := range host.Instances {
		declared.WriteString(spec.UnitName())
		declared.WriteByte('|')
	}
	args := []string{nonce, "/run/systemd/system", systemd.SystemdDir, strconv.FormatBool(auth),
		declared.String(), strconv.Itoa(len(p.users))}
	args = append(args, p.users...)
	args = append(args, strconv.Itoa(len(p.groups)))
	args = append(args, p.groups...)
	args = append(args, strconv.Itoa(len(p.paths)))
	for _, item := range p.paths {
		args = append(args, item.kind, item.target, strings.Join(item.users, ","))
	}
	args = append(args, strconv.Itoa(len(instances)))
	for _, spec := range instances {
		args = append(args, spec.UnitName())
	}
	for _, probe := range p.network {
		args = append(args, probe.kind, probe.url, strconv.FormatBool(probe.expandArch), strings.Join(probe.env.Unset, ","), strconv.Itoa(len(probe.env.Set)))
		for _, pair := range probe.env.Set {
			args = append(args, pair[0], pair[1])
		}
	}
	return args
}

func (m *Manager) doctorHost(ctx context.Context, host config.HostSpec, instances []config.RunnerSpec, options DoctorOptions, token string) HostDoctorResult {
	p := newDoctorPlan(host, instances, options.SkipNetwork, token)
	clean := func(s string) string { return sanitizeDoctorText(s, p.secrets) }
	result := HostDoctorResult{Host: clean(host.Name), Checks: []DoctorCheck{}}
	failed := func(err error) HostDoctorResult {
		message := err.Error()
		prefix := fmt.Sprintf("host %q preflight: ", host.Name)
		if !strings.HasPrefix(message, prefix) {
			message = prefix + message
		}
		result.Error = clean(message)
		result.Checks = []DoctorCheck{doctorCheck("transport.preflight", "", CheckFail, result.Error)}
		result.Summary.Fail = 1
		return result
	}
	var stdin io.Reader
	authEnabled := token != "" && slices.ContainsFunc(p.network, func(n doctorNetwork) bool { return n.kind == "download" })
	if authEnabled {
		auth, err := transport.BuildCurlAuthConfig(token)
		if err != nil {
			return failed(err)
		}
		stdin = strings.NewReader(auth)
	}
	t, err := m.newTransport(host)
	if err != nil {
		return failed(err)
	}
	defer func() { _ = t.Close() }()
	nonce := probeNonce()
	caps, output, err := t.PreflightExec(ctx, transport.PreflightExecRequest{
		Script: doctorScript, Args: p.args(nonce, host, instances, authEnabled), Stdin: stdin,
		Redact: p.secrets, RequirePrivilege: false, PreferRoot: true,
	})
	if err != nil {
		var execErr *transport.ExecError
		if errors.As(err, &execErr) {
			err = doctorExitError(execErr.ExitCode, execErr.Stderr)
		}
		return failed(err)
	}
	if output.ExitCode != 0 {
		return failed(doctorExitError(output.ExitCode, output.Stderr))
	}
	checks, err := p.checks(output.Stdout, nonce, caps, host, instances, options, authEnabled)
	if err != nil {
		return failed(err)
	}
	result.OS, result.Arch, result.RemoteUser = clean(caps.OS), clean(caps.Arch), clean(caps.RemoteUser)
	result.RemoteUID, result.CanSudo = &caps.RemoteUID, &caps.CanSudo
	idCounts := make(map[string]int)
	for i := range checks {
		check := &checks[i]
		if fixed, dynamic, ok := strings.Cut(check.ID, ":"); ok {
			check.ID = fixed + ":" + clean(dynamic)
		}
		idCounts[check.ID]++
		check.Target = clean(check.Target)
		check.Summary, check.Detail, check.Hint = clean(check.Summary), clean(check.Detail), clean(check.Hint)
		if strings.HasPrefix(check.ID, "network.download:") || strings.HasPrefix(check.ID, "network.platform:") || strings.HasPrefix(check.ID, "network.releases:") {
			check.Detail = limitDoctorDetail(check.Detail)
		}
		result.Summary.count(check.Status)
	}
	nextID := make(map[string]int)
	for i := range checks {
		id := checks[i].ID
		if idCounts[id] > 1 {
			for {
				nextID[id]++
				suffixed := fmt.Sprintf("%s#%d", id, nextID[id])
				if idCounts[suffixed] == 0 {
					checks[i].ID = suffixed
					idCounts[suffixed]++
					break
				}
			}
		}
	}
	result.Checks = checks
	return result
}

func doctorExitError(code int, stderr string) error {
	if detail := strings.TrimSpace(stderr); detail != "" {
		return fmt.Errorf("remote command exited with status %d: %s", code, detail)
	}
	return fmt.Errorf("remote command exited with status %d", code)
}

func sanitizeDoctorText(value string, secrets []string) string {
	value = transport.Redact(value, secrets)
	// Escape tabs as well as other controls so a check never changes the layout.
	value = strings.ReplaceAll(value, "\t", `\x09`)
	value = sanitizeDiffText(value)
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return unicode.ReplacementChar
		}
		return r
	}, value)
}

func limitDoctorDetail(s string) string {
	if len(s) <= 256 {
		return s
	}
	end := 256
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

func doctorCheck(id, target string, status CheckStatus, summary string) DoctorCheck {
	category, _, _ := strings.Cut(id, ".")
	return DoctorCheck{Category: category, ID: id, Target: target, Status: status, Summary: summary}
}

func doctorFields(sections map[string]string, tag string) ([]string, error) {
	data, ok := sections[tag]
	if !ok {
		return nil, fmt.Errorf("probe omitted %s section", tag)
	}
	if data == "" {
		return nil, nil
	}
	body, ok := strings.CutSuffix(data, "\x00")
	if !ok {
		return nil, fmt.Errorf("invalid %s section", tag)
	}
	return strings.Split(body, "\x00"), nil
}

func (p doctorPlan) checks(stdout, nonce string, caps transport.HostCapabilities, host config.HostSpec,
	instances []config.RunnerSpec, options DoctorOptions, auth bool) ([]DoctorCheck, error) {
	sections, err := parseSections(stdout, nonce)
	if err != nil {
		return nil, err
	}
	if sections["done"] != "" || !strings.HasSuffix(stdout, "---RP-"+nonce+"-END done---\n") {
		return nil, errors.New("invalid done tail frame")
	}
	sys, err := doctorFields(sections, "sys")
	if err != nil || len(sys) != 7 || (sys[2] != "yes" && sys[2] != "no") ||
		(sys[3] != "getent" && sys[3] != "file" && sys[3] != "unavailable") ||
		(sys[4] != "runuser" && sys[4] != "su" && sys[4] != "") || (sys[5] != "yes" && sys[5] != "no") {
		return nil, errors.New("invalid or missing sys section")
	}
	users, err := doctorFields(sections, "users")
	if err != nil || len(users) != 2*len(p.users)+len(p.groups) {
		return nil, errors.New("invalid or missing users section")
	}
	paths, err := doctorFields(sections, "paths")
	if err != nil || len(paths) != 5*len(p.paths) {
		return nil, errors.New("invalid or missing paths section")
	}
	units, err := doctorFields(sections, "units")
	if err != nil || len(units) < 1 || (len(units)-1)%4 != 0 {
		return nil, errors.New("invalid or missing units section")
	}

	userChecks, missingUser, err := p.checkUsers(users, len(instances))
	if err != nil {
		return nil, err
	}
	checks := doctorTransportChecks(caps, host.Sudo, instances, sys[0])
	checks = append(checks, doctorToolChecks(sys[1:], missingUser, len(p.groups) > 0)...)
	directories, caChecks := p.checkPaths(paths, options)
	checks = append(checks, directories...)
	checks = append(checks, userChecks...)
	checks = append(checks, caChecks...)
	switch {
	case len(instances) == 0:
		checks = append(checks, doctorCheck("network.probes", "", CheckSkip, "no configured runner instances"))
	case options.SkipNetwork:
		checks = append(checks, doctorCheck("network.probes", "", CheckSkip, "skipped by --skip-network"))
	case sys[2] == "no":
		checks = append(checks, doctorCheck("network.probes", "", CheckFail, "curl is missing on target host; skipping connectivity probes"))
	default:
		for i, probe := range p.network {
			tag := "net." + strconv.Itoa(i)
			data, err := doctorFields(sections, tag)
			if err != nil || len(data) != 5 {
				return nil, fmt.Errorf("invalid or missing %s section", tag)
			}
			check, err := probe.check(data, auth)
			if err != nil {
				return nil, fmt.Errorf("invalid %s section: %w", tag, err)
			}
			checks = append(checks, check)
		}
	}
	return append(checks, p.checkServices(host, instances, units, options)...), nil
}

func doctorTransportChecks(caps transport.HostCapabilities, sudo bool, instances []config.RunnerSpec, systemdVersion string) []DoctorCheck {
	osArch := doctorCheck("transport.os_arch", "", CheckPass, fmt.Sprintf("%s %s (uid=%d user=%s)", caps.OS, caps.Arch, caps.RemoteUID, caps.RemoteUser))
	var conflicts []string
	for _, spec := range instances {
		if spec.Arch != "auto" && spec.Arch != caps.Arch {
			conflicts = append(conflicts, spec.InstanceID+" ("+spec.Arch+")")
		}
	}
	if len(conflicts) != 0 {
		osArch.Status = CheckFail
		osArch.Detail = "incompatible configured architectures: " + strings.Join(conflicts, ", ")
	}
	priv := doctorCheck("transport.privilege", "", CheckPass, "passwordless sudo available")
	switch {
	case caps.RemoteUID == 0:
		priv.Summary = "connected as root"
	case !sudo:
		priv.Status, priv.Summary = CheckFail, "sudo is disabled for a non-root login"
		priv.Hint = "enable sudo: true or connect as root"
	case !caps.CanSudo:
		priv.Status, priv.Summary = CheckFail, "passwordless sudo is unavailable"
		priv.Hint = "configure NOPASSWD for the login account in /etc/sudoers.d/"
	}
	manager := doctorCheck("transport.systemd", "", CheckPass, "systemd "+systemdVersion+" running")
	if systemdVersion == "" {
		manager.Status, manager.Summary = CheckFail, "systemd is not running or is inaccessible"
	}
	return []DoctorCheck{osArch, priv, manager}
}

func doctorToolChecks(sys []string, missingUser, explicitGroups bool) []DoctorCheck {
	core := doctorCheck("tools.core", "", CheckPass, "all required utilities present")
	if sys[0] != "" {
		core.Status, core.Summary, core.Detail = CheckFail, "required utilities are missing or incompatible", sys[0]
	}
	switch sys[2] {
	case "file", "unavailable":
		if core.Status == CheckPass {
			core.Status, core.Summary = CheckWarn, "getent is missing"
		} else {
			core.Detail += "; getent is missing"
		}
		note := "explicit groups can be checked in /etc/group"
		if sys[2] == "unavailable" {
			note = "/etc/group is unreadable; explicit groups cannot be verified"
			if explicitGroups {
				core.Status = CheckFail
			}
		}
		core.Detail = strings.TrimPrefix(core.Detail+"; "+note, "; ")
	}
	userSwitch := doctorCheck("tools.user_switch", "", CheckPass, "runuser available")
	switch sys[3] {
	case "su":
		userSwitch.Summary, userSwitch.Detail = "su available", "runuser is missing; using su fallback"
	case "":
		userSwitch.Status, userSwitch.Summary = CheckFail, "runuser and su are missing"
	}
	useradd := doctorCheck("tools.useradd", "", CheckPass, "useradd available")
	if sys[4] == "no" {
		useradd.Summary = "useradd is missing"
		if missingUser {
			useradd.Status = CheckWarn
			useradd.Hint = "pre-create missing runner accounts; apply --create-users requires useradd"
		} else {
			useradd.Detail = "no runner accounts need to be created"
		}
	}
	selinux := doctorCheck("tools.selinux", "", CheckPass, "SELinux not enforcing")
	switch sys[5] {
	case "Enforcing":
		selinux.Summary = "SELinux enforcing; restorecon available"
	case "restorecon missing":
		selinux.Status, selinux.Summary = CheckWarn, "SELinux enforcing; restorecon is missing"
	}
	return []DoctorCheck{core, userSwitch, useradd, selinux}
}

func (p doctorPlan) checkUsers(data []string, instanceCount int) ([]DoctorCheck, bool, error) {
	if instanceCount == 0 {
		return []DoctorCheck{doctorCheck("users.configured", "", CheckSkip, "no configured runner instances")}, false, nil
	}
	var checks []DoctorCheck
	missing := false
	for _, name := range p.users {
		uid, group := data[0], data[1]
		data = data[2:]
		check := doctorCheck("users.account:"+name, name, CheckPass, "user exists")
		if uid == "" {
			missing = true
			check.Status, check.Summary = CheckWarn, "user does not exist"
			check.Hint = "pre-create the user or run runpiper apply --create-users"
		} else {
			n, err := strconv.ParseUint(uid, 10, 64)
			if err != nil {
				return nil, false, errors.New("invalid user UID in probe")
			}
			if n == 0 {
				check.Status, check.Summary = CheckFail, "runner account has UID 0"
			}
			if group != "" {
				check.Detail = "primary group: " + group
			}
		}
		checks = append(checks, check)
	}
	for i, name := range p.groups {
		check := doctorCheck("users.group:"+name, name, CheckPass, "group exists")
		switch data[i] {
		case "missing":
			check.Status, check.Summary = CheckFail, "explicit runner group does not exist"
			check.Hint = "pre-create the group; apply --create-users does not create explicit groups"
		case "unavailable":
			check.Status, check.Summary = CheckWarn, "unable to check group via getent or /etc/group"
		case "exists":
		default:
			return nil, false, errors.New("invalid group state in probe")
		}
		checks = append(checks, check)
	}
	return checks, missing, nil
}

func (p doctorPlan) checkPaths(data []string, options DoctorOptions) (directories, caChecks []DoctorCheck) {
	disks := make(map[string]int)
	var diskChecks []DoctorCheck
	hasDirectory := false
	for _, item := range p.paths {
		state, ancestor, info, df, dfError := data[0], data[1], data[2], data[3], data[4]
		data = data[5:]
		switch item.kind {
		case "dir":
			hasDirectory = true
			directories = append(directories, item.checkDirectory(state, ancestor, info))
			if state != "exists" && state != "new" {
				continue
			}
			disk := doctorDisk(item.target, df, dfError, options)
			if i, ok := disks[disk.ID]; ok {
				diskChecks[i].Detail += ", " + item.target
			} else {
				disks[disk.ID] = len(diskChecks)
				diskChecks = append(diskChecks, disk)
			}
		case "envfile":
			directories = append(directories, item.checkEnvFile(state, ancestor, info))
		default:
			caChecks = append(caChecks, item.checkCA(state, ancestor, info))
		}
	}
	if !hasDirectory {
		directories = append(directories, doctorCheck("directories.paths", "", CheckSkip, "no configured directory paths"))
	}
	return append(directories, diskChecks...), caChecks
}

const doctorPrivilegeHint = "recheck with root or passwordless sudo access"

func (p doctorPath) checkDirectory(state, ancestor, info string) DoctorCheck {
	check := doctorCheck("directories.path:"+p.target, p.target, CheckPass, "directory is usable")
	switch state {
	case "exists":
	case "new":
		check.Summary, check.Detail = "directory is ready to create", "apply will create this path under "+ancestor
	case "inaccessible":
		check.Status, check.Summary = CheckWarn, "directory cannot be verified without elevation"
		check.Detail, check.Hint = "cannot access "+ancestor, doctorPrivilegeHint
	case "blocked":
		check.Status, check.Summary = CheckFail, "path is blocked by a symlink or non-directory"
		check.Detail = "blocking path: " + ancestor
	case "not_canonical":
		check.Status, check.Summary = CheckFail, "path has a symlink component or cannot be resolved"
		check.Detail = "checked path: " + ancestor
	default:
		check.Status, check.Summary = CheckFail, "directory inspection returned an invalid state"
	}
	if info == "no_realpath" {
		check.Detail = strings.TrimPrefix(check.Detail+"; symlink component check skipped because realpath -e is unavailable", "; ")
	}
	return check
}

var doctorDFPattern = regexp.MustCompile(`^.+?[ \t]+([0-9]+)[ \t]+([0-9]+)[ \t]+([0-9]+)[ \t]+[0-9]+%[ \t]+(.+)$`)

func doctorDisk(target, line, diagnostic string, options DoctorOptions) DoctorCheck {
	data := doctorDFPattern.FindStringSubmatch(line)
	var total, available uint64
	if data != nil {
		for i, dst := range []*uint64{&total, nil, &available} {
			value, err := strconv.ParseUint(data[i+1], 10, 64)
			if err != nil || value > ^uint64(0)/1024 {
				data = nil
				break
			}
			if dst != nil {
				*dst = value * 1024
			}
		}
	}
	if data == nil {
		check := doctorCheck("directories.disk:"+target, target, CheckFail, "unable to determine free disk space")
		if text, denied := strings.CutPrefix(diagnostic, "denied:"); denied {
			check.Status, check.Hint = CheckWarn, doctorPrivilegeHint
			diagnostic = text
		}
		check.Detail = strings.TrimSpace(diagnostic)
		return check
	}
	mount := data[4]
	check := doctorCheck("directories.disk:"+mount, mount, CheckPass,
		fmt.Sprintf("%.1f GiB free / %.1f GiB total on %s", float64(available)/(1<<30), float64(total)/(1<<30), mount))
	check.Detail = "paths: " + target
	switch {
	case options.MinDiskWarn == 0 && options.MinDiskFail == 0:
		check.Status = CheckSkip
	case options.MinDiskFail > 0 && available < options.MinDiskFail:
		check.Status = CheckFail
	case options.MinDiskWarn > 0 && available < options.MinDiskWarn:
		check.Status = CheckWarn
	}
	return check
}

func doctorMode(info string) (uid, mode uint64, ok bool) {
	owner, bits, found := strings.Cut(info, " ")
	uid, uidErr := strconv.ParseUint(owner, 10, 64)
	mode, modeErr := strconv.ParseUint(bits, 8, 16)
	return uid, mode, found && uidErr == nil && modeErr == nil
}

func (p doctorPath) checkEnvFile(state, ancestor, info string) DoctorCheck {
	check := doctorCheck("directories.envfile:"+p.target, p.target, CheckPass, "environment file is root-owned and private")
	switch state {
	case "inaccessible":
		check.Status, check.Summary, check.Hint = CheckWarn, "cannot inspect environment file", doctorPrivilegeHint
		check.Detail = "cannot access " + ancestor
	case "missing":
		check.Status, check.Summary = CheckFail, "environment file is missing"
	case "invalid":
		check.Status, check.Summary = CheckFail, "environment file must be a regular file without a symlink"
	case "ok":
		uid, mode, ok := doctorMode(info)
		if !ok {
			check.Status, check.Summary = CheckFail, "cannot determine environment file owner and permissions"
		} else if uid != 0 || mode&0o077 != 0 {
			check.Status, check.Summary = CheckWarn, "environment file should be root-owned and private"
			check.Hint = "set ownership with chown root:root and permissions with chmod 0600"
		}
	default:
		check.Status, check.Summary = CheckFail, "cannot stat environment file"
	}
	return check
}

func (p doctorPath) checkCA(state, extra, info string) DoctorCheck {
	check := doctorCheck("network.ca:"+p.kind+":"+p.target, p.target, CheckPass, "configured CA path is usable")
	switch state {
	case "inaccessible":
		check.Status, check.Summary, check.Detail, check.Hint = CheckWarn, "cannot access CA path", "cannot access "+extra, doctorPrivilegeHint
	case "invalid":
		check.Status, check.Summary = CheckFail, "CA path is missing, has the wrong type, or is unreadable"
	case "ok", "runner_unreadable", "runner_unknown":
		uid, mode, ok := doctorMode(info)
		if !ok {
			check.Status, check.Summary = CheckFail, "cannot determine CA path owner and permissions"
		} else if p.kind == "NODE_EXTRA_CA_CERTS" {
			if state == "runner_unreadable" {
				check.Status, check.Summary = CheckFail, "CA file is unreadable by a configured runner user"
				check.Detail = "cannot read as " + extra
			} else if state == "runner_unknown" && mode&0o004 == 0 {
				check.Status, check.Summary = CheckWarn, "CA file is not world-readable and runner access could not be confirmed"
			}
		} else if uid != 0 || mode&0o022 != 0 || extra != "" && extra != "0" {
			check.Status, check.Summary = CheckWarn, "CA path used for root downloads has unsafe ownership or write permissions"
			check.Hint = "ensure the target and any final symlink are root-owned and the target is group/other non-writable"
		}
	default:
		check.Status, check.Summary = CheckFail, "cannot stat CA path"
	}
	return check
}

func (p doctorNetwork) check(data []string, auth bool) (DoctorCheck, error) {
	endpoint, rawExit, response, diagnostic, method := data[0], data[1], data[2], data[3], data[4]
	exit, err := strconv.Atoi(rawExit)
	if err != nil || exit < 0 || exit > 255 || (method != "head" && method != "range") || endpoint == "" {
		return DoctorCheck{}, errors.New("invalid curl probe result")
	}
	http, redirect, _ := strings.Cut(response, "\n")
	code, _ := strconv.Atoi(http)
	if len(http) != 3 || code < 100 || code > 599 {
		code = 0
	}
	id := p.id
	if p.kind == "download" {
		id = "network.download:" + endpoint
	}
	check := doctorCheck(id, endpoint, CheckPass, fmt.Sprintf("reachable (HTTP %d)", code))
	check.AppliedEnvKeys = p.env.keys()
	completed := exit == 0 || method == "range" && exit == 23
	unreachable := func() {
		check.Status, check.Summary = CheckFail, "curl could not reach the endpoint"
		if code > 0 && completed {
			check.Summary = fmt.Sprintf("endpoint returned HTTP %d", code)
		}
		if p.kind == "releases" && !p.public {
			check.Status = CheckWarn
			check.Hint = "configure download_url or use runpiper apply --tarball"
		}
	}
	if !completed || code == 0 {
		unreachable()
		check.Detail = strings.TrimSpace(diagnostic)
		if check.Detail == "" {
			check.Detail = fmt.Sprintf("curl exit status %d", exit)
		}
		return check, nil
	}
	switch p.kind {
	case "platform":
		if code >= 500 {
			check.Status, check.Summary = CheckWarn, fmt.Sprintf("platform returned HTTP %d", code)
		}
	case "download":
		switch {
		case method == "range" && (code == 200 || code == 206):
			check.Summary = fmt.Sprintf("reachable with ranged GET (HTTP %d)", code)
		case exit == 23:
			unreachable()
		case code >= 200 && code < 400:
		case (code == 401 || code == 403) && !auth:
			check.Status, check.Summary = CheckWarn, fmt.Sprintf("download requires authorization (HTTP %d)", code)
			check.Hint = "set RUNNER_DOWNLOAD_TOKEN when running apply"
		default:
			unreachable()
		}
	case "releases":
		switch {
		case (code == 301 || code == 302) && strings.Contains(redirect, "/releases/tag/v"):
			check.Summary = fmt.Sprintf("reachable (HTTP %d redirect to a release tag)", code)
		case code == 200 || code >= 300 && code < 400:
		case code == 429 || code >= 500:
			check.Status, check.Summary = CheckWarn, fmt.Sprintf("GitHub Releases returned HTTP %d", code)
		default:
			unreachable()
		}
	}
	return check, nil
}

func (p doctorPlan) checkServices(host config.HostSpec, instances []config.RunnerSpec, fields []string, options DoctorOptions) []DoctorCheck {
	scanState := fields[0]
	type unit struct {
		state, header, active, enabled string
	}
	units := make(map[string]unit)
	var names []string
	for fields = fields[1:]; len(fields) > 0; fields = fields[4:] {
		name := fields[0]
		props := properties(fields[3])
		units[name] = unit{fields[1], fields[2], props["ActiveState"], props["UnitFileState"]}
		names = append(names, name)
	}
	slices.Sort(names)
	declared := make(map[string]bool, len(host.Instances))
	for _, spec := range host.Instances {
		declared[spec.UnitName()] = true
	}
	conflict := doctorCheck("services.declared_conflict", "", CheckPass, "declared units are absent or have matching ownership headers")
	if scanState == "no_exec" && len(instances) > 0 {
		conflict.Status, conflict.Summary, conflict.Hint = CheckWarn, "cannot search systemd unit directory", doctorPrivilegeHint
	}
	var conflicts, unreadable []string
	for _, spec := range instances {
		name := spec.UnitName()
		if u, ok := units[name]; ok {
			if u.state == "invalid" {
				conflicts = append(conflicts, name)
				continue
			}
			if u.state != "readable" {
				unreadable = append(unreadable, name)
				continue
			}
			meta, managed, err := systemd.ParseManagedHeader(u.header)
			if err != nil || !managed || meta.InstanceID != spec.InstanceID {
				conflicts = append(conflicts, name)
			}
		}
	}
	if len(unreadable) != 0 {
		conflict.Status, conflict.Summary = CheckWarn, "unable to read declared units"
		conflict.Detail = "unreadable: " + strings.Join(unreadable, ", ")
		conflict.Hint = doctorPrivilegeHint
	}
	if len(conflicts) != 0 {
		conflict.Status, conflict.Summary = CheckFail, "declared units lack matching runpiper ownership"
		conflict.Detail = strings.TrimPrefix("conflicts: "+strings.Join(conflicts, ", ")+"; "+conflict.Detail, "; ")
		conflict.Detail = strings.TrimSuffix(conflict.Detail, "; ")
	}
	orphans := doctorCheck("services.orphans", "", CheckPass, "no orphan runpiper units")
	unmanaged := doctorCheck("services.unmanaged", "", CheckPass, "no unmanaged runner services")
	var orphanList, unmanagedList, ids []string
	manual := false
	for _, name := range names {
		u := units[name]
		switch {
		case strings.HasPrefix(name, systemd.UnitPrefix) && strings.HasSuffix(name, ".service") && !declared[name]:
			meta, managed, err := systemd.ParseManagedHeader(u.header)
			if u.state == "invalid" {
				err = errors.New("unit is not a regular file")
			} else if u.state != "readable" {
				err = errors.New("unit header is unreadable")
			} else if !managed {
				err = errors.New("unit lacks a runpiper ownership header")
			}
			orphan := OrphanUnit{UnitName: name, Metadata: meta, HeaderError: err}
			id, err := orphan.RemovableID()
			if err != nil {
				manual = true
				orphanList = append(orphanList, name+" ("+orphan.SanitizedError()+")")
				continue
			}
			orphanList = append(orphanList, name)
			if id == sanitizeDoctorText(id, p.secrets) {
				ids = append(ids, id)
			} else {
				manual = true
			}
		case strings.HasSuffix(name, ".service") && (strings.HasPrefix(name, "actions.runner.") || strings.HasPrefix(name, "gh-runner-")):
			state := cmp.Or(u.active, "unknown") + "/" + cmp.Or(u.enabled, "unknown")
			unmanagedList = append(unmanagedList, name+" ("+state+")")
		}
	}
	if scanState != "ok" {
		for _, check := range []*DoctorCheck{&orphans, &unmanaged} {
			check.Status, check.Summary, check.Hint = CheckWarn, "cannot scan systemd unit directory", doctorPrivilegeHint
		}
	}
	if len(orphanList) > 0 {
		orphans.Status, orphans.Summary = CheckWarn, fmt.Sprintf("%d orphan runpiper unit(s)", len(orphanList))
		orphans.Detail = strings.Join(orphanList, ", ")
		if len(ids) > 0 && options.OrphanRemove != nil {
			command := options.OrphanRemove(host.Name, ids)
			if command != "" && command == sanitizeDoctorText(command, p.secrets) {
				orphans.Hint = command
			} else {
				manual = true
			}
		}
		if manual {
			orphans.Detail += ". Inspect units without a removal command manually."
		}
	}
	if len(unmanagedList) > 0 {
		unmanaged.Status, unmanaged.Summary = CheckWarn, fmt.Sprintf("%d unmanaged runner service(s)", len(unmanagedList))
		unmanaged.Detail = strings.Join(unmanagedList, ", ")
	}
	return []DoctorCheck{conflict, orphans, unmanaged}
}

// Each top-level section carries fixed-width NUL-delimited records. Paths,
// diagnostics, and unit names can contain newlines without shifting fields.
const doctorScript = `PATH="$PATH:/usr/local/sbin:/usr/sbin:/sbin"
export PATH
` + frameHelpers + `
nonce=$1 systemd_dir=$2 unit_dir=$3 auth=$4 declared=$5
shift 5
_rp_auth=
if [ "$auth" = true ]; then IFS= read -r _rp_auth || :; fi
nl='
'
separator="$nl---RP-$nonce-CURL---$nl"

record() { printf '%s\000' "$@"; }
has() { command -v "$1" >/dev/null 2>&1; }
exists() { [ -e "$1" ] || [ -L "$1" ]; }
parent() {
	case "$1" in
		/) ancestor=/ ;;
		*/*) ancestor=${1%/*}; ancestor=${ancestor:-/} ;;
		*) ancestor=. ;;
	esac
}
nearest() {
	ancestor=$1
	while ! exists "$ancestor"; do
		case "$ancestor" in /|.) break ;; esac
		parent "$ancestor"
	done
}
euid=$(id -u)
login=$(id -un 2>/dev/null)
begin sys
version=
if [ -d "$systemd_dir" ] && version=$(systemctl show --property=Version 2>/dev/null); then
	version=${version#Version=}
else
	version=
fi
missing= curl_available=no realpath_e=no
for tool in sh bash curl tar sha256sum systemctl journalctl realpath stat find mktemp install; do
	if has "$tool"; then
		[ "$tool" != curl ] || curl_available=yes
	else
		missing="${missing:+$missing, }$tool"
	fi
done
if has realpath; then
	if realpath -e / >/dev/null 2>&1; then realpath_e=yes; else missing="${missing:+$missing, }realpath -e"; fi
	realpath -m / >/dev/null 2>&1 || missing="${missing:+$missing, }realpath -m"
fi
group_source=unavailable
if has getent; then group_source=getent; elif [ -r /etc/group ]; then group_source=file; fi
switch_user=
if has runuser; then switch_user=runuser; elif has su; then switch_user=su; fi
useradd=no
if has useradd; then useradd=yes; fi
selinux=
if has getenforce && [ "$(getenforce 2>/dev/null)" = Enforcing ]; then
	if has restorecon; then selinux=Enforcing; else selinux='restorecon missing'; fi
fi
record "$version" "$missing" "$curl_available" "$group_source" "$switch_user" "$useradd" "$selinux"
end sys

group_state() {
	case "$group_source" in
	getent)
		if getent group -- "$1" >/dev/null 2>&1; then printf 'exists'
		else
			case $? in 2) printf 'missing' ;; *) printf 'unavailable' ;; esac
		fi
		;;
	file)
		while IFS=: read -r name rest || [ -n "$name" ]; do
			if [ "$name" = "$1" ]; then printf 'exists'; return; fi
		done < /etc/group 2>/dev/null || { printf 'unavailable'; return; }
		printf 'missing'
		;;
	*) printf 'unavailable' ;;
	esac
}
begin users
count=$1; shift
while [ "$count" -gt 0 ]; do
	uid= group=
	if uid=$(id -u -- "$1" 2>/dev/null); then group=$(id -gn -- "$1" 2>/dev/null); else uid=; fi
	record "$uid" "$group"
	count=$((count - 1)); shift
done
count=$1; shift
while [ "$count" -gt 0 ]; do
	record "$(group_state "$1")"
	count=$((count - 1)); shift
done
end users

directory() {
	p=$1
	state=new
	if exists "$p"; then ancestor=$p; state=exists; else nearest "$p"; fi
	info= df_line= df_error=
	if [ -L "$ancestor" ] || [ ! -d "$ancestor" ]; then
		state=blocked
	elif [ "$euid" != 0 ] && { [ ! -x "$ancestor" ] || { [ "$state" = exists ] && [ ! -r "$ancestor" ]; }; }; then
		state=inaccessible
	elif [ "$realpath_e" = yes ] && [ "$(realpath -e -- "$ancestor" 2>/dev/null)" != "$ancestor" ]; then
		state=not_canonical
	else
		[ "$realpath_e" = yes ] || info=no_realpath
		if df_output=$(LC_ALL=C df -Pk -- "$ancestor" 2>/dev/null); then
			df_line=${df_output#*"$nl"}
			df_line=${df_line%%"$nl"*}
		else
			df_error=$(LC_ALL=C df -Pk -- "$ancestor" 2>&1 >/dev/null)
			case "$df_error" in
			*'Permission denied'*) if [ "$euid" != 0 ]; then df_error="denied:$df_error"; fi ;;
			esac
		fi
	fi
	record "$state" "$ancestor" "$info" "$df_line" "$df_error"
}

file_access() {
	parent "$1"
	nearest "$ancestor"
	if [ "$euid" != 0 ] && [ -d "$ancestor" ] && [ ! -x "$ancestor" ]; then return 1; fi
	return 0
}
env_file() {
	info=
	if ! file_access "$1"; then state=inaccessible
	elif ! exists "$1"; then state=missing
	elif [ -L "$1" ] || [ ! -f "$1" ]; then state=invalid
	elif info=$(stat -c '%u %a' -- "$1" 2>/dev/null); then state=ok
	elif [ "$euid" != 0 ]; then state=inaccessible
	else state=stat_error
	fi
	record "$state" "$ancestor" "$info" "" ""
}
ca_read_test='if [ -r "$1" ]; then printf yes; else printf no; fi'
shquote() {
	single_quote="'"
	quoted=$single_quote
	while :; do
		case "$1" in
			*"$single_quote"*)
				quoted=$quoted${1%%"$single_quote"*}"'\\''"
				set -- "${1#*"$single_quote"}"
				;;
			*) break ;;
		esac
	done
	quoted=$quoted$1$single_quote
}
runner_can_read() {
	if [ "$1" = "$login" ]; then
		if [ -r "$2" ]; then printf yes; else printf no; fi
	elif [ "$euid" = 0 ]; then
		case "$switch_user" in
			runuser) runuser -u "$1" -- sh -c "$ca_read_test" -- "$2" </dev/null 2>/dev/null ;;
			su)
				shquote "$2"
				su -s /bin/sh -c "if [ -r $quoted ]; then printf yes; else printf no; fi" -- "$1" </dev/null 2>/dev/null
				;;
		esac
	fi
}
ca_path() {
	kind=$1 p_clean=$2 accounts=$3
	while [ "$p_clean" != / ] && [ "${p_clean%/}" != "$p_clean" ]; do
		p_clean=${p_clean%/}
	done
	info= extra=
	if ! file_access "$p_clean"; then
		state=inaccessible extra=$ancestor
	elif { [ "$kind" = SSL_CERT_DIR ] && [ ! -d "$p_clean" ]; } ||
		{ [ "$kind" != SSL_CERT_DIR ] && [ ! -f "$p_clean" ]; }; then
		state=invalid
	elif ! info=$(stat -L -c '%u %a' -- "$p_clean" 2>/dev/null); then
		state=stat_error
	elif [ "$kind" = NODE_EXTRA_CA_CERTS ]; then
		state=ok
		while [ -n "$accounts" ]; do
			account=${accounts%%,*}
			case "$accounts" in *,*) accounts=${accounts#*,} ;; *) accounts= ;; esac
			case "$(runner_can_read "$account" "$p_clean")" in
				yes) ;;
				no) state=runner_unreadable extra=$account; break ;;
				*) state=runner_unknown ;;
			esac
		done
	elif [ ! -r "$p_clean" ] || { [ "$kind" = SSL_CERT_DIR ] && [ ! -x "$p_clean" ]; }; then
		if [ "$euid" = 0 ]; then state=invalid; else state=inaccessible extra=$p_clean; fi
	else
		state=ok
		if [ -L "$p_clean" ] && ! extra=$(stat -c '%u' -- "$p_clean" 2>/dev/null); then state=stat_error; fi
	fi
	record "$state" "$extra" "$info" "" ""
}

begin paths
count=$1; shift
while [ "$count" -gt 0 ]; do
	case "$1" in
		dir) directory "$2" ;;
		envfile) env_file "$2" ;;
		*) ca_path "$1" "$2" "$3" ;;
	esac
	count=$((count - 1)); shift 3
done
end paths

# Read just the leading comment block. The unit body can contain legacy secrets.
unit_header() {
	while IFS= read -r line || [ -n "$line" ]; do
		case "$line" in '#'* ) printf '%s\n' "$line" ;; *) break ;; esac
	done
}
unit_record() {
	name=${1##*/}
	state=unreadable header= props=
	if [ "$2" = managed ]; then
		if [ ! -f "$1" ]; then state=invalid
		elif [ -r "$1" ] && header=$(unit_header < "$1" 2>/dev/null); then state=readable
		fi
	else
		props=$(systemctl show --property=ActiveState --property=UnitFileState -- "$name" 2>/dev/null) || props=
	fi
	record "$name" "$state" "$header" "$props"
}
begin units
if [ ! -x "$unit_dir" ]; then record no_exec
elif [ ! -r "$unit_dir" ]; then record no_read
else record ok
fi
count=$1; shift
while [ "$count" -gt 0 ]; do
	file=$unit_dir/$1
	if exists "$file"; then unit_record "$file" managed; fi
	count=$((count - 1)); shift
done
for file in "$unit_dir"/runpiper-*.service "$unit_dir"/actions.runner.*.service "$unit_dir"/gh-runner-*.service; do
	exists "$file" || continue
	name=${file##*/}
	case "$declared" in *"|$name|"*) continue ;; esac
	case "$name" in runpiper-*) unit_record "$file" managed ;; *) unit_record "$file" unmanaged ;; esac
done
end units

arch=$(uname -m)
case "$arch" in
	x86_64|amd64) norm_arch=x64 ;;
	aarch64|arm64) norm_arch=arm64 ;;
	armv7l|armhf) norm_arch=arm ;;
esac

probe_curl() {
	# Suppress TLS key logging even if it is enabled in the login environment.
	if [ "$kind" = download ] && [ -n "$_rp_auth" ]; then
		printf '%s\n' "$_rp_auth" | SSLKEYLOGFILE= curl -q -K - --connect-timeout 10 --max-time 15 --globoff \
			--proto '=http,https' --proto-redir '=http,https' -sS "$@" -- "$url"
	else
		SSLKEYLOGFILE= curl -q --connect-timeout 10 --max-time 15 --globoff \
			--proto '=http,https' --proto-redir '=http,https' -sS "$@" -- "$url"
	fi
}
capture_http() {
	{
		diagnostic=$(
			{
				if [ "$1" = head ]; then
					response=$(probe_curl --head -o /dev/null -w "$format" 2>&3)
					printf '%s\n%s' "$?" "$response" >&4
				else
					# Curl's body uses the pipe on fd 5. Its write-out stays on
					# stdout and fd 4 carries the response and curl's exit code.
					{
						response=$(probe_curl -r 0-0 -o /dev/fd/5 -w "$format" 2>&3)
						printf '%s\n%s' "$?" "$response" >&4
					} 5>&1 | dd bs=1 count=1 >/dev/null 2>&1
				fi
			} 3>&1
		)
		# Keep the final separator newline when stderr is empty.
		printf '%s%s\n.' "$separator" "$diagnostic"
	} 4>&1
}
network_probe() (
	kind=$1 url=$2 expand_arch=$3 unset_csv=$4 count=$5
	shift 5
	while [ -n "$unset_csv" ]; do
		key=${unset_csv%%,*}
		unset -v "$key"
		case "$unset_csv" in *,*) unset_csv=${unset_csv#*,} ;; *) unset_csv= ;; esac
	done
	while [ "$count" -gt 0 ]; do
		export "$1=$2"
		count=$((count - 1)); shift 2
	done
	if [ "$expand_arch" = true ]; then
		input=$url url=
		arch_token='{arch}'
		while :; do
			case "$input" in
				*"$arch_token"*)
					url=$url${input%%"$arch_token"*}$norm_arch
					input=${input#*"$arch_token"}
					;;
				*) break ;;
			esac
		done
		url=$url$input
	fi
	format='%{http_code}\n'
	[ "$kind" != releases ] || format='%{http_code}\n%{redirect_url}\n'
	for method in head range; do
		raw=$(capture_http "$method")
		raw=${raw%"$nl."}
		payload=${raw%%"$separator"*}
		exit_code=${payload%%"$nl"*}
		response=${payload#*"$nl"}
		case "$kind:$method:$exit_code:$response" in
			platform:head:0:405|platform:head:0:501|download:head:0:405|download:head:0:501) continue ;;
		esac
		break
	done
	record "$url" "$exit_code" "$response" "${raw#*"$separator"}" "$method"
)
index=0
if [ "$curl_available" = yes ]; then
	while [ "$#" -gt 0 ]; do
		begin "net.$index"
		network_probe "$@"
		end "net.$index"
		shift "$((5 + 2 * $5))"
		index=$((index + 1))
	done
fi
begin done
end done
`
