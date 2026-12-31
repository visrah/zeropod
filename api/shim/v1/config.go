package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/log"
	"github.com/opencontainers/runtime-spec/specs-go"
)

const (
	DefaultOptDir                    = "/opt/zeropod"
	ConfigDir                        = "etc"
	ConfigFileName                   = "shim.json"
	NodeLabel                        = "zeropod.ctrox.dev/node"
	PortsAnnotationKey               = "zeropod.ctrox.dev/ports-map"
	ContainerNamesAnnotationKey      = "zeropod.ctrox.dev/container-names"
	ScaleDownDurationAnnotationKey   = "zeropod.ctrox.dev/scaledown-duration"
	DisableCheckpoiningAnnotationKey = "zeropod.ctrox.dev/disable-checkpointing"
	DryRunAnnotationKey              = "zeropod.ctrox.dev/dry-run"
	PreDumpAnnotationKey             = "zeropod.ctrox.dev/pre-dump"
	MigrateAnnotationKey             = "zeropod.ctrox.dev/migrate"
	LiveMigrateAnnotationKey         = "zeropod.ctrox.dev/live-migrate"
	DisableProbeDetectAnnotationKey  = "zeropod.ctrox.dev/disable-probe-detection"
	ProbeBufferSizeAnnotationKey     = "zeropod.ctrox.dev/probe-buffer-size"
	ProxyTimeoutAnnotationKey        = "zeropod.ctrox.dev/proxy-timeout"
	ConnectTimeoutAnnotationKey      = "zeropod.ctrox.dev/connect-timeout"
	DisableMigrateDataAnnotationKey  = "zeropod.ctrox.dev/disable-migrate-data"
	StopSignalAnnotationKey          = "zeropod.ctrox.dev/stop-signal"
	StopTimeoutAnnotationKey         = "zeropod.ctrox.dev/stop-timeout"
	CPUActivityAnnotationKey         = "zeropod.ctrox.dev/cpu-activity-threshold"
	RestoreCPUBoostAnnotationKey     = "zeropod.ctrox.dev/restore-cpu-boost"
	QuietPortsAnnotationKey          = "zeropod.ctrox.dev/quiet-ports"
	PeekPortsAnnotationKey           = "zeropod.ctrox.dev/peek-ports"
	AllowIOUringAnnotationKey        = "zeropod.ctrox.dev/allow-io-uring"
	// HoldAnnotationKey set to "true" on a running pod stops every further scale
	// down of its containers, so their processes and memory stay as they are.
	// Unlike the annotations above it is read while the pod runs.
	HoldAnnotationKey          = "zeropod.ctrox.dev/hold"
	CRIContainerNameAnnotation = "io.kubernetes.cri.container-name"
	CRIContainerTypeAnnotation = "io.kubernetes.cri.container-type"
	CRIPodNameAnnotation       = "io.kubernetes.cri.sandbox-name"
	CRIPodNamespaceAnnotation  = "io.kubernetes.cri.sandbox-namespace"
	CRIPodUIDAnnotation        = "io.kubernetes.cri.sandbox-uid"

	defaultScaleDownDuration = time.Minute
	defaultProxyTimeout      = time.Second * 5
	defaultConnectTimeout    = time.Second * 5
	defaultRestoreCPUBoost   = time.Second
	maxRestoreCPUBoost       = 30 * time.Second
	defaultStopTimeout       = time.Second * 30
	containersDelim          = ","
	portsDelim               = containersDelim
	mappingDelim             = ";"
	mapDelim                 = "="
	defaultContainerdNS      = "k8s.io"
	// DefaultProbeBufferSize should be able to fit kube-probe HTTP requests with
	// reasonable path and header sizes but should still be small enough to not
	// impact performance.
	DefaultProbeBufferSize          = 1024
	DefaultProbeBinaryName          = "kubelet"
	DefaultTrackerIgnoreLocalhost   = true
	DefaultCapacityRequest          = false
	DefaultReuseportActivator       = false
	DefaultCheckpointRestoreTimeout = Duration(time.Minute)
	DefaultForwardConnectTimeout    = Duration(time.Minute)
)

var ContainerdAnnotations = []string{
	PortsAnnotationKey,
	ContainerNamesAnnotationKey,
	ScaleDownDurationAnnotationKey,
	DisableCheckpoiningAnnotationKey,
	DryRunAnnotationKey,
	PreDumpAnnotationKey,
	MigrateAnnotationKey,
	LiveMigrateAnnotationKey,
	DisableProbeDetectAnnotationKey,
	ProbeBufferSizeAnnotationKey,
	ProxyTimeoutAnnotationKey,
	ConnectTimeoutAnnotationKey,
	DisableMigrateDataAnnotationKey,
	StopSignalAnnotationKey,
	StopTimeoutAnnotationKey,
	CPUActivityAnnotationKey,
	RestoreCPUBoostAnnotationKey,
	QuietPortsAnnotationKey,
	PeekPortsAnnotationKey,
	AllowIOUringAnnotationKey,
	"io.containerd.runc.v2.group",
}

type AnnotationConfig struct {
	ZeropodContainerNames []string
	Ports                 []uint16
	// QuietPorts are ports of a controller that checks on the container, not of
	// clients. A connection to one wakes the container for a few seconds without
	// reporting it as running, and does not count as activity.
	QuietPorts []uint16
	// PeekPorts maps a peek port to the port it reads from: forwarded while the
	// container runs, closed while it is scaled down, never counted as activity
	// and never a reason to wake it.
	PeekPorts            map[uint16]uint16
	ScaleDownDuration    time.Duration
	DisableCheckpointing bool
	// RestoreCPUBoost lifts the CPU limit of the container while it is
	// restored and for this long after. Zero keeps the limit in place. It is on
	// unless the annotation turns it off.
	RestoreCPUBoost time.Duration
	// AllowIOUring leaves io_uring available to the container. It is denied by
	// default, as CRIU can not checkpoint a process which uses it.
	AllowIOUring          bool
	DryRun                bool
	PreDump               bool
	Migrate               []string
	LiveMigrate           string
	ContainerName         string
	ContainerType         string
	PodName               string
	PodNamespace          string
	PodUID                string
	ContainerdNamespace   string
	DisableProbeDetection bool
	ProbeBufferSize       int
	ProxyTimeout          time.Duration
	ConnectTimeout        time.Duration
	DisableMigrateData    bool
	// StopSignal is sent on scale-down when checkpointing is disabled. Zero
	// means the process is killed right away.
	StopSignal os.Signal
	// StopTimeout is how long to wait for the process to exit after
	// StopSignal before it is killed.
	StopTimeout time.Duration
	// CPUActivityThreshold is the average CPU usage (in percent of one CPU)
	// between two scale down checks above which the container counts as active
	// and is not scaled down. Zero disables the check.
	CPUActivityThreshold float64
	Spec                 *specs.Spec
}

type Config struct {
	TrackerIgnoreLocalhost bool   `json:"trackerIgnoreLocalhost"`
	CapacityRequest        bool   `json:"capacityRequest"`
	ProbeAddress           string `json:"probeAddress"`
	ReuseportActivator     bool   `json:"reuseportActivator"`
	// CheckpointRestoreTimeout limits runc checkpoint and restore call
	// duration.
	CheckpointRestoreTimeout Duration `json:"checkpointRestoreTimeout"`
	// ForwardConnectTimeout configures the connect timeout when forwarding
	// connections during capacity eviction.
	ForwardConnectTimeout Duration `json:"forwardConnectTimeout"`
	AnnotationConfig      `json:"-"`
}

type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	switch value := v.(type) {
	case float64:
		*d = Duration(time.Duration(value))
		return nil
	case string:
		tmp, err := time.ParseDuration(value)
		if err != nil {
			return err
		}
		*d = Duration(tmp)
		return nil
	default:
		return errors.New("invalid duration")
	}
}

// NewConfig uses the annotations from the container spec to create a new
// typed ZeropodConfig config.
func NewConfig(ctx context.Context, spec *specs.Spec) (*Config, error) {
	containerName := spec.Annotations[CRIContainerNameAnnotation]
	containerType := spec.Annotations[CRIContainerTypeAnnotation]

	var err error
	var containerPorts []uint16
	portsMap := spec.Annotations[PortsAnnotationKey]
	if portsMap != "" {
		for mapping := range strings.SplitSeq(portsMap, mappingDelim) {
			namePorts := strings.Split(mapping, mapDelim)
			if len(namePorts) != 2 {
				return nil, fmt.Errorf("invalid port map, the format needs to be name=port")
			}

			name, ports := namePorts[0], namePorts[1]
			if name != containerName {
				continue
			}

			for port := range strings.SplitSeq(ports, portsDelim) {
				p, err := strconv.ParseUint(port, 10, 16)
				if err != nil {
					return nil, err
				}
				containerPorts = append(containerPorts, uint16(p))
			}
		}
	}

	scaleDownDuration := spec.Annotations[ScaleDownDurationAnnotationKey]
	dur := defaultScaleDownDuration
	if scaleDownDuration != "" {
		dur, err = time.ParseDuration(scaleDownDuration)
		if err != nil {
			return nil, err
		}
	}

	disableCheckpointValue := spec.Annotations[DisableCheckpoiningAnnotationKey]
	disableCheckpointing := false
	if disableCheckpointValue != "" {
		disableCheckpointing, err = strconv.ParseBool(disableCheckpointValue)
		if err != nil {
			return nil, err
		}
	}

	// on by default: a restore throttled by a small CPU limit takes several
	// times as long. "false" keeps the limit in place.
	restoreCPUBoost := defaultRestoreCPUBoost
	if v := spec.Annotations[RestoreCPUBoostAnnotationKey]; v != "" {
		// "true" uses the default window, a duration sets it
		if on, berr := strconv.ParseBool(v); berr == nil {
			if !on {
				restoreCPUBoost = 0
			}
		} else if restoreCPUBoost, err = time.ParseDuration(v); err != nil {
			return nil, fmt.Errorf("%s must be true, false or a duration: %w", RestoreCPUBoostAnnotationKey, err)
		} else if restoreCPUBoost < 0 {
			return nil, fmt.Errorf("%s must not be negative", RestoreCPUBoostAnnotationKey)
		}
		// the limit is lifted for this long, which must stay a burst
		restoreCPUBoost = min(restoreCPUBoost, maxRestoreCPUBoost)
	}

	allowIOUring := false
	if v := spec.Annotations[AllowIOUringAnnotationKey]; v != "" {
		allowIOUring, err = strconv.ParseBool(v)
		if err != nil {
			return nil, fmt.Errorf("%s must be true or false: %w", AllowIOUringAnnotationKey, err)
		}
	}

	var stopSignal os.Signal
	if v := spec.Annotations[StopSignalAnnotationKey]; v != "" {
		stopSignal, err = ParseSignal(v)
		if err != nil {
			return nil, err
		}
	}
	stopTimeout := defaultStopTimeout
	if v := spec.Annotations[StopTimeoutAnnotationKey]; v != "" {
		stopTimeout, err = time.ParseDuration(v)
		if err != nil {
			return nil, err
		}
	}

	var cpuThreshold float64
	if v := spec.Annotations[CPUActivityAnnotationKey]; v != "" {
		cpuThreshold, err = strconv.ParseFloat(v, 64)
		if err != nil || cpuThreshold < 0 {
			return nil, fmt.Errorf("invalid %s %q, expected percent of one CPU", CPUActivityAnnotationKey, v)
		}
	}

	preDump := false
	preDumpValue := spec.Annotations[PreDumpAnnotationKey]
	if preDumpValue != "" {
		preDump, err = strconv.ParseBool(preDumpValue)
		if err != nil {
			return nil, err
		}
		if preDump && runtime.GOARCH == "arm64" {
			// disable pre-dump on arm64
			// https://github.com/checkpoint-restore/criu/issues/1859
			log.G(ctx).Warnf("disabling pre-dump: it was requested but is not supported on %s", runtime.GOARCH)
			preDump = false
		}
	}

	containerNames := []string{}
	containerNamesValue := spec.Annotations[ContainerNamesAnnotationKey]
	if containerNamesValue != "" {
		containerNames = strings.Split(containerNamesValue, containersDelim)
	}

	migrate := []string{}
	migrateValue := spec.Annotations[MigrateAnnotationKey]
	if migrateValue != "" {
		migrate = strings.Split(migrateValue, containersDelim)
	}

	dryRunValue := spec.Annotations[DryRunAnnotationKey]
	dryRun := false
	if dryRunValue != "" {
		dryRun, err = strconv.ParseBool(dryRunValue)
		if err != nil {
			return nil, err
		}
	}

	liveMigrate := spec.Annotations[LiveMigrateAnnotationKey]
	if dryRun {
		if slices.Contains(migrate, containerName) {
			log.G(ctx).Warnf("dry-run (%s) is set, disabling migrate for container %q", DryRunAnnotationKey, containerName)
			migrate = slices.DeleteFunc(migrate, func(s string) bool { return s == containerName })
		}
		if liveMigrate != "" && liveMigrate == containerName {
			log.G(ctx).Warnf("dry-run (%s) is set, disabling live-migrate for container %q", DryRunAnnotationKey, containerName)
			liveMigrate = ""
		}
	}

	ns, ok := namespaces.Namespace(ctx)
	if !ok {
		ns = defaultContainerdNS
	}

	disableProbeDetectionValue := spec.Annotations[DisableProbeDetectAnnotationKey]
	disableProbeDetection := false
	if disableProbeDetectionValue != "" {
		disableProbeDetection, err = strconv.ParseBool(disableProbeDetectionValue)
		if err != nil {
			return nil, err
		}
	}

	probeBufferSize := DefaultProbeBufferSize
	probeBufferSizeValue := spec.Annotations[ProbeBufferSizeAnnotationKey]
	if probeBufferSizeValue != "" {
		probeBufferSize, err = strconv.Atoi(probeBufferSizeValue)
		if err != nil {
			return nil, err
		}
	}

	proxyTimeout := defaultProxyTimeout
	proxyTimeoutValue := spec.Annotations[ProxyTimeoutAnnotationKey]
	if proxyTimeoutValue != "" {
		proxyTimeout, err = time.ParseDuration(proxyTimeoutValue)
		if err != nil {
			return nil, err
		}
		if proxyTimeout < 0 {
			return nil, fmt.Errorf("%s must not be negative, use 0s to disable the limit", ProxyTimeoutAnnotationKey)
		}
	}

	connectTimeout := defaultConnectTimeout
	connectTimeoutValue := spec.Annotations[ConnectTimeoutAnnotationKey]
	if connectTimeoutValue != "" {
		connectTimeout, err = time.ParseDuration(connectTimeoutValue)
		if err != nil {
			return nil, err
		}
	}

	disableMigrateDataValue := spec.Annotations[DisableMigrateDataAnnotationKey]
	disableMigrateData := false
	if disableMigrateDataValue != "" {
		disableMigrateData, err = strconv.ParseBool(disableMigrateDataValue)
		if err != nil {
			return nil, err
		}
	}
	quietPorts, err := parsePortList(spec.Annotations[QuietPortsAnnotationKey])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", QuietPortsAnnotationKey, err)
	}

	peekPorts, err := parsePeekPorts(spec.Annotations[PeekPortsAnnotationKey], containerPorts)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", PeekPortsAnnotationKey, err)
	}

	cfg := &Config{
		TrackerIgnoreLocalhost:   DefaultTrackerIgnoreLocalhost,
		CapacityRequest:          DefaultCapacityRequest,
		ReuseportActivator:       DefaultReuseportActivator,
		CheckpointRestoreTimeout: DefaultCheckpointRestoreTimeout,
		ForwardConnectTimeout:    DefaultForwardConnectTimeout,
	}
	path, err := relativeConfigFile()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, err
		}
	}

	cfg.AnnotationConfig = AnnotationConfig{
		Ports:                 containerPorts,
		QuietPorts:            quietPorts,
		PeekPorts:             peekPorts,
		ScaleDownDuration:     dur,
		DisableCheckpointing:  disableCheckpointing,
		AllowIOUring:          allowIOUring,
		RestoreCPUBoost:       restoreCPUBoost,
		DryRun:                dryRun,
		PreDump:               preDump,
		Migrate:               migrate,
		LiveMigrate:           liveMigrate,
		ZeropodContainerNames: containerNames,
		ContainerName:         containerName,
		ContainerType:         containerType,
		PodName:               spec.Annotations[CRIPodNameAnnotation],
		PodNamespace:          spec.Annotations[CRIPodNamespaceAnnotation],
		PodUID:                spec.Annotations[CRIPodUIDAnnotation],
		ContainerdNamespace:   ns,
		DisableProbeDetection: disableProbeDetection,
		ProbeBufferSize:       probeBufferSize,
		ProxyTimeout:          proxyTimeout,
		ConnectTimeout:        connectTimeout,
		DisableMigrateData:    disableMigrateData,
		StopSignal:            stopSignal,
		StopTimeout:           stopTimeout,
		CPUActivityThreshold:  cpuThreshold,
		Spec:                  spec,
	}
	return cfg, nil
}

func relativeConfigFile() (string, error) {
	e, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("getting executable dir: %w", err)
	}
	return filepath.Join(filepath.Dir(e), "..", ConfigDir, ConfigFileName), nil
}

func (cfg Config) IsZeropodContainer() bool {
	if slices.Contains(cfg.ZeropodContainerNames, cfg.ContainerName) {
		return true
	}

	// if there is none specified, every one of them is considered.
	return len(cfg.ZeropodContainerNames) == 0
}

func (cfg Config) migrationEnabled() bool {
	return slices.Contains(cfg.Migrate, cfg.ContainerName) && !cfg.DisableCheckpointing
}

func (cfg Config) LiveMigrationEnabled() bool {
	return cfg.LiveMigrate == cfg.ContainerName
}

func (cfg Config) AnyMigrationEnabled() bool {
	return cfg.migrationEnabled() || cfg.LiveMigrationEnabled()
}

func AnyMigrationEnabled(annotations map[string]string) bool {
	_, migrate := annotations[MigrateAnnotationKey]
	_, liveMigrate := annotations[LiveMigrateAnnotationKey]
	return migrate || liveMigrate
}

func LiveMigrationEnabled(annotations map[string]string) bool {
	_, ok := annotations[LiveMigrateAnnotationKey]
	return ok
}

func ContainerMigrationEnabled(container string, annotations map[string]string) bool {
	migrate := annotations[MigrateAnnotationKey]
	liveMigrate := annotations[LiveMigrateAnnotationKey]
	return slices.Contains(strings.Split(migrate, containersDelim), container) ||
		slices.Contains(strings.Split(liveMigrate, containersDelim), container)
}

func (cfg Config) LastModified() time.Time {
	configPath, err := relativeConfigFile()
	if err != nil {
		return time.Time{}
	}
	info, err := os.Stat(configPath)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func Load(optDir string) (*Config, error) {
	b, err := os.ReadFile(filepath.Join(optDir, ConfigDir, ConfigFileName))
	if err != nil {
		return nil, err
	}
	cfg := &Config{}
	if err := json.Unmarshal(b, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (cfg *Config) Write(optPath string) error {
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(optPath, ConfigDir), os.ModePerm); err != nil {
		return err
	}
	// through a rename, a shim may be reading the file
	path := filepath.Join(optPath, ConfigDir, ConfigFileName)
	if err := os.WriteFile(path+".new", b, 0600); err != nil {
		return fmt.Errorf("unable to write config file: %w", err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		return fmt.Errorf("unable to write config file: %w", err)
	}
	return nil
}

var stopSignals = map[string]syscall.Signal{
	"SIGTERM": syscall.SIGTERM,
	"SIGINT":  syscall.SIGINT,
	"SIGQUIT": syscall.SIGQUIT,
	"SIGHUP":  syscall.SIGHUP,
	"SIGUSR1": syscall.SIGUSR1,
	"SIGUSR2": syscall.SIGUSR2,
}

// ParseSignal parses a signal name like SIGTERM or TERM. Only signals that
// make sense as a graceful stop request are accepted.
func ParseSignal(name string) (os.Signal, error) {
	n := strings.ToUpper(strings.TrimSpace(name))
	if !strings.HasPrefix(n, "SIG") {
		n = "SIG" + n
	}
	if sig, ok := stopSignals[n]; ok {
		return sig, nil
	}
	return nil, fmt.Errorf("unsupported stop signal %q", name)
}

// parsePortList parses a comma separated list of ports, empty means none.
func parsePortList(v string) ([]uint16, error) {
	if v == "" {
		return nil, nil
	}
	var ports []uint16
	for part := range strings.SplitSeq(v, ",") {
		port, err := strconv.ParseUint(strings.TrimSpace(part), 10, 16)
		if err != nil {
			return nil, fmt.Errorf("invalid port %q: %w", part, err)
		}
		ports = append(ports, uint16(port))
	}
	return ports, nil
}

// parsePeekPorts parses "peek=target[,peek=target]". A peek port must not be one of the
// container's own ports, or its traffic would be tracked and redirected.
func parsePeekPorts(v string, containerPorts []uint16) (map[uint16]uint16, error) {
	if v == "" {
		return nil, nil
	}
	ports := map[uint16]uint16{}
	for part := range strings.SplitSeq(v, ",") {
		from, to, ok := strings.Cut(part, "=")
		if !ok {
			return nil, fmt.Errorf("want peek=target, got %q", part)
		}
		pair, err := parsePortList(from + "," + to)
		if err != nil {
			return nil, err
		}
		if pair[0] == 0 || pair[1] == 0 || pair[0] == pair[1] || slices.Contains(containerPorts, pair[0]) {
			return nil, fmt.Errorf("peek port %q must be a free port other than its target", part)
		}
		ports[pair[0]] = pair[1]
	}
	return ports, nil
}
