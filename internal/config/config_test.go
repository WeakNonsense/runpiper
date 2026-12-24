package config

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
)

const (
	basicDefaults = "base_dir: /srv/runners, user: bot, arch: auto, work_folder: _work"
	basicPlatform = "host: github.example, version: latest"
	basicHost     = "ssh: ssh-alias"
	basicRunner   = "id: agent, platform: public, scope: org, target: Example"
)

func fixture(defaults, platform, host, runner string) string {
	return fmt.Sprintf(`defaults: {%s}
platforms:
  public: {%s}
hosts:
  primary:
    %s
    runners:
      - {%s}
`, defaults, platform, strings.ReplaceAll(host, ", ", "\n    "), runner)
}

func parseFixture(t *testing.T, yaml string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func requireError(t *testing.T, yaml, fragment string) {
	t.Helper()
	cfg, err := Parse([]byte(yaml))
	if err == nil || !strings.Contains(err.Error(), fragment) {
		t.Fatalf("Parse() returned config=%v, error=%v, want error containing %q", cfg, err, fragment)
	}
}

func TestStrictYAML(t *testing.T) {
	valid := fixture(basicDefaults, basicPlatform, basicHost, basicRunner)
	parseFixture(t, "\xEF\xBB\xBF"+valid+"\n# trailing comment\n")
	parseFixture(t, valid+"...\n")

	tests := []struct{ name, input, want string }{
		{"empty", "", "empty YAML document"},
		{"comments only", "# comment\n", "empty YAML document"},
		{"empty document", "---\n", "empty YAML document"},
		{"null", "null\n", "empty YAML document"},
		{"empty map", "{}\n", "non-empty maps"},
		{"empty platforms", strings.Replace(valid, "  public: {host: github.example, version: latest}\n", "", 1), "non-empty maps"},
		{"empty hosts", "platforms: {public: {host: github.example, version: latest}}\nhosts: {}\n", "non-empty maps"},
		{"non-map document", "- one\n- two\n", "decode YAML"},
		{"bad syntax", valid + "bad: [\n", "decode YAML"},
		{"multiple documents", valid + "---\n" + valid, "single YAML document"},
		{"second null document", valid + "---\nnull\n", "single YAML document"},
		{"second empty document", valid + "---\n", "single YAML document"},
		{"malformed second document", valid + "---\nbad: [\n", "single YAML document"},
		{"unknown root", valid + "unknown: true\n", "field unknown"},
		{"unknown defaults", fixture(basicDefaults+", replicas: 3", basicPlatform, basicHost, basicRunner), "field replicas"},
		{"unknown platform", fixture(basicDefaults, basicPlatform+", base_dir: /wrong", basicHost, basicRunner), "field base_dir"},
		{"unknown host", fixture(basicDefaults, basicPlatform, basicHost+", version: latest", basicRunner), "field version"},
		{"unknown runner", fixture(basicDefaults, basicPlatform, basicHost, basicRunner+", sudo: false"), "field sudo"},
		{"unknown systemd", fixture(basicDefaults+", systemd: {unknown: true}", basicPlatform, basicHost, basicRunner), "field unknown"},
		{"duplicate key", fixture(basicDefaults, basicPlatform, basicHost, basicRunner+", id: another"), "already defined"},
		{"null host", "platforms: {public: {host: github.example, version: latest}}\nhosts: {primary: null}\n", "exactly one"},
		{"null platform", "platforms: {public: null}\nhosts: {primary: {local: true}}\n", "platform host"},
		{"null runner", strings.Replace(valid, "- {"+basicRunner+"}", "- null", 1), "expected a runner entry"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requireError(t, tc.input, tc.want)
		})
	}
}

func TestEnvInheritanceAndOrphanResolution(t *testing.T) {
	cfg := parseFixture(t, `
defaults:
  env: {PROXY: default, LANG: C, DROP: default, EMPTY: "", INHERITED_UNSET: null}
  base_dir: /srv/runners
  user: bot
  arch: auto
  work_folder: _work
platforms:
  private:
    host: https://github.example:8443/
    version: latest
    env: {PROXY: null, LANG: platform, DROP: platform, PLATFORM_ONLY: yes}
  shared-a: {host: shared.example, version: latest, env: {PROXY: a}}
  shared-b: {host: SHARED.example, version: latest, env: {PROXY: b}}
hosts:
  primary:
    local: true
    env:
      LANG: host
      DROP:
      HOST_ONLY: host
    runners:
      - id: agent
        platform: private
        scope: org
        target: Example
        env: {PROXY: runner, LANG: null, RUNNER_ONLY: runner, EMPTY: null}
`)
	check := func(env map[string]string, unset []string, wantEnv map[string]string, wantUnset []string) {
		t.Helper()
		if !reflect.DeepEqual(env, wantEnv) || !reflect.DeepEqual(unset, wantUnset) {
			t.Fatalf("env=%q, unset=%q; want env=%q, unset=%q", env, unset, wantEnv, wantUnset)
		}
	}
	host := cfg.Hosts[0]
	runner := host.Instances[0]
	check(runner.Env, runner.UnsetEnv, map[string]string{"PROXY": "runner", "HOST_ONLY": "host", "PLATFORM_ONLY": "yes", "RUNNER_ONLY": "runner"},
		[]string{"DROP", "EMPTY", "INHERITED_UNSET", "LANG"})
	wantHost := map[string]string{"PROXY": "default", "LANG": "host", "EMPTY": "", "HOST_ONLY": "host"}
	check(host.Env, host.UnsetEnv, wantHost, []string{"DROP", "INHERITED_UNSET"})
	env, unset := cfg.ResolveOrphanEnv("primary", " HTTPS://GITHUB.EXAMPLE:8443/org/ ")
	check(env, unset, map[string]string{"LANG": "host", "EMPTY": "", "HOST_ONLY": "host", "PLATFORM_ONLY": "yes"},
		[]string{"DROP", "INHERITED_UNSET", "PROXY"})
	for _, url := range []string{"https://unmatched.example/org", "https://github.example/org", "https://shared.example/org",
		"https://github.example:8443.unmatched.example/org", "https://admin@github.example:8443/org", "%", ""} {
		env, unset := cfg.ResolveOrphanEnv("primary", url)
		check(env, unset, wantHost, []string{"DROP", "INHERITED_UNSET"})
		env["PROXY"], unset[0] = "changed", "CHANGED"
	}
}

func TestPathInheritance(t *testing.T) {
	for _, tc := range []struct{ name, host, runner, want string }{
		{"omitted", "", "", "/default/bin:/usr/bin"},
		{"host override", "\n    path: /host/bin", "", "/host/bin"},
		{"runner override", "\n    path: /host/bin", ", path: /runner/bin", "/runner/bin"},
		{"host clears", "\n    path: \"\"", "", ""},
		{"runner clears", "", ", path: \"\"", ""},
		{"host null inherits", "\n    path: null", "", "/default/bin:/usr/bin"},
		{"runner null inherits", "\n    path: /host/bin", ", path: null", "/host/bin"},
		{"runner null inherits empty", "\n    path: \"\"", ", path: null", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := parseFixture(t, fixture(basicDefaults+", path: /default/bin:/usr/bin", basicPlatform, basicHost+tc.host, basicRunner+tc.runner))
			if got := cfg.Hosts[0].Instances[0].Path; got != tc.want {
				t.Errorf("path=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestEnvAndPathValidation(t *testing.T) {
	for _, tc := range []struct{ name, field, want string }{
		{"invalid null key", "env: {bad-key: null}", "invalid env key"},
		{"PATH value", "env: {PATH: /usr/bin}", "use the path field"},
		{"PATH null", "env: {PATH: null}", "use the path field"},
		{"newline", `env: {KEY: "path\nnext"}`, "line break"},
		{"carriage return", `env: {KEY: "path\rnext"}`, "line break"},
		{"NUL", `env: {KEY: "path\0next"}`, "NUL"},
		{"path tab", `path: "/bin\t:/usr/bin"`, "path contains a control character"},
		{"path NUL", `path: "/bin\0"`, "path contains a control character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireError(t, fixture(basicDefaults+", "+tc.field, basicPlatform, basicHost, basicRunner), tc.want)
			requireError(t, fixture(basicDefaults, basicPlatform, basicHost+"\n    "+tc.field, basicRunner), tc.want)
			requireError(t, fixture(basicDefaults, basicPlatform, basicHost, basicRunner+", "+tc.field), tc.want)
			if strings.HasPrefix(tc.field, "env:") {
				requireError(t, fixture(basicDefaults, basicPlatform+", "+tc.field, basicHost, basicRunner), tc.want)
			}
		})
	}
	requireError(t, fixture(basicDefaults, basicPlatform+", path: /usr/bin", basicHost, basicRunner), "field path not found")
}

func TestMerge(t *testing.T) {
	const checksum = "0123456789abcdef0123456789abcdef0123456789ABCDEF0123456789abcdef"
	cfg := parseFixture(t, `
defaults:
  base_dir: /defaults
  cache_dir: /default-cache
  user: default_user
  group: default_group
  arch: auto
  work_folder: default_work
  runner_group: Default
  replace: true
  ephemeral: true
  disable_update: true
  env: {DEFAULT: one, SHARED: default, PLATFORM_ONLY: default}
  systemd:
    timeout_stop_sec: 5min
    memory_max: 8G
    tasks_max: 4096
    limit_nofile: 4096
    nice: -5
platforms:
  public:
    host: HTTP://GitHub.Example///
    version: v2.338.2
    download_url: https://downloads.example/runner-{arch}-{version}.tar.gz
    sha256: `+checksum+`
    env: {PLATFORM: two, SHARED: platform, PLATFORM_ONLY: platform, HOST_ONLY: platform}
hosts:
  zeta: {local: true, runners: []}
  alpha:
    ssh: bot@linux-host
    port: 2222
    ssh_options: ["ServerAliveInterval=10", "SendEnv LANG"]
    sudo: false
    base_dir: /host
    user: host_user
    group: host_group
    arch: x64
    work_folder: host_work
    env: {HOST: three, SHARED: host, HOST_ONLY: host}
    systemd: {memory_max: 16G, cpu_quota: 400%, limit_nofile: 65536, nice: 3}
    runners:
      - id: org-agent
        platform: public
        scope: org
        target: Team
        base_dir: /runner
        cache_dir: /runner-cache
        user: runner_user
        group: runner_group
        arch: arm
        work_folder: jobs/nested
        runner_group: Private Group
        replace: false
        ephemeral: false
        disable_update: false
        labels: [linux, "custom label"]
        env: {RUNNER: four, SHARED: "", QUOTED: "spaces % ' and \"", DEFAULT: overridden}
        version: v2.339.1
        download_url: http://mirror.example/{version}/{arch}
        sha256: `+strings.ToLower(checksum)+`
        systemd: {timeout_stop_sec: "", tasks_max: infinity, nice: 0, environment_file: /etc/runpiper/runner.env}
      - {id: repo-agent, platform: public, scope: repo, target: Team/Store}
      - {id: enterprise-agent, platform: public, scope: enterprise, target: Parent}
`)
	if len(cfg.Hosts) != 2 || cfg.Hosts[0].Name != "alpha" || cfg.Hosts[1].Name != "zeta" {
		t.Fatalf("unexpected host ordering: %+v", cfg.Hosts)
	}
	alpha, zeta := cfg.Hosts[0], cfg.Hosts[1]
	if alpha.Sudo || alpha.Local || alpha.SSH != "bot@linux-host" || alpha.Port != 2222 ||
		!reflect.DeepEqual(alpha.SSHOptions, []string{"ServerAliveInterval=10", "SendEnv LANG"}) {
		t.Fatalf("unexpected SSH host: %+v", alpha)
	}
	if !zeta.Sudo || !zeta.Local || len(zeta.Instances) != 0 {
		t.Fatalf("unexpected empty local host: %+v", zeta)
	}
	r, repo, enterprise := alpha.Instances[0], alpha.Instances[1], alpha.Instances[2]
	if r.Host != "alpha" || r.BaseDir != "/runner" || r.CacheDir != "/runner-cache" ||
		r.User != "runner_user" || r.Group != "runner_group" || r.Arch != "arm" || r.WorkFolder != "jobs/nested" {
		t.Fatalf("runner overrides not applied: %+v", r)
	}
	if r.RunnerGroup != "Private Group" || r.Replace || r.Ephemeral || r.DisableUpdate ||
		!reflect.DeepEqual(r.Labels, []string{"linux", "custom label"}) {
		t.Fatalf("registration overrides not applied: %+v", r)
	}
	wantEnv := map[string]string{
		"DEFAULT": "overridden", "PLATFORM_ONLY": "platform", "HOST_ONLY": "host",
		"PLATFORM": "two", "HOST": "three", "RUNNER": "four", "SHARED": "", "QUOTED": `spaces % ' and "`,
	}
	if !reflect.DeepEqual(r.Env, wantEnv) {
		t.Errorf("merged env = %v, want %v", r.Env, wantEnv)
	}
	wantSystemd := SystemdSpec{
		TimeoutStopSec: "5min", MemoryMax: "16G", CPUQuota: "400%", TasksMax: "infinity",
		EnvironmentFile: "/etc/runpiper/runner.env", LimitNOFILE: new(65536), Nice: new(0),
	}
	if !reflect.DeepEqual(r.Systemd, wantSystemd) {
		t.Errorf("merged systemd = %+v, want %+v", r.Systemd, wantSystemd)
	}
	if r.PlatformHost != "GitHub.Example" || r.Platform != "public" || r.Version != "2.339.1" ||
		r.DownloadURL != "http://mirror.example/{version}/{arch}" || r.SHA256 != strings.ToLower(checksum) {
		t.Errorf("unexpected runner release: %+v", r)
	}
	if repo.BaseDir != "/host" || repo.CacheDir != "/default-cache" || repo.User != "host_user" ||
		repo.Group != "host_group" || repo.Arch != "x64" || repo.WorkFolder != "host_work" ||
		repo.Version != "2.338.2" || repo.DownloadURL != "https://downloads.example/runner-{arch}-{version}.tar.gz" ||
		repo.SHA256 != checksum {
		t.Errorf("unexpected host and platform inheritance: %+v", repo)
	}
	if repo.RunnerGroup != "" || !repo.Replace || !repo.Ephemeral || !repo.DisableUpdate ||
		repo.Env["SHARED"] != "host" || repo.Env["DEFAULT"] != "one" || repo.Env["RUNNER"] != "" ||
		repo.Systemd.TasksMax != "4096" || valueOr(repo.Systemd.Nice, -99) != 3 {
		t.Errorf("unexpected repo inheritance: %+v", repo)
	}
	if enterprise.RunnerGroup != "Default" {
		t.Errorf("enterprise did not inherit default runner group: %+v", enterprise)
	}
}

func TestCacheAndGroupFallback(t *testing.T) {
	tests := []struct{ name, defaults, host, runner, wantCache, wantGroup string }{
		{"omitted", basicDefaults, basicHost, basicRunner, "/srv/runners/.cache", ""},
		{"host base", basicDefaults, basicHost + ", base_dir: /host", basicRunner, "/host/.cache", ""},
		{"runner base", basicDefaults, basicHost + ", base_dir: /host", basicRunner + ", base_dir: /runner", "/runner/.cache", ""},
		{"defaults", basicDefaults + ", cache_dir: /cache/default, group: default_group", basicHost, basicRunner + ", base_dir: /runner", "/cache/default", "default_group"},
		{"host overrides", basicDefaults + ", cache_dir: /cache/default, group: default_group", basicHost + ", cache_dir: /cache/host, group: host_group", basicRunner, "/cache/host", "host_group"},
		{"runner overrides", basicDefaults + ", cache_dir: /cache/default, group: default_group", basicHost + ", cache_dir: /cache/host, group: host_group", basicRunner + ", cache_dir: /cache/runner, group: runner_group", "/cache/runner", "runner_group"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := parseFixture(t, fixture(tc.defaults, basicPlatform, tc.host, tc.runner)).Hosts[0].Instances[0]
			if r.CacheDir != tc.wantCache || r.Group != tc.wantGroup {
				t.Errorf("cache_dir=%q group=%q, want %q %q", r.CacheDir, r.Group, tc.wantCache, tc.wantGroup)
			}
		})
	}
}

func TestHostDirectoriesWithoutInstances(t *testing.T) {
	for _, tc := range []struct {
		name, defaults, host, baseDir, cacheDir string
	}{
		{"defaults", basicDefaults, basicHost, "/srv/runners", "/srv/runners/.cache"},
		{"host base", basicDefaults, basicHost + ", base_dir: /host", "/host", "/host/.cache"},
		{"default cache", basicDefaults + ", cache_dir: /default-cache", basicHost + ", base_dir: /host", "/host", "/default-cache"},
		{"host cache", basicDefaults + ", cache_dir: /default-cache", basicHost + ", cache_dir: /host-cache", "/srv/runners", "/host-cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			yaml := fixture(tc.defaults, basicPlatform, tc.host, basicRunner)
			yaml = strings.Replace(yaml, "runners:\n      - {"+basicRunner+"}", "runners: []", 1)
			host := parseFixture(t, yaml).Hosts[0]
			if len(host.Instances) != 0 || host.BaseDir != tc.baseDir || host.CacheDir != tc.cacheDir {
				t.Fatalf("unexpected empty host: %+v", host)
			}
		})
	}
}

func TestHostCacheOverlapWithRunnerCacheOverride(t *testing.T) {
	yaml := fixture(basicDefaults, basicPlatform, basicHost,
		basicRunner+", dir: /srv/runners/.cache/agent, cache_dir: /runner-cache")
	requireError(t, yaml, `overlaps cache_dir "/srv/runners/.cache"`)
}

func TestExampleConfig(t *testing.T) {
	if _, err := Load("../../config/config.example.yaml"); err != nil {
		t.Fatal(err)
	}
}

func TestExpansion(t *testing.T) {
	tests := []struct {
		name, fields     string
		ids, names, dirs []string
	}{
		{"single defaults", "", []string{"agent"}, []string{"agent"}, []string{"/srv/runners/agent"}},
		{"single overrides", ", name: Custom Agent, dir: /custom/agent", []string{"agent"}, []string{"Custom Agent"}, []string{"/custom/agent"}},
		{"one replica", ", replicas: 1", []string{"agent-01"}, []string{"agent-01"}, []string{"/srv/runners/agent-01"}},
		{"replica options", ", replicas: 2, start_index: 9, name_prefix: Runner", []string{"agent-09", "agent-10"}, []string{"Runner-09", "Runner-10"}, []string{"/srv/runners/agent-09", "/srv/runners/agent-10"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			instances := parseFixture(t, fixture(basicDefaults, basicPlatform, basicHost, basicRunner+tc.fields)).Hosts[0].Instances
			if len(instances) != len(tc.ids) {
				t.Fatalf("got %d instances, want %d", len(instances), len(tc.ids))
			}
			for i, r := range instances {
				if r.InstanceID != tc.ids[i] || r.GroupID != "agent" || r.RunnerName != tc.names[i] || r.RunnerDir != tc.dirs[i] {
					t.Errorf("unexpected instance at index %d: %+v", i, r)
				}
			}
		})
	}
	a := parseFixture(t, fixture(basicDefaults, basicPlatform, basicHost, basicRunner+", replicas: 99")).Hosts[0].Instances
	b := parseFixture(t, fixture(basicDefaults, basicPlatform, basicHost, basicRunner+", replicas: 100")).Hosts[0].Instances
	if len(a) != 99 || len(b) != 100 || !reflect.DeepEqual(a, b[:99]) ||
		a[0].InstanceID != "agent-01" || a[98].InstanceID != "agent-99" ||
		b[99].InstanceID != "agent-100" || b[99].RunnerName != "agent-100" {
		t.Fatal("scaling from 99 to 100 changed existing instances or produced incorrect padding")
	}
}

func TestURLAndUnitHelpers(t *testing.T) {
	tests := []struct{ scope, target, targetPath, uiPath string }{
		{"org", "Team", "/Team", "/organizations/Team/settings/actions/runners"},
		{"repo", "Team/Repo", "/Team/Repo", "/Team/Repo/settings/actions/runners"},
		{"enterprise", "Company", "/enterprises/Company", "/enterprises/Company/settings/actions/runners"},
	}
	for _, tc := range tests {
		t.Run(tc.scope, func(t *testing.T) {
			r := RunnerSpec{InstanceID: "agent-01", PlatformHost: "GitHub.Example", Arch: "arm64", Scope: tc.scope, Target: tc.target}
			const origin = "https://GitHub.Example"
			if r.TargetURL() != origin+tc.targetPath || r.NormalizeURL() != strings.ToLower(origin+tc.targetPath) ||
				r.RunnersListUIURL() != origin+tc.uiPath || r.NewRunnerUIURL() != origin+tc.uiPath+"/new?arch=arm64&os=linux" {
				t.Errorf("target=%q normalized=%q new=%q list=%q", r.TargetURL(), r.NormalizeURL(), r.NewRunnerUIURL(), r.RunnersListUIURL())
			}
			if r.UnitName() != "runpiper-agent-01.service" || r.UnitPath() != "/etc/systemd/system/runpiper-agent-01.service" {
				t.Errorf("unit name=%q path=%q", r.UnitName(), r.UnitPath())
			}
		})
	}
	if got := NormalizeURL(" \tHTTPS://GitHub.Example/Team///\r\n"); got != "https://github.example/team" {
		t.Errorf("NormalizeURL() = %q", got)
	}
}

func TestSelection(t *testing.T) {
	cfg := parseFixture(t, fixture(basicDefaults, basicPlatform, basicHost, basicRunner+", replicas: 2")+`  alpha:
    local: true
    runners:
      - {id: agent, platform: public, scope: org, target: Other}
      - {id: solo, platform: public, scope: repo, target: Example/Store}
  empty: {local: true}
`)
	hostCases := []struct {
		name         string
		filter, want []string
		err          string
	}{
		{"all", nil, []string{"alpha", "empty", "primary"}, ""},
		{"sorted and deduped", []string{"primary", "alpha", "primary"}, []string{"alpha", "primary"}, ""},
		{"empty host", []string{"empty"}, []string{"empty"}, ""},
		{"any missing", []string{"alpha", "missing"}, nil, `--host "missing"`},
		{"empty token", []string{""}, nil, `--host ""`},
	}
	for _, tc := range hostCases {
		t.Run("hosts/"+tc.name, func(t *testing.T) {
			hosts, err := cfg.SelectHosts(tc.filter)
			var names []string
			for _, h := range hosts {
				names = append(names, h.Name)
			}
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || hosts != nil {
					t.Fatalf("SelectHosts() = %v, %v, want %s", hosts, err, tc.err)
				}
			} else if err != nil || !reflect.DeepEqual(names, tc.want) {
				t.Fatalf("SelectHosts() = %v, %v, want %v", names, err, tc.want)
			}
		})
	}

	instanceCases := []struct {
		name              string
		hosts, only, want []string
		err               string
	}{
		{"all", nil, nil, []string{"alpha/agent", "alpha/solo", "primary/agent-01", "primary/agent-02"}, ""},
		{"host", []string{"primary"}, nil, []string{"primary/agent-01", "primary/agent-02"}, ""},
		{"instance", nil, []string{"agent-02"}, []string{"primary/agent-02"}, ""},
		{"group across hosts", nil, []string{"agent"}, []string{"alpha/agent", "primary/agent-01", "primary/agent-02"}, ""},
		{"overlapping filters", nil, []string{"agent-02", "agent", "solo", "agent"}, []string{"alpha/agent", "alpha/solo", "primary/agent-01", "primary/agent-02"}, ""},
		{"empty host without only", []string{"empty"}, nil, nil, ""},
		{"empty host with only", []string{"empty"}, []string{"agent"}, nil, `--only "agent"`},
		{"only on excluded host", []string{"alpha"}, []string{"agent-01"}, nil, `--only "agent-01"`},
		{"any missing only", nil, []string{"agent", "nope"}, nil, `--only "nope"`},
		{"empty token", nil, []string{""}, nil, `--only ""`},
		{"host validated first", []string{"missing"}, []string{"agent"}, nil, `--host "missing"`},
	}
	for _, tc := range instanceCases {
		t.Run("instances/"+tc.name, func(t *testing.T) {
			instances, err := cfg.SelectInstances(tc.hosts, tc.only)
			var names []string
			for _, r := range instances {
				names = append(names, r.Host+"/"+r.InstanceID)
			}
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) || instances != nil {
					t.Fatalf("SelectInstances() = %v, %v, want %s", instances, err, tc.err)
				}
			} else if err != nil || !reflect.DeepEqual(names, tc.want) {
				t.Fatalf("SelectInstances() = %v, %v, want %v", names, err, tc.want)
			}
		})
	}
}

func TestValidation(t *testing.T) {
	tests := []struct{ name, level, input, want string }{
		{"missing connection", "host", "local: false", "exactly one"},
		{"both local and ssh", "host", "local: true, ssh: remote", "exactly one"},
		{"empty ssh", "host", "ssh: ''", "invalid ssh"},
		{"ssh leading hyphen", "host", "ssh: -remote", "invalid ssh"},
		{"ssh whitespace", "host", "ssh: remote host", "invalid ssh"},
		{"ssh control", "host", `ssh: "remote\x7f"`, "invalid ssh"},
		{"local port", "host", "local: true, port: 22", "local hosts"},
		{"local empty options", "host", "local: true, ssh_options: []", "local hosts"},
		{"port zero", "host", basicHost + ", port: 0", "port must"},
		{"port too large", "host", basicHost + ", port: 65536", "port must"},
		{"port float", "host", basicHost + ", port: 22.5", "expected an integer"},
		{"empty ssh option", "host", basicHost + ", ssh_options: ['']", "ssh_options[0]"},
		{"null ssh option", "host", basicHost + ", ssh_options: [null]", "ssh_options[0]"},
		{"CR ssh option", "host", basicHost + `, ssh_options: ["SendEnv\rLANG"]`, "ssh_options[0]"},
		{"LF ssh option", "host", basicHost + `, ssh_options: ["SendEnv\nLANG"]`, "ssh_options[0]"},
		{"control ssh option", "host", basicHost + `, ssh_options: ["SendEnv\tLANG"]`, "ssh_options[0]"},
		{"missing base dir", "defaults", "user: bot, arch: auto, work_folder: _work", "base_dir"},
		{"empty base dir", "runner", basicRunner + ", base_dir: ''", "base_dir"},
		{"unclean base dir", "runner", basicRunner + ", base_dir: /srv/../runners", "base_dir"},
		{"relative cache dir", "runner", basicRunner + ", cache_dir: relative", "cache_dir"},
		{"empty cache dir", "runner", basicRunner + ", cache_dir: ''", "cache_dir"},
		{"root user in defaults", "defaults", strings.Replace(basicDefaults, "user: bot", "user: root", 1), "runner user must be non-root"},
		{"root user on host", "host", basicHost + ", user: root", "runner user must be non-root"},
		{"root user on runner", "runner", basicRunner + ", user: root", "runner user must be non-root"},
		{"user uppercase", "runner", basicRunner + ", user: Root", "invalid user"},
		{"user starts digit", "runner", basicRunner + ", user: 1bot", "invalid user"},
		{"user too long", "runner", basicRunner + ", user: " + strings.Repeat("a", 33), "invalid user"},
		{"empty user", "runner", basicRunner + ", user: ''", "invalid user"},
		{"group punctuation", "runner", basicRunner + ", group: bad.group", "invalid group"},
		{"empty group", "runner", basicRunner + ", group: ''", "invalid group"},
		{"unknown platform", "runner", "id: agent, platform: other, scope: org, target: Team", "unknown platform"},
		{"empty platform host", "platform", "host: https:///, version: latest", "platform host"},
		{"platform host whitespace", "platform", "host: github example, version: latest", "platform host"},
		{"platform host control", "platform", `host: "github\x1fexample", version: latest`, "platform host"},
		{"platform host path", "platform", "host: https://github.example/extra/, version: latest", "platform host"},
		{"platform host userinfo", "platform", "host: user@github.example, version: latest", "platform host"},
		{"platform host query", "platform", "host: 'github.example?key=value', version: latest", "platform host"},
		{"platform host fragment", "platform", "host: github.example#fragment, version: latest", "platform host"},
		{"unsupported host scheme", "platform", "host: ftp://github.example, version: latest", "platform host"},
		{"missing version", "platform", "host: github.example", "version"},
		{"partial version", "platform", "host: github.example, version: '2.3'", "version"},
		{"prerelease", "platform", "host: github.example, version: 2.3.4-rc1", "version"},
		{"build metadata", "platform", "host: github.example, version: 2.3.4+1", "version"},
		{"prefixed latest", "platform", "host: github.example, version: vlatest", "version"},
		{"runner invalid version", "runner", basicRunner + ", version: '2.3'", "version"},
		{"latest with custom download", "platform", basicPlatform + ", download_url: https://mirror.example/a", "download_url requires"},
		{"runner latest with inherited download", "runnerRelease", basicRunner + ", version: latest", "download_url requires"},
		{"url wrong scheme", "platform", "host: github.example, version: 1.2.3, download_url: ftp://mirror.example/a", "download_url"},
		{"url no authority", "platform", "host: github.example, version: 1.2.3, download_url: https:///path", "download_url"},
		{"url no scheme separator", "platform", "host: github.example, version: 1.2.3, download_url: https:path", "download_url"},
		{"url whitespace", "runner", basicRunner + ", version: 1.2.3, download_url: https://example/a b", "download_url"},
		{"url control", "runner", basicRunner + `, version: 1.2.3, download_url: "https://example/a\x7fb"`, "download_url"},
		{"empty URL", "runner", basicRunner + ", version: 1.2.3, download_url: ''", "download_url"},
		{"short hash", "platform", basicPlatform + ", sha256: abcd", "sha256"},
		{"long hash", "platform", basicPlatform + ", sha256: " + strings.Repeat("a", 65), "sha256"},
		{"non-hex hash", "runner", basicRunner + ", sha256: " + strings.Repeat("z", 64), "sha256"},
		{"empty hash", "runner", basicRunner + ", sha256: ''", "sha256"},
		{"missing ID", "runner", "platform: public, scope: org, target: Team", "invalid id"},
		{"ID invalid prefix", "runner", strings.Replace(basicRunner, "agent", "-agent", 1), "invalid id"},
		{"ID invalid character", "runner", strings.Replace(basicRunner, "agent", "bad/id", 1), "invalid id"},
		{"too long ID", "runner", strings.Replace(basicRunner, "agent", strings.Repeat("x", 129), 1), "invalid id"},
		{"expanded ID too long", "runner", strings.Replace(basicRunner, "agent", strings.Repeat("x", 126), 1) + ", replicas: 1, name_prefix: short", "invalid instance_id"},
		{"invalid scope", "runner", strings.Replace(basicRunner, "scope: org", "scope: user", 1), "invalid scope"},
		{"empty target", "runner", strings.Replace(basicRunner, "Example", "''", 1), "invalid target"},
		{"target whitespace", "runner", strings.Replace(basicRunner, "Example", "Example Org", 1), "invalid target"},
		{"target control", "runner", strings.Replace(basicRunner, "Example", `"Example\x7fOrg"`, 1), "invalid target"},
		{"target percent", "runner", strings.Replace(basicRunner, "Example", "Example%20Org", 1), "invalid target"},
		{"org slash", "runner", strings.Replace(basicRunner, "Example", "Team/Repo", 1), "single segment"},
		{"enterprise slash", "runner", "id: agent, platform: public, scope: enterprise, target: Team/Repo", "single segment"},
		{"repo missing owner", "runner", "id: agent, platform: public, scope: repo, target: /Repo", "owner/repo"},
		{"repo missing repo", "runner", "id: agent, platform: public, scope: repo, target: Owner/", "owner/repo"},
		{"repo no slash", "runner", "id: agent, platform: public, scope: repo, target: Owner", "owner/repo"},
		{"repo too many segments", "runner", "id: agent, platform: public, scope: repo, target: A/B/C", "owner/repo"},
		{"repo group provided", "runner", "id: agent, platform: public, scope: repo, target: Team/Repo, runner_group: Private", "runner_group is forbidden"},
		{"repo empty group", "runner", "id: agent, platform: public, scope: repo, target: Team/Repo, runner_group: ''", "runner_group is forbidden"},
		{"repo null group", "runner", "id: agent, platform: public, scope: repo, target: Team/Repo, runner_group: null", "runner_group is forbidden"},
		{"runner name empty", "runner", basicRunner + ", name: ''", "runner_name"},
		{"runner name too long", "runner", basicRunner + ", name: " + strings.Repeat("é", 65), "runner_name"},
		{"runner name leading hyphen", "runner", basicRunner + ", name: -agent", "runner_name"},
		{"runner name CR LF", "runner", basicRunner + `, name: "agent\r\nmore"`, "runner_name"},
		{"runner name control", "runner", basicRunner + `, name: "agent\tmore"`, "runner_name"},
		{"replica prefix leading hyphen", "runner", basicRunner + ", replicas: 1, name_prefix: -agent", "runner_name"},
		{"replica prefix empty", "runner", basicRunner + ", replicas: 1, name_prefix: ''", "runner_name"},
		{"expanded name too long", "runner", basicRunner + ", replicas: 1, name_prefix: " + strings.Repeat("x", 62), "runner_name"},
		{"runner group leading hyphen", "runner", basicRunner + ", runner_group: -group", "runner_group"},
		{"runner group control", "runner", basicRunner + `, runner_group: "bad\x7fgroup"`, "runner_group"},
		{"runner group mapping", "runner", basicRunner + ", runner_group: {bad: group}", "runner_group"},
		{"default runner group CR LF", "defaults", basicDefaults + `, runner_group: "bad\r\ngroup"`, "runner_group"},
		{"empty label", "runner", basicRunner + ", labels: ['']", "labels[0]"},
		{"null label", "runner", basicRunner + ", labels: [null]", "labels[0]"},
		{"comma in label", "runner", basicRunner + ", labels: ['linux,x64']", "labels[0]"},
		{"CR LF label", "runner", basicRunner + `, labels: ["linux\r\nx64"]`, "labels[0]"},
		{"control label", "runner", basicRunner + `, labels: ["linux\t64"]`, "labels[0]"},
		{"invalid arch", "runner", basicRunner + ", arch: amd64", "invalid arch"},
		{"empty arch", "runner", basicRunner + ", arch: ''", "invalid arch"},
		{"invalid env key", "platform", basicPlatform + ", env: {BAD-KEY: value}", "env key"},
		{"env key starts digit", "runner", basicRunner + ", env: {'1BAD': value}", "env key"},
		{"env value CR", "host", basicHost + `, env: {GOOD: "bad\rvalue"}`, "line break"},
		{"env value LF", "runner", basicRunner + `, env: {GOOD: "bad\nvalue"}`, "line break"},
		{"no replicas allowed with prefix", "runner", basicRunner + ", name_prefix: ''", "require replicas"},
		{"no replicas allowed with index", "runner", basicRunner + ", start_index: 1", "require replicas"},
		{"replicas with name", "runner", basicRunner + ", replicas: 1, name: ''", "forbidden with replicas"},
		{"replicas with dir", "runner", basicRunner + ", replicas: 1, dir: ''", "forbidden with replicas"},
		{"replicas zero", "runner", basicRunner + ", replicas: 0", "replicas must"},
		{"replicas negative", "runner", basicRunner + ", replicas: -1", "replicas must"},
		{"replicas fractional", "runner", basicRunner + ", replicas: 1.9", "expected an integer"},
		{"start index zero", "runner", basicRunner + ", replicas: 1, start_index: 0", "start_index must"},
		{"start index negative", "runner", basicRunner + ", replicas: 1, start_index: -1", "start_index must"},
		{"start index overflow", "runner", basicRunner + fmt.Sprintf(", replicas: 2, start_index: %d", math.MaxInt), "supported index range"},
		{"dir equals base dir", "runner", basicRunner + ", dir: /srv/runners", "equal base_dir"},
		{"dir equals cache dir", "runner", basicRunner + ", dir: /srv/runners/.cache", "overlaps cache_dir"},
		{"relative environment file", "runner", basicRunner + ", systemd: {environment_file: relative}", "environment_file"},
		{"unsafe environment file", "runner", basicRunner + ", systemd: {environment_file: /etc/%file}", "environment_file"},
		{"unclean environment file", "runner", basicRunner + ", systemd: {environment_file: /etc/../file}", "environment_file"},
		{"environment file control", "runner", basicRunner + `, systemd: {environment_file: "/etc/\tfile"}`, "environment_file"},
		{"limit zero", "runner", basicRunner + ", systemd: {limit_nofile: 0}", "limit_nofile"},
		{"limit negative", "runner", basicRunner + ", systemd: {limit_nofile: -1}", "limit_nofile"},
		{"nice too low", "runner", basicRunner + ", systemd: {nice: -21}", "systemd.nice"},
		{"nice too high", "runner", basicRunner + ", systemd: {nice: 20}", "systemd.nice"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defaults, platform, host, runner := basicDefaults, basicPlatform, basicHost, basicRunner
			switch tc.level {
			case "defaults":
				defaults = tc.input
			case "platform":
				platform = tc.input
			case "host":
				host = tc.input
			case "runner":
				runner = tc.input
			case "runnerRelease":
				platform = "host: github.example, version: 1.2.3, download_url: https://mirror.example/a"
				runner = tc.input
			}
			requireError(t, fixture(defaults, platform, host, runner), tc.want)
		})
	}
	for _, name := range []string{"-invalid", "with space", strings.Repeat("x", 129)} {
		t.Run("host key "+name, func(t *testing.T) {
			valid := fixture(basicDefaults, basicPlatform, basicHost, basicRunner)
			requireError(t, strings.Replace(valid, "primary:", name+":", 1), "invalid host key")
		})
	}
	for _, field := range []string{"timeout_stop_sec", "memory_max", "cpu_quota", "tasks_max"} {
		t.Run("systemd control "+field, func(t *testing.T) {
			runner := basicRunner + ", systemd: {" + field + `: "bad\x7fvalue"}`
			requireError(t, fixture(basicDefaults, basicPlatform, basicHost, runner), "systemd."+field)
		})
	}
	for _, folder := range []string{
		"", "/abs", ".", "..", "nested/.", "nested/..", "nested/../work",
		"../work", "nested//work", "nested/", "has space", "has%percent", "has'quote", `has"quote`,
		"has\tcontrol", "bin/jobs", "externals/jobs", "_diag/jobs", ".runner/jobs", ".hidden",
	} {
		t.Run("work_folder "+folder, func(t *testing.T) {
			runner := basicRunner + fmt.Sprintf(", work_folder: %q", folder)
			requireError(t, fixture(basicDefaults, basicPlatform, basicHost, runner), "work_folder")
		})
	}
}

func TestValidateRunnerDir(t *testing.T) {
	for _, dir := range []string{
		"", "/", "/mnt", "/etc", "/usr", "/var", "/home", "/root", "/tmp",
		"relative", "C:/windows", "/srv/a/", "/srv//a", "/srv/./a", "/srv/../a", "/srv/a b",
		"/srv/a\u00a0b", "/srv/a%b", "/srv/a'b", `/srv/a"b`, "/srv/a\x7fb", "/srv/a\nb",
	} {
		t.Run(dir, func(t *testing.T) {
			if err := ValidateRunnerDir(dir); err == nil {
				t.Errorf("ValidateRunnerDir(%q) succeeded", dir)
			}
		})
	}
	for _, dir := range []string{"/mnt/runner", "/etc/custom", "/srv/a"} {
		if err := ValidateRunnerDir(dir); err != nil {
			t.Errorf("ValidateRunnerDir(%q): %v", dir, err)
		}
	}
}

func TestCollisions(t *testing.T) {
	tests := []struct{ name, first, second, want string }{
		{"same instance ID", basicRunner, basicRunner + ", name: Other", "duplicate instance_id"},
		{"expanded ID collision", basicRunner + ", replicas: 1", "id: agent-01, platform: public, scope: org, target: Other", "duplicate instance_id"},
		{"shared dir", basicRunner + ", dir: /srv/shared", "id: other, platform: public, scope: org, target: Example, dir: /srv/shared", "shared by"},
		{"nested dir", basicRunner + ", dir: /srv/shared/sub", "id: other, platform: public, scope: org, target: Example, dir: /srv/shared", "nests within"},
		{"dir below cache", basicRunner + ", dir: /cache/run, cache_dir: /other-cache", "id: other, platform: public, scope: org, target: Example, cache_dir: /cache", "overlaps cache_dir"},
		{"cache below dir", basicRunner + ", dir: /cache/run, cache_dir: /other-cache", "id: other, platform: public, scope: org, target: Example, cache_dir: /cache/run/pkg", "overlaps cache_dir"},
		{"root cache", basicRunner + ", cache_dir: /", "id: other, platform: public, scope: org, target: Example", "overlaps cache_dir"},
		{"case-insensitive runner name", basicRunner + ", name: AGENT", "id: other, platform: public, scope: org, target: example, name: Agent", "duplicate runner_name"},
		{"common prefix is not overlap", basicRunner + ", dir: /cache-a", "id: other, platform: public, scope: org, target: Example, dir: /cache-ab, cache_dir: /cache", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			yaml := fixture(basicDefaults, basicPlatform, basicHost, tc.first) + "      - {" + tc.second + "}\n"
			if tc.want == "" {
				parseFixture(t, yaml)
			} else {
				requireError(t, yaml, tc.want)
			}
		})
	}
	const otherHost = `  secondary:
    ssh: other
    runners:
      - {id: agent, platform: alias, scope: org, target: example, name: AGENT}
`
	yaml := fixture(basicDefaults, basicPlatform, basicHost, basicRunner) + otherHost
	yaml = strings.Replace(yaml, "hosts:", "  alias: {host: https://GITHUB.EXAMPLE/, version: latest}\nhosts:", 1)
	requireError(t, yaml, "duplicate runner_name")
	parseFixture(t, strings.Replace(yaml, "target: example", "target: distinct", 1))
}

func TestValidationBoundaries(t *testing.T) {
	for _, nice := range []int{-20, 0, 19} {
		t.Run(fmt.Sprint(nice), func(t *testing.T) {
			runner := basicRunner + fmt.Sprintf(", name: %s, systemd: {nice: %d, limit_nofile: 1}", strings.Repeat("é", 64), nice)
			cfg := parseFixture(t, fixture(basicDefaults, basicPlatform, basicHost, runner))
			if got := cfg.Hosts[0].Instances[0].Systemd.Nice; got == nil || *got != nice {
				t.Fatalf("nice = %v, want %d", got, nice)
			}
		})
	}
	valid := fixture(basicDefaults, basicPlatform, "ssh: remote, local: false, sudo: true",
		strings.Replace(basicRunner, "agent", strings.Repeat("a", 128), 1)+", name: explicit")
	parseFixture(t, strings.Replace(valid, "primary:", "Alpha-1.test_node:", 1))
}
