package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	SqueezeAnnotationKey             = "zeropod.ctrox.dev/squeeze"
	SqueezeCPUAnnotationKey          = "zeropod.ctrox.dev/squeeze-cpu"
	SqueezeMemoryHighAnnotationKey   = "zeropod.ctrox.dev/squeeze-memory-high"
	SqueezeStopAfterAnnotationKey    = "zeropod.ctrox.dev/squeeze-stop-after"
	CRIContainerNameAnnotation       = "io.kubernetes.cri.container-name"
	CRIContainerTypeAnnotation       = "io.kubernetes.cri.container-type"
	CRIPodNameAnnotation             = "io.kubernetes.cri.sandbox-name"
	CRIPodNamespaceAnnotation        = "io.kubernetes.cri.sandbox-namespace"
	CRIPodUIDAnnotation              = "io.kubernetes.cri.sandbox-uid"

	defaultScaleDownDuration = time.Minute
	defaultProxyTimeout      = time.Second * 5
	defaultConnectTimeout    = time.Second * 5
	defaultStopTimeout       = time.Second * 30
	// DefaultSqueezeCPU is the cpu.max value used while squeezed: 1ms of CPU
	// time per 100ms period. 1ms is the smallest quota the kernel accepts.
	DefaultSqueezeCPU   = "1000 100000"
	containersDelim     = ","
	portsDelim          = containersDelim
	mappingDelim        = ";"
	mapDelim            = "="
	defaultContainerdNS = "k8s.io"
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
	SqueezeAnnotationKey,
	SqueezeCPUAnnotationKey,
	SqueezeMemoryHighAnnotationKey,
	SqueezeStopAfterAnnotationKey,
	"io.containerd.runc.v2.group",
}

type AnnotationConfig struct {
	ZeropodContainerNames []string
	Ports                 []uint16
	ScaleDownDuration     time.Duration
	DisableCheckpointing  bool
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
	// Squeeze keeps the process running on scale-down and only limits its
	// cgroup. The limits are lifted again on the next connection or exec.
	Squeeze bool
	// SqueezeCPU is the cpu.max value to apply while squeezed.
	SqueezeCPU string
	// SqueezeMemoryHigh is the memory.high value in bytes to apply while
	// squeezed. Zero leaves memory untouched.
	SqueezeMemoryHigh int64
	// SqueezeStopAfter is how long a squeezed container has to stay idle
	// before it is scaled down for real (checkpoint or stop). Zero never
	// scales down for real.
	SqueezeStopAfter time.Duration
	Spec             *specs.Spec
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

	squeeze := false
	if v := spec.Annotations[SqueezeAnnotationKey]; v != "" {
		squeeze, err = strconv.ParseBool(v)
		if err != nil {
			return nil, err
		}
	}
	squeezeCPU := DefaultSqueezeCPU
	if v := spec.Annotations[SqueezeCPUAnnotationKey]; v != "" {
		if !squeezeCPURegexp.MatchString(v) {
			return nil, fmt.Errorf("invalid %s %q, expected \"<quota> <period>\" in microseconds", SqueezeCPUAnnotationKey, v)
		}
		squeezeCPU = v
	}
	var squeezeMemoryHigh int64
	if v := spec.Annotations[SqueezeMemoryHighAnnotationKey]; v != "" {
		squeezeMemoryHigh, err = strconv.ParseInt(v, 10, 64)
		if err != nil || squeezeMemoryHigh < 0 {
			return nil, fmt.Errorf("invalid %s %q, expected bytes", SqueezeMemoryHighAnnotationKey, v)
		}
	}
	var squeezeStopAfter time.Duration
	if v := spec.Annotations[SqueezeStopAfterAnnotationKey]; v != "" {
		squeezeStopAfter, err = time.ParseDuration(v)
		if err != nil {
			return nil, err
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
		ScaleDownDuration:     dur,
		DisableCheckpointing:  disableCheckpointing,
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
		Squeeze:               squeeze,
		SqueezeCPU:            squeezeCPU,
		SqueezeMemoryHigh:     squeezeMemoryHigh,
		SqueezeStopAfter:      squeezeStopAfter,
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
	if err := os.WriteFile(filepath.Join(optPath, ConfigDir, ConfigFileName), b, 0600); err != nil {
		return fmt.Errorf("unable to write shim file: %w", err)
	}
	return nil
}

var squeezeCPURegexp = regexp.MustCompile(`^([0-9]+|max) [0-9]+$`)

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
