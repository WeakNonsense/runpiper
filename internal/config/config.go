package config

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type rawConfig struct {
	Defaults  rawDefaults            `yaml:"defaults"`
	Platforms map[string]rawPlatform `yaml:"platforms"`
	Hosts     map[string]rawHost     `yaml:"hosts"`
}

type rawDefaults struct {
	rawSettings     `yaml:",inline"`
	rawRegistration `yaml:",inline"`
	RunnerGroup     *string `yaml:"runner_group"`
}

type rawPlatform struct {
	Host       string             `yaml:"host"`
	Env        map[string]*string `yaml:"env"`
	rawRelease `yaml:",inline"`
}

type rawHost struct {
	SSH         *string      `yaml:"ssh"`
	Port        *yamlInt     `yaml:"port"`
	SSHOptions  []*string    `yaml:"ssh_options"`
	Local       bool         `yaml:"local"`
	Sudo        *bool        `yaml:"sudo"`
	Runners     []*rawRunner `yaml:"runners"`
	rawSettings `yaml:",inline"`
}

type rawRunner struct {
	ID              string    `yaml:"id"`
	Platform        string    `yaml:"platform"`
	Scope           string    `yaml:"scope"`
	Target          string    `yaml:"target"`
	Labels          []*string `yaml:"labels"`
	Name            *string   `yaml:"name"`
	Dir             *string   `yaml:"dir"`
	NamePrefix      *string   `yaml:"name_prefix"`
	Replicas        *yamlInt  `yaml:"replicas"`
	StartIndex      *yamlInt  `yaml:"start_index"`
	RunnerGroup     yaml.Node `yaml:"runner_group"`
	rawSettings     `yaml:",inline"`
	rawRegistration `yaml:",inline"`
	rawRelease      `yaml:",inline"`
}

type rawSettings struct {
	BaseDir    *string            `yaml:"base_dir"`
	CacheDir   *string            `yaml:"cache_dir"`
	User       *string            `yaml:"user"`
	Group      *string            `yaml:"group"`
	Arch       *string            `yaml:"arch"`
	WorkFolder *string            `yaml:"work_folder"`
	Env        map[string]*string `yaml:"env"`
	Path       *string            `yaml:"path"`
	Systemd    rawSystemd         `yaml:"systemd"`
}

type rawRegistration struct {
	Replace       *bool `yaml:"replace"`
	Ephemeral     *bool `yaml:"ephemeral"`
	DisableUpdate *bool `yaml:"disable_update"`
}

type rawRelease struct {
	Version     *string `yaml:"version"`
	DownloadURL *string `yaml:"download_url"`
	SHA256      *string `yaml:"sha256"`
}

type rawSystemd struct {
	TimeoutStopSec  string   `yaml:"timeout_stop_sec"`
	MemoryMax       string   `yaml:"memory_max"`
	CPUQuota        string   `yaml:"cpu_quota"`
	TasksMax        string   `yaml:"tasks_max"`
	EnvironmentFile string   `yaml:"environment_file"`
	LimitNOFILE     *yamlInt `yaml:"limit_nofile"`
	Nice            *yamlInt `yaml:"nice"`
}

// yamlInt prevents YAML float values from being silently truncated to integers.
type yamlInt int

func (i *yamlInt) UnmarshalYAML(node *yaml.Node) error {
	if node.ShortTag() != "!!int" {
		return fmt.Errorf("line %d: expected an integer", node.Line)
	}
	return node.Decode((*int)(i))
}

type SystemdSpec struct {
	TimeoutStopSec  string
	MemoryMax       string
	CPUQuota        string
	TasksMax        string
	EnvironmentFile string
	LimitNOFILE     *int
	Nice            *int
}

type Config struct {
	Hosts []HostSpec

	defaultEnv map[string]*string
	platforms  map[string]rawPlatform
	hostEnv    map[string]map[string]*string
}

type HostSpec struct {
	Name       string
	SSH        string
	Port       int
	SSHOptions []string
	Local      bool
	Sudo       bool
	BaseDir    string
	CacheDir   string
	Env        map[string]string
	UnsetEnv   []string
	Instances  []RunnerSpec
}

type RunnerSpec struct {
	Host         string
	InstanceID   string
	GroupID      string
	RunnerName   string
	RunnerDir    string
	Platform     string
	PlatformHost string
	Scope        string
	Target       string
	Version      string
	DownloadURL  string
	SHA256       string

	BaseDir       string
	CacheDir      string
	User          string
	Group         string
	Arch          string
	WorkFolder    string
	RunnerGroup   string
	Replace       bool
	Ephemeral     bool
	DisableUpdate bool
	Labels        []string
	Env           map[string]string
	UnsetEnv      []string
	Path          string
	Systemd       SystemdSpec
}

// Load reads and validates a YAML configuration file.
func Load(filename string) (*Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filename, err)
	}
	return cfg, nil
}

// Parse decodes one YAML document and validates the expanded topology.
func Parse(data []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))))
	dec.KnownFields(true)

	var raw *rawConfig
	if err := dec.Decode(&raw); err != nil && err != io.EOF {
		return nil, fmt.Errorf("decode YAML: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("expected a single YAML document")
	}
	if raw == nil {
		return nil, fmt.Errorf("empty YAML document")
	}
	return raw.resolve()
}

func (raw *rawConfig) resolve() (*Config, error) {
	if len(raw.Platforms) == 0 || len(raw.Hosts) == 0 {
		return nil, fmt.Errorf("platforms and hosts must both be non-empty maps")
	}
	if err := raw.Defaults.validate(); err != nil {
		return nil, fmt.Errorf("defaults: %w", err)
	}
	if err := validateRunnerGroup(raw.Defaults.RunnerGroup); err != nil {
		return nil, fmt.Errorf("defaults: %w", err)
	}
	for _, key := range slices.Sorted(maps.Keys(raw.Platforms)) {
		platform := raw.Platforms[key]
		host, err := platform.validate()
		if err != nil {
			return nil, fmt.Errorf("platforms.%s: %w", key, err)
		}
		platform.Host = host
		raw.Platforms[key] = platform
	}

	cfg := &Config{
		defaultEnv: raw.Defaults.Env, platforms: raw.Platforms,
		hostEnv: make(map[string]map[string]*string, len(raw.Hosts)),
	}
	for _, name := range slices.Sorted(maps.Keys(raw.Hosts)) {
		entry := raw.Hosts[name]
		if err := entry.validate(name); err != nil {
			return nil, fmt.Errorf("hosts.%s: %w", name, err)
		}
		settings := raw.Defaults.overlay(entry.rawSettings)
		host := HostSpec{
			Name: name, SSH: valueOr(entry.SSH, ""), Port: valueOr((*int)(entry.Port), 0),
			SSHOptions: stringValues(entry.SSHOptions), Local: entry.Local, Sudo: valueOr(entry.Sudo, true),
			BaseDir: valueOr(settings.BaseDir, ""), CacheDir: settings.cacheDir(),
		}
		host.Env, host.UnsetEnv = mergeEnv(cfg.defaultEnv, entry.Env)
		cfg.hostEnv[name] = entry.Env
		for i, runner := range entry.Runners {
			if runner == nil {
				return nil, fmt.Errorf("hosts.%s.runners[%d]: expected a runner entry", name, i)
			}
			platform, ok := raw.Platforms[runner.Platform]
			if !ok {
				return nil, fmt.Errorf("hosts.%s.runners[%d]: unknown platform %q", name, i, runner.Platform)
			}
			instances, err := runner.expand(name, raw.Defaults, platform, entry.rawSettings)
			if err != nil {
				return nil, fmt.Errorf("hosts.%s.runners[%d] (%s): %w", name, i, runner.ID, err)
			}
			host.Instances = append(host.Instances, instances...)
		}
		cfg.Hosts = append(cfg.Hosts, host)
	}
	if err := cfg.validateCollisions(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (r rawRunner) expand(host string, defaults rawDefaults, platform rawPlatform, hostSettings rawSettings) ([]RunnerSpec, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}

	settings := defaults.rawSettings.overlay(hostSettings).overlay(r.rawSettings)
	if settings.BaseDir == nil || settings.User == nil || settings.Arch == nil || settings.WorkFolder == nil {
		return nil, fmt.Errorf("base_dir, user, arch and work_folder must be set")
	}
	release := rawRelease{
		Version:     cmp.Or(r.Version, platform.Version),
		DownloadURL: cmp.Or(r.DownloadURL, platform.DownloadURL),
		SHA256:      cmp.Or(r.SHA256, platform.SHA256),
	}
	version, err := release.validate()
	if err != nil {
		return nil, err
	}

	spec := RunnerSpec{
		Host: host, GroupID: r.ID, Platform: r.Platform, PlatformHost: platform.Host,
		Scope: r.Scope, Target: r.Target, Version: version,
		DownloadURL: valueOr(release.DownloadURL, ""), SHA256: valueOr(release.SHA256, ""),
		BaseDir: *settings.BaseDir, CacheDir: settings.cacheDir(),
		User: *settings.User, Group: valueOr(settings.Group, ""), Arch: *settings.Arch, WorkFolder: *settings.WorkFolder,
		Replace:       valueOr(cmp.Or(r.Replace, defaults.Replace), false),
		Ephemeral:     valueOr(cmp.Or(r.Ephemeral, defaults.Ephemeral), false),
		DisableUpdate: valueOr(cmp.Or(r.DisableUpdate, defaults.DisableUpdate), false),
		Labels:        stringValues(r.Labels),
		Path:          valueOr(settings.Path, ""),
		Systemd: SystemdSpec{
			TimeoutStopSec: settings.Systemd.TimeoutStopSec, MemoryMax: settings.Systemd.MemoryMax,
			CPUQuota: settings.Systemd.CPUQuota, TasksMax: settings.Systemd.TasksMax,
			EnvironmentFile: settings.Systemd.EnvironmentFile,
			LimitNOFILE:     (*int)(settings.Systemd.LimitNOFILE), Nice: (*int)(settings.Systemd.Nice),
		},
	}
	if r.Scope != "repo" {
		var group *string
		if r.RunnerGroup.Kind != 0 {
			if err := r.RunnerGroup.Decode(&group); err != nil {
				return nil, fmt.Errorf("runner_group: %w", err)
			}
		}
		if err := validateRunnerGroup(group); err != nil {
			return nil, err
		}
		spec.RunnerGroup = valueOr(cmp.Or(group, defaults.RunnerGroup), "")
	}
	spec.Env, spec.UnsetEnv = mergeEnv(defaults.Env, platform.Env, hostSettings.Env, r.Env)

	if r.Replicas == nil {
		spec.InstanceID = r.ID
		spec.RunnerName = valueOr(r.Name, r.ID)
		spec.RunnerDir = valueOr(r.Dir, path.Join(spec.BaseDir, r.ID))
		if err := spec.validateInstance(); err != nil {
			return nil, err
		}
		return []RunnerSpec{spec}, nil
	}

	start := valueOr((*int)(r.StartIndex), 1)
	prefix := valueOr(r.NamePrefix, r.ID)
	var instances []RunnerSpec
	for offset := range int(*r.Replicas) {
		suffix := fmt.Sprintf("%02d", start+offset)
		spec.InstanceID = r.ID + "-" + suffix
		spec.RunnerName = prefix + "-" + suffix
		spec.RunnerDir = path.Join(spec.BaseDir, spec.InstanceID)
		if err := spec.validateInstance(); err != nil {
			return nil, err
		}
		instances = append(instances, spec)
	}
	return instances, nil
}

func (s rawSettings) overlay(later rawSettings) rawSettings {
	return rawSettings{
		BaseDir:    cmp.Or(later.BaseDir, s.BaseDir),
		CacheDir:   cmp.Or(later.CacheDir, s.CacheDir),
		User:       cmp.Or(later.User, s.User),
		Group:      cmp.Or(later.Group, s.Group),
		Arch:       cmp.Or(later.Arch, s.Arch),
		WorkFolder: cmp.Or(later.WorkFolder, s.WorkFolder),
		Path:       cmp.Or(later.Path, s.Path),
		Systemd: rawSystemd{
			TimeoutStopSec:  cmp.Or(later.Systemd.TimeoutStopSec, s.Systemd.TimeoutStopSec),
			MemoryMax:       cmp.Or(later.Systemd.MemoryMax, s.Systemd.MemoryMax),
			CPUQuota:        cmp.Or(later.Systemd.CPUQuota, s.Systemd.CPUQuota),
			TasksMax:        cmp.Or(later.Systemd.TasksMax, s.Systemd.TasksMax),
			EnvironmentFile: cmp.Or(later.Systemd.EnvironmentFile, s.Systemd.EnvironmentFile),
			LimitNOFILE:     cmp.Or(later.Systemd.LimitNOFILE, s.Systemd.LimitNOFILE),
			Nice:            cmp.Or(later.Systemd.Nice, s.Systemd.Nice),
		},
	}
}

func mergeEnv(layers ...map[string]*string) (map[string]string, []string) {
	env := make(map[string]string)
	unset := make(map[string]struct{})
	for _, layer := range layers {
		for key, value := range layer {
			if value == nil {
				delete(env, key)
				unset[key] = struct{}{}
			} else {
				env[key] = *value
				delete(unset, key)
			}
		}
	}
	return env, slices.Sorted(maps.Keys(unset))
}

// ResolveOrphanEnv applies platform settings when the recorded URL identifies
// exactly one configured platform.
func (cfg *Config) ResolveOrphanEnv(hostName, targetURL string) (map[string]string, []string) {
	var platform rawPlatform
	if target, err := url.Parse(strings.TrimSpace(targetURL)); err == nil && isHTTPScheme(target.Scheme) && target.User == nil {
		for _, candidate := range cfg.platforms {
			if strings.EqualFold(candidate.Host, target.Host) {
				if platform.Host != "" {
					platform = rawPlatform{}
					break
				}
				platform = candidate
			}
		}
	}
	if platform.Host != "" {
		return mergeEnv(cfg.defaultEnv, platform.Env, cfg.hostEnv[hostName])
	}
	for _, host := range cfg.Hosts {
		if host.Name == hostName {
			return maps.Clone(host.Env), slices.Clone(host.UnsetEnv)
		}
	}
	return mergeEnv(cfg.defaultEnv)
}

func (s rawSettings) cacheDir() string {
	if s.CacheDir == nil && s.BaseDir != nil {
		return path.Join(*s.BaseDir, ".cache")
	}
	return valueOr(s.CacheDir, "")
}

func valueOr[T any](value *T, fallback T) T {
	if value == nil {
		return fallback
	}
	return *value
}

func stringValues(values []*string) []string {
	var result []string
	for _, value := range values {
		result = append(result, *value)
	}
	return result
}

func (r RunnerSpec) UnitName() string {
	return "runpiper-" + r.InstanceID + ".service"
}

func (r RunnerSpec) UnitPath() string {
	return path.Join("/etc/systemd/system", r.UnitName())
}

func (r RunnerSpec) TargetURL() string {
	target := "/" + r.Target
	if r.Scope == "enterprise" {
		target = "/enterprises" + target
	}
	return (&url.URL{Scheme: "https", Host: r.PlatformHost, Path: target}).String()
}

func (r RunnerSpec) NewRunnerUIURL() string {
	return r.RunnersListUIURL() + "/new?arch=" + r.Arch + "&os=linux"
}

func (r RunnerSpec) RunnersListUIURL() string {
	const settings = "/settings/actions/runners"
	if r.Scope == "org" {
		return (&url.URL{
			Scheme: "https", Host: r.PlatformHost, Path: "/organizations/" + r.Target + settings,
		}).String()
	}
	return r.TargetURL() + settings
}

func (r RunnerSpec) NormalizeURL() string {
	return NormalizeURL(r.TargetURL())
}

func NormalizeURL(u string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(u), "/"))
}

// SelectHosts returns matching hosts in topology order.
func (cfg *Config) SelectHosts(hosts []string) ([]HostSpec, error) {
	if len(hosts) == 0 {
		return cfg.Hosts, nil
	}
	requested := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		requested[host] = false
	}
	var selected []HostSpec
	for _, host := range cfg.Hosts {
		if _, ok := requested[host.Name]; ok {
			selected = append(selected, host)
			requested[host.Name] = true
		}
	}
	for _, name := range hosts {
		if !requested[name] {
			return nil, fmt.Errorf("--host %q matches no host", name)
		}
	}
	return selected, nil
}

// SelectInstances matches instance or group IDs within the selected hosts.
func (cfg *Config) SelectInstances(hosts, only []string) ([]RunnerSpec, error) {
	selected, err := cfg.SelectHosts(hosts)
	if err != nil {
		return nil, err
	}
	matched := make(map[string]bool, len(only))
	for _, id := range only {
		matched[id] = false
	}
	var instances []RunnerSpec
	for _, host := range selected {
		for _, runner := range host.Instances {
			_, exact := matched[runner.InstanceID]
			_, group := matched[runner.GroupID]
			if len(only) == 0 || exact || group {
				instances = append(instances, runner)
			}
			if exact {
				matched[runner.InstanceID] = true
			}
			if group {
				matched[runner.GroupID] = true
			}
		}
	}
	for _, id := range only {
		if !matched[id] {
			return nil, fmt.Errorf("--only %q matches no instance in selected hosts", id)
		}
	}
	return instances, nil
}
