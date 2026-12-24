package systemd

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/WeakNonsense/runpiper/internal/config"
)

const (
	UnitPrefix    = "runpiper-"
	SystemdDir    = "/etc/systemd/system"
	ManagedHeader = "# Managed by runpiper"
	PendingDir    = "/run/runpiper"
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type UnitMetadata struct {
	InstanceID string
	RunnerDir  string
	User       string
}

func PendingMarkerPath(instanceID string) string {
	return path.Join(PendingDir, instanceID+".pending")
}

func RenderUnit(spec config.RunnerSpec, groupName string) (string, error) {
	if spec.InstanceID == "" || spec.User == "" || groupName == "" {
		return "", fmt.Errorf("instance ID, user and resolved group are required")
	}
	if err := config.ValidateRunnerDir(spec.RunnerDir); err != nil {
		return "", err
	}
	settings := spec.Systemd
	for _, value := range []string{
		spec.InstanceID, spec.Target, spec.RunnerName, spec.User, groupName,
		settings.TimeoutStopSec, settings.MemoryMax, settings.CPUQuota, settings.TasksMax, settings.EnvironmentFile,
	} {
		if strings.ContainsAny(value, "\x00\r\n") {
			return "", fmt.Errorf("invalid character in unit directive")
		}
	}

	executable := strings.ReplaceAll(path.Join(spec.RunnerDir, "runsvc.sh"), `\`, `\\`)
	execStart := executable
	if strings.Contains(executable, "$") {
		// systemd expands environment variables in argv, including argv[0].
		// The @ prefix supplies an escaped argv[0] alongside the literal executable path.
		execStart = "@" + executable + " " + strings.ReplaceAll(executable, "$", "$$")
	}

	var unit strings.Builder
	fmt.Fprintf(&unit, `%s
# instance_id=%s
# runner_dir=%s
# user=%s
[Unit]
Description=%s
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s
User=%s
Group=%s
WorkingDirectory=%s
KillMode=process
KillSignal=SIGTERM
TimeoutStopSec=%s
Restart=on-failure
RestartSec=10s
`, ManagedHeader, spec.InstanceID, spec.RunnerDir, spec.User,
		strings.ReplaceAll(fmt.Sprintf("GitHub Actions Runner (%s: %s / %s)", spec.InstanceID, spec.Target, spec.RunnerName), "%", "%%"),
		execStart, spec.User, groupName, plainValue(spec.RunnerDir),
		plainValue(cmp.Or(settings.TimeoutStopSec, "5min")))

	for _, directive := range []struct{ key, value string }{
		{"MemoryMax", settings.MemoryMax},
		{"CPUQuota", settings.CPUQuota},
		{"TasksMax", settings.TasksMax},
	} {
		if directive.value != "" {
			fmt.Fprintf(&unit, "%s=%s\n", directive.key, plainValue(directive.value))
		}
	}
	if settings.LimitNOFILE != nil {
		fmt.Fprintf(&unit, "LimitNOFILE=%d\n", *settings.LimitNOFILE)
	}
	if settings.Nice != nil {
		fmt.Fprintf(&unit, "Nice=%d\n", *settings.Nice)
	}
	if settings.EnvironmentFile != "" {
		fmt.Fprintf(&unit, "EnvironmentFile=%s\n", plainValue(settings.EnvironmentFile))
	}
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%")
	for _, key := range slices.Sorted(maps.Keys(spec.Env)) {
		if !envKeyPattern.MatchString(key) || key == "PATH" {
			return "", fmt.Errorf("invalid environment variable name: %q", key)
		}
		value := spec.Env[key]
		if strings.ContainsAny(value, "\x00\r\n") {
			return "", fmt.Errorf("invalid character in unit environment")
		}
		fmt.Fprintf(&unit, "Environment=\"%s\"\n", escape.Replace(key+"="+value))
	}
	unset := slices.Clone(spec.UnsetEnv)
	slices.Sort(unset)
	for _, key := range slices.Compact(unset) {
		if !envKeyPattern.MatchString(key) || key == "PATH" {
			return "", fmt.Errorf("invalid environment variable name to unset: %q", key)
		}
		fmt.Fprintf(&unit, "UnsetEnvironment=%s\n", key)
	}
	unit.WriteString("\n[Install]\nWantedBy=multi-user.target\n")
	return unit.String(), nil
}

func plainValue(value string) string {
	// systemd checks for line continuation before stripping trailing whitespace.
	if strings.HasSuffix(value, `\`) {
		return value + " "
	}
	return value
}

// ParseManagedHeader reports whether the ownership marker was present, even
// when the associated metadata is malformed.
func ParseManagedHeader(content string) (UnitMetadata, bool, error) {
	first, rest, _ := strings.Cut(content, "\n")
	if strings.TrimSuffix(first, "\r") != ManagedHeader {
		return UnitMetadata{}, false, nil
	}

	var metadata UnitMetadata
	fields := map[string]*string{"instance_id": &metadata.InstanceID, "runner_dir": &metadata.RunnerDir, "user": &metadata.User}
	for line := range strings.Lines(rest) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if !strings.HasPrefix(line, "#") {
			break
		}
		key, value, found := strings.Cut(strings.TrimPrefix(line, "# "), "=")
		if field, known := fields[key]; known && found {
			if *field != "" || strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\x00\r") {
				return UnitMetadata{}, true, fmt.Errorf("invalid or duplicate managed unit field %s", key)
			}
			*field = value
		}
	}
	if metadata.InstanceID == "" || metadata.RunnerDir == "" || metadata.User == "" {
		return UnitMetadata{}, true, fmt.Errorf("managed unit header requires instance_id, runner_dir and user")
	}
	if err := config.ValidateRunnerDir(metadata.RunnerDir); err != nil {
		return UnitMetadata{}, true, err
	}
	return metadata, true, nil
}
