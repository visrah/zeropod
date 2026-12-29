package main

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/cmd/containerd/server/config"
	"github.com/coreos/go-systemd/v22/dbus"
	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/laravel/zeropod/manager/node"
	"github.com/pelletier/go-toml/v2"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
)

var (
	criuImage              = flag.String("criu-image", "docker.io/ravishdussaruth/zeropod-criu:v4.2.1-visrah.12", "criu image to use.")
	runtime                = flag.String("runtime", "containerd", "specifies which runtime to configure. containerd/k3s/rke2")
	hostOptPath            = flag.String("host-opt-path", defaultOptPath, "path where zeropod binaries are stored on the host")
	uninstall              = flag.Bool("uninstall", false, "uninstalls zeropod by cleaning up all the files the installer created")
	installTimeout         = flag.Duration("timeout", time.Minute, "duration the installer waits for the installation to complete")
	versionFlag            = flag.Bool("version", false, "output version and exit")
	trackerIgnoreLocalhost = flag.Bool("tracker-ignore-localhost", v1.DefaultTrackerIgnoreLocalhost, "set to ignore traffic from localhost in socket tracker")
	criuCompress           = flag.Bool("criu-compress", false, "compress the memory of checkpointed containers with LZ4 and restore it with several threads. Snapshots get smaller, restores are only faster for very repetitive data and checkpoints can take much longer, so measure your workload first. Needs a CRIU build with LZ4 (the default zeropod CRIU image has it).")
	criuCompressAccel      = flag.Int("criu-compress-acceleration", defaultCompressAcceleration, "LZ4 acceleration used with -criu-compress. Higher is faster to dump and compresses less. 1 is slowest, 16 is as fast to dump as no compression.")
	capacityRequest        = flag.Bool("capacity-request", v1.DefaultCapacityRequest, "enable shim to make a capacity request before restoring")
	forwardConnectTimeout  = flag.Duration("forward-connect-timeout", time.Duration(v1.DefaultForwardConnectTimeout), "configures the connect timeout used for forwarding")
	reuseportActivator     = flag.Bool("reuseport-activator", v1.DefaultReuseportActivator, "enable the new reuseport activator")
	crTimeout              = flag.Duration("cr-timeout", time.Duration(v1.DefaultCheckpointRestoreTimeout), "configures the checkpoint/restore timeout")
	//lint:ignore U1000 kept for compatibility
	probeBinaryName = flag.String("probe-binary-name", v1.DefaultProbeBinaryName, "Deprecated: this is no longer used, flag will be removed in future release")

	version   = ""
	revision  = ""
	goVersion = goruntime.Version()
)

type containerRuntime string

const (
	runtimeContainerd containerRuntime = "containerd"
	runtimeRKE2       containerRuntime = "rke2"
	runtimeK3S        containerRuntime = "k3s"

	hostRoot                    = "/host"
	binPath                     = "bin/"
	criuConfigFile              = "/etc/criu/default.conf"
	buildPath                   = "/build/"
	shimBinaryName              = "containerd-shim-zeropod-v2"
	runtimePath                 = buildPath + shimBinaryName
	defaultContainerdConfigPath = "/etc/containerd/config.toml"
	containerdSock              = "/run/containerd/containerd.sock"
	configBackupSuffix          = ".original"
	templateSuffix              = ".tmpl"
	caSecretName                = "ca-cert"
	caNextCertKey               = "next.crt"
	caNextKeyKey                = "next.key"
	caBundleKey                 = "ca-bundle.crt"
	caNextBefore                = 365 * 24 * time.Hour
	caPromoteBefore             = 182 * 24 * time.Hour
	criuConfig                  = `tcp-close
skip-in-flight
network-lock skip
`
	defaultCompressAcceleration = 16
	defaultOptPath              = "/opt/zeropod"
	containerdOptKey            = "io.containerd.internal.v1.opt"
	zeropodRuntimeKey           = "containerd.runtimes.zeropod"
	optPlugin                   = `
[plugins."io.containerd.internal.v1.opt"]
  path = "%s"
`
	zeropodTomlName = "runtime_zeropod.toml"
	runtimeConfigV3 = `version = 3

[plugins."io.containerd.cri.v1.runtime".containerd.runtimes.zeropod]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "%s/bin/containerd-shim-zeropod-v2"
  %s

  [plugins."io.containerd.cri.v1.runtime".containerd.runtimes.zeropod.options]
    # use systemd cgroup by default
    SystemdCgroup = true
`
	configVersion2 = "version = 2"
	runtimeConfig  = `
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.zeropod]
  runtime_type = "io.containerd.runc.v2"
  runtime_path = "%s/bin/containerd-shim-zeropod-v2"
  %s

  [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.zeropod.options]
    # use systemd cgroup by default
    SystemdCgroup = true
`
)

func init() {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}

	if version == "" {
		version = info.Main.Version
	}

	for _, kv := range info.Settings {
		switch kv.Key {
		case "vcs.revision":
			revision = kv.Value
		}
	}
}

func main() {
	flag.Parse()

	if *versionFlag {
		printVersion()
		os.Exit(0)
	}
	log.Printf("starting installer version=%s revision=%s go=%s", version, revision, goVersion)

	client, err := inClusterClient()
	if err != nil {
		log.Fatalf("unable to create in-cluster client: %s", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *installTimeout)
	defer cancel()

	if *uninstall {
		if err := runUninstall(ctx, client, containerRuntime(*runtime)); err != nil {
			log.Fatalf("error uninstalling zeropod: %s", err)
		}

		log.Println("uninstaller completed")
		os.Exit(0)
	}

	if err := installCriu(ctx); err != nil {
		log.Fatalf("error installing criu: %s", err)
	}

	log.Printf("installed criu binaries from %s", *criuImage)

	if err := installRuntime(ctx, containerRuntime(*runtime)); err != nil {
		log.Fatalf("error installing runtime: %s", err)
	}

	log.Println("installed runtime")

	if err := loadTLSCA(ctx, client); err != nil {
		log.Fatalf("error loading TLS CA certificate: %s", err)
	}

	log.Println("installed ca cert")

	log.Println("installer completed")
}

func printVersion() {
	fmt.Printf("%s:\n", filepath.Base(os.Args[0]))
	fmt.Println("  Version: ", version)
	fmt.Println("  Revision:", revision)
	fmt.Println("  Go version:", goVersion)
	fmt.Println("")
}

func installCriu(ctx context.Context) error {
	client, err := containerd.New(containerdSock, containerd.WithDefaultNamespace("k8s"))
	if err != nil {
		return err
	}

	opts, err := pullOpts(registryAuthFile)
	if err != nil {
		return err
	}
	image, err := client.Pull(ctx, *criuImage, opts...)
	if err != nil {
		return err
	}

	// Running shims use these files, and unpacking over them would leave a
	// wake or a checkpoint with a half written binary. So unpack aside and move
	// each file into place.
	opt := optPath(ctx, containerRuntime(*runtime))
	if err := os.MkdirAll(opt, os.ModePerm); err != nil {
		return err
	}
	// left behind by an installer which was killed
	stale, _ := filepath.Glob(filepath.Join(opt, ".zeropod-staging-*"))
	for _, dir := range stale {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	staging, err := os.MkdirTemp(opt, ".zeropod-staging-")
	if err != nil {
		return err
	}
	//nolint:errcheck
	defer os.RemoveAll(staging)
	if err := client.Install(
		ctx, image, containerd.WithInstallLibs,
		containerd.WithInstallReplace,
		containerd.WithInstallPath(staging),
	); err != nil {
		return err
	}
	if err := moveInstalled(staging, opt); err != nil {
		return fmt.Errorf("moving criu into place: %w", err)
	}

	// write the criu config
	if err := os.MkdirAll(path.Dir(criuConfigFile), os.ModePerm); err != nil {
		return err
	}

	if err := os.WriteFile(criuConfigFile, []byte(criuConfigFor(*criuCompress, *criuCompressAccel)), 0644); err != nil {
		return err
	}

	return nil
}

func installRuntime(ctx context.Context, runtime containerRuntime) error {
	log.Printf("installing runtime for %s", runtime)

	conn, err := dbus.NewSystemdConnectionContext(ctx)
	if err != nil {
		return fmt.Errorf("unable to connect to dbus: %w", err)
	}

	opt := optPath(ctx, runtime)
	// note that if the shim binary already exists, we simply switch it out with
	// the new one but existing zeropods will have to be deleted to use the
	// updated shim.
	for src, name := range map[string]string{
		runtimePath: shimBinaryName,
		filepath.Join(buildPath, nodev1.NetinfoBinary): nodev1.NetinfoBinary,
	} {
		data, err := os.ReadFile(src)
		if err != nil {
			return fmt.Errorf("unable to read %s: %w", name, err)
		}
		dest := filepath.Join(opt, binPath, name)
		if err := replaceFile(dest, data, 0755); err != nil {
			return fmt.Errorf("unable to write %s: %w", name, err)
		}
		if err := recordInstalled(opt, filepath.Join(binPath, name)); err != nil {
			return err
		}
	}

	cfg, err := v1.Load(opt)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("loading config: %w", err)
		}
		log.Printf("existing config not found, creating from scratch")
		cfg = &v1.Config{}
	}
	cfg.TrackerIgnoreLocalhost = *trackerIgnoreLocalhost
	cfg.CapacityRequest = *capacityRequest
	cfg.ReuseportActivator = *reuseportActivator
	cfg.CheckpointRestoreTimeout = v1.Duration(*crTimeout)
	cfg.ForwardConnectTimeout = v1.Duration(*forwardConnectTimeout)
	if err := cfg.Write(opt); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}

	if runtime == runtimeK3S {
		// for some reason, k3s containerd only has access to the busybox tar by
		// default. This breaks criu checkpoint since it needs the full gnu tar.
		// To work around this, we symlink tar in our opt path to /bin/tar.
		if err := linkTar(*hostOptPath); err != nil {
			return fmt.Errorf("unable to link tar: %w", err)
		}
	}

	restartRequired, err := configureContainerd(ctx, runtime)
	if errors.Is(err, errUpdatePodAnnotations) {
		// the node was configured by an earlier install, so the config must
		// not be rolled back to the original (that would remove zeropod).
		return err
	}
	if err != nil {
		if restoreErr := restoreContainerdConfig(runtime, defaultContainerdConfigPath); restoreErr != nil {
			return fmt.Errorf("unable to configure and restore containerd config: %w: %w", restoreErr, err)
		}
		return fmt.Errorf("unable to configure containerd: %w", err)
	}

	if !restartRequired {
		return nil
	}

	switch runtime {
	case runtimeContainerd:
		return restartUnit(ctx, conn, "containerd.service")
	case runtimeRKE2:
		// for rke2/k3s we try restarting both services agent/server since we
		// don't know what our node is using. We return the error only if both
		// restarts fail.
		agentErr := restartUnit(ctx, conn, "rke2-agent.service")
		serverErr := restartUnit(ctx, conn, "rke2-server.service")

		if agentErr != nil && serverErr != nil {
			return fmt.Errorf("unable to restart rke2 agent/server: %w, %w", agentErr, serverErr)
		}

		return nil
	case runtimeK3S:
		agentErr := restartUnit(ctx, conn, "k3s-agent.service")
		serverErr := restartUnit(ctx, conn, "k3s.service")

		if agentErr != nil && serverErr != nil {
			return fmt.Errorf("unable to restart k3s agent/server: %w, %w", agentErr, serverErr)
		}

		return nil
	}

	return nil
}

func restartUnit(ctx context.Context, conn *dbus.Conn, service string) error {
	ch := make(chan string, 1)
	if _, err := conn.TryRestartUnitContext(ctx, service, "replace", ch); err != nil {
		return fmt.Errorf("unable to restart %s: %w", service, err)
	}
	select {
	case result := <-ch:
		if result != "done" {
			return fmt.Errorf("restarting %s: %s", service, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func configureContainerd(ctx context.Context, runtime containerRuntime) (restartRequired bool, err error) {
	client, err := containerd.New(containerdSock, containerd.WithDefaultNamespace("k8s"))
	if err != nil {
		return false, fmt.Errorf("creating containerd client: %w", err)
	}

	v, err := client.Version(ctx)
	if err != nil {
		return false, fmt.Errorf("getting containerd version: %w", err)
	}
	log.Printf("configuring containerd %s", v.Version)
	if strings.HasPrefix(v.Version, "1") || strings.HasPrefix(v.Version, "v1") {
		return configureContainerdv1(ctx, runtime, defaultContainerdConfigPath)
	}
	return configureContainerdv2(ctx, runtime, defaultContainerdConfigPath)
}

func configureContainerdv2(ctx context.Context, runtime containerRuntime, containerdConfig string) (bool, error) {
	if err := migrateToImports(runtime, containerdConfig); err != nil {
		return false, fmt.Errorf("migrating to imports: %w", err)
	}

	conf := &config.Config{}
	if err := config.LoadConfig(ctx, containerdConfig, conf); err != nil {
		return false, fmt.Errorf("loading containerd config: %w", err)
	}

	if zeropodImportConfigured(conf.Imports) {
		repairTemplate(runtime, containerdConfig)
		return updateConfiguredRuntimeV2(ctx, containerdConfig)
	}

	existingOpt, containerdOptPath, err := optConfigured(ctx, containerdConfig)
	if err != nil {
		return false, fmt.Errorf("could not check opt configuration: %w", err)
	}

	if err := backupContainerdConfig(containerdConfig); err != nil {
		return false, fmt.Errorf("backing up containerd config: %w", err)
	}

	if runtime == runtimeRKE2 || runtime == runtimeK3S {
		// for rke2/k3s the containerd config has to be customized via the
		// config.toml.tmpl file. So we make a copy of the original config and
		// insert our shim config into the template.
		if err := copyConfig(containerdConfig, containerdConfig+templateSuffix); err != nil {
			return false, fmt.Errorf("unable to copy config template: %w", err)
		}
		containerdConfig = containerdConfig + templateSuffix
	}

	if err := addZeropodConfigImport(containerdConfig, conf); err != nil {
		return false, err
	}

	optPath := *hostOptPath
	if existingOpt {
		optPath = containerdOptPath
	}

	if err := writeZeropodRuntimeConfig(containerdConfig, optPath, existingOpt, conf.Version, runcSystemdCgroup(conf.Plugins)); err != nil {
		return false, err
	}

	// sanity check config by loading it again
	if err := config.LoadConfig(ctx, containerdConfig, &config.Config{}); err != nil {
		return false, fmt.Errorf("loading modified containerd config: %w", err)
	}

	return true, nil
}

func configureContainerdv1(ctx context.Context, runtime containerRuntime, containerdConfig string) (bool, error) {
	confContents, err := os.ReadFile(containerdConfig)
	if err != nil {
		return false, err
	}
	if strings.Contains(string(confContents), zeropodRuntimeKey) {
		return updateConfiguredRuntimeV1(runtime, containerdConfig)
	}

	// backup the original config
	if err := copyConfig(containerdConfig, containerdConfig+configBackupSuffix); err != nil {
		return false, err
	}

	if runtime == runtimeRKE2 || runtime == runtimeK3S {
		// for rke2/k3s the containerd config has to be customized via the
		// config.toml.tmpl file. So we make a copy of the original config and
		// insert our shim config into the template.
		if err := copyConfig(containerdConfig, containerdConfig+templateSuffix); err != nil {
			return false, fmt.Errorf("unable to copy config template: %w", err)
		}
		containerdConfig = containerdConfig + templateSuffix
	}

	cfg, err := os.OpenFile(containerdConfig, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return false, err
	}
	//nolint:errcheck
	defer cfg.Close()

	configured, containerdOptPath, err := optConfigured(ctx, containerdConfig)
	if err != nil {
		return false, err
	}

	optPath := *hostOptPath
	if configured {
		optPath = containerdOptPath
	}

	annotations, err := annotationsToml()
	if err != nil {
		return false, err
	}
	if _, err := fmt.Fprintf(
		cfg, runtimeConfig,
		strings.TrimSuffix(optPath, "/"),
		annotations,
	); err != nil {
		return false, err
	}

	if !configured {
		if _, err := fmt.Fprintf(cfg, optPlugin, *hostOptPath); err != nil {
			return false, err
		}
	}

	return true, nil
}

func addZeropodConfigImport(containerdConfigPath string, conf *config.Config) error {
	importsConf := struct {
		Imports []string `toml:"imports"`
	}{
		Imports: conf.Imports}
	importsConf.Imports = append(importsConf.Imports, zeropodTomlName)
	imports, err := toml.Marshal(importsConf)
	if err != nil {
		return err
	}

	cfgData, err := os.ReadFile(containerdConfigPath)
	if err != nil {
		return fmt.Errorf("opening containerd config: %w", err)
	}
	lines := strings.Split(string(cfgData), "\n")

	start, end, found := findImportsLines(lines)
	if found {
		if start == end {
			end++
		}
		lines = slices.Delete(lines, start, end)
	}

	vLine, ok := versionLine(lines)
	if !ok {
		return fmt.Errorf("version not found in containerd config")
	}
	lines = slices.Insert(lines, vLine+1, strings.TrimSpace(string(imports)))

	if err := os.WriteFile(containerdConfigPath, []byte(strings.Join(lines, "\n")), 0644); err != nil {
		return fmt.Errorf("writing containerd config: %w", err)
	}
	return nil
}

func versionLine(lines []string) (pos int, found bool) {
	for i, line := range lines {
		if strings.Contains(strings.TrimSpace(line), "version") {
			return i, true
		}
	}
	return 0, false
}

func findImportsLines(lines []string) (start int, end int, found bool) {
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "imports") {
			// handle multiline array
			if !strings.HasSuffix(strings.TrimSpace(line), "]") {
				for j, line := range lines[i:] {
					if strings.HasSuffix(strings.TrimSpace(line), "]") {
						return i, i + j + 1, true
					}
				}
			}
			return i, i, true
		}
	}
	return 0, 0, false
}

// repairTemplate puts our import back into the config template of k3s and rke2.
// They generate the config from it on every start, so a config which imports
// zeropod while its template does not (an uninstall without a restart in
// between) loses the runtime at the next restart. It only rewrites a template
// which is plain TOML, and never fails the install: the node works right now.
func repairTemplate(runtime containerRuntime, containerdConfig string) {
	if runtime != runtimeRKE2 && runtime != runtimeK3S {
		return
	}
	template := containerdConfig + templateSuffix
	before, err := os.ReadFile(template)
	if err != nil || strings.Contains(string(before), zeropodTomlName) {
		return
	}
	// only what the template itself imports, not what those files import
	own := struct {
		Imports []string `toml:"imports"`
	}{}
	if err := toml.Unmarshal(before, &own); err != nil {
		log.Printf("%s does not import %s and is not plain TOML, add the import by hand: %s", template, zeropodTomlName, err)
		return
	}
	err = addZeropodConfigImport(template, &config.Config{Imports: own.Imports})
	if err == nil {
		var after []byte
		after, err = os.ReadFile(template)
		if err == nil {
			err = sameButImport(before, after)
		}
		if err != nil {
			err = errors.Join(err, os.WriteFile(template, before, 0644))
		}
	}
	if err != nil {
		log.Printf("unable to add the zeropod import to %s, add it by hand: %s", template, err)
		return
	}
	log.Printf("added the zeropod import back to %s", template)
}

// sameButImport checks that the rewrite of a template only added our import.
func sameButImport(before, after []byte) error {
	var old, rewritten map[string]any
	if err := toml.Unmarshal(before, &old); err != nil {
		return err
	}
	if err := toml.Unmarshal(after, &rewritten); err != nil {
		return err
	}
	imports, _ := rewritten["imports"].([]any)
	if !slices.Contains(imports, any(zeropodTomlName)) {
		return errors.New("the import did not end up at the top level")
	}
	delete(old, "imports")
	delete(rewritten, "imports")
	if !reflect.DeepEqual(old, rewritten) {
		return errors.New("rewriting would have changed other settings")
	}
	return nil
}

func zeropodImportConfigured(imports []string) bool {
	for _, imp := range imports {
		if filepath.Base(imp) == zeropodTomlName {
			return true
		}
	}
	return false
}

func zeropodRuntimeConfigPath(containerdConfig string) string {
	return filepath.Join(filepath.Dir(containerdConfig), zeropodTomlName)
}

func backupContainerdConfig(containerdConfig string) error {
	return copyConfig(containerdConfig, containerdConfig+configBackupSuffix)
}

func writeZeropodRuntimeConfig(containerdConfig, optPath string, existingOpt bool, version int, systemdCgroup bool) error {
	zeropodRuntimeConfig := fmt.Sprintf("%s\n%s", configVersion2, runtimeConfig)
	if version == 3 {
		zeropodRuntimeConfig = runtimeConfigV3
	}

	annotations, err := annotationsToml()
	if err != nil {
		return err
	}
	zeropodRuntimeConfig = fmt.Sprintf(
		zeropodRuntimeConfig,
		strings.TrimSuffix(optPath, "/"),
		annotations,
	)
	if !systemdCgroup {
		zeropodRuntimeConfig = strings.ReplaceAll(zeropodRuntimeConfig, "SystemdCgroup = true", "SystemdCgroup = false")
	}
	if !existingOpt {
		zeropodRuntimeConfig = zeropodRuntimeConfig + fmt.Sprintf(optPlugin, optPath)
	}
	if err := os.WriteFile(zeropodRuntimeConfigPath(containerdConfig), []byte(zeropodRuntimeConfig), 0644); err != nil {
		return fmt.Errorf("writing zeropod runtime config: %w", err)
	}
	return nil
}

// annotationsToml returns the pod_annotations key and list for the zeropod
// runtime table of a fresh install.
func annotationsToml() (string, error) {
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.SetIndentSymbol("    ")
	if err := enc.Encode(struct {
		PodAnnotations []string `toml:"pod_annotations,multiline"`
	}{v1.ContainerdAnnotations}); err != nil {
		return "", fmt.Errorf("encoding pod annotations: %w", err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// annotationsTomlFor encodes only the list, to replace the list of an existing
// install.
func annotationsTomlFor(annotations []string) (string, error) {
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.SetIndentSymbol("    ")
	if err := enc.Encode(struct {
		PodAnnotations []string `toml:"pod_annotations,multiline"`
	}{annotations}); err != nil {
		return "", fmt.Errorf("encoding pod annotations: %w", err)
	}
	return strings.TrimPrefix(strings.TrimSuffix(buf.String(), "\n"), "pod_annotations = "), nil
}

func restoreContainerdConfig(runtime containerRuntime, containerdConfigPath string) error {
	if _, err := os.Stat(containerdConfigPath + configBackupSuffix); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Println("could not find config backup, either it has already been restored or it never existed")
			return nil
		}
	}

	if err := copyConfig(containerdConfigPath+configBackupSuffix, containerdConfigFile(runtime, containerdConfigPath)); err != nil {
		return err
	}

	if err := os.Remove(containerdConfigPath + configBackupSuffix); err != nil {
		return err
	}

	return nil
}

func migrateToImports(runtime containerRuntime, containerdConfigPath string) error {
	cfg, err := os.ReadFile(containerdConfigFile(runtime, containerdConfigPath))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("unable to read containerd config: %w", err)
	}
	if strings.Contains(string(cfg), "containerd.runtimes.zeropod") {
		if err := restoreContainerdConfig(runtime, containerdConfigPath); err != nil {
			return fmt.Errorf("unable to restore original config: %w", err)
		}
	}
	return nil
}

func containerdConfigFile(runtime containerRuntime, containerdConfigPath string) string {
	if strings.HasSuffix(containerdConfigPath, templateSuffix) {
		return containerdConfigPath
	}

	if runtime == runtimeRKE2 || runtime == runtimeK3S {
		containerdConfigPath = containerdConfigPath + templateSuffix
	}

	return containerdConfigPath
}

func copyConfig(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return fmt.Errorf("could not stat containerd config: %w", err)
	}
	originalConfig, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("could not read containerd config: %w", err)
	}
	if err := os.WriteFile(to, originalConfig, info.Mode()); err != nil {
		return fmt.Errorf("could not write config backup: %w", err)
	}

	return nil
}

func optConfigured(ctx context.Context, containerdConfig string) (bool, string, error) {
	conf := &config.Config{}
	if err := config.LoadConfig(ctx, containerdConfig, conf); err != nil {
		return false, "", err
	}
	if _, ok := conf.Plugins[containerdOptKey]; ok {
		optConfig := struct {
			Path string `toml:"path"`
		}{}

		if _, err := conf.Decode(ctx, containerdOptKey, &optConfig); err != nil {
			return false, "", err
		}

		if optConfig.Path != "" {
			return true, optConfig.Path, nil
		}
	}

	return false, "", nil
}

func optPath(ctx context.Context, runtime containerRuntime) string {
	ok, path, err := optConfigured(ctx, containerdConfigFile(runtime, defaultContainerdConfigPath))
	if err != nil {
		return defaultOptPath
	}
	if ok {
		return filepath.Join(hostRoot, path)
	}
	return defaultOptPath
}

func inClusterClient() (kubernetes.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}

	return kubernetes.NewForConfig(config)
}

// runUninstall removes all components installed by zeropod and restores the
// original configuration.
func runUninstall(ctx context.Context, client kubernetes.Interface, runtime containerRuntime) error {
	// only our own files: the opt path can be a directory of the runtime, on
	// k3s it holds all of containerd's images and containers
	if err := removeInstalled(optPath(ctx, runtime)); err != nil {
		return fmt.Errorf("removing installed files: %w", err)
	}

	if err := restoreContainerdConfig(runtime, defaultContainerdConfigPath); err != nil {
		return err
	}

	return nil
}

func loadTLSCA(ctx context.Context, client kubernetes.Interface) error {
	// TODO: do not hardcode
	namespace := "zeropod-system"
	now := time.Now()
	secret, err := ensureTLSCA(ctx, client, namespace, now)
	if err != nil {
		return err
	}
	bundle, err := trustBundle(secret.Data, now)
	if err != nil {
		return err
	}
	if err := os.WriteFile("/tls/ca.crt", secret.Data[corev1.TLSCertKey], 0600); err != nil {
		return err
	}
	if err := os.WriteFile("/tls/ca.key", secret.Data[corev1.TLSPrivateKeyKey], 0600); err != nil {
		return err
	}
	if err := os.WriteFile("/tls/ca-bundle.crt", bundle, 0600); err != nil {
		return err
	}

	return nil
}

// ensureTLSCA returns the CA secret, creating or rotating it if needed. Updates
// are based on the resourceVersion of the secret, so when multiple nodes race,
// only the first one wins and the others re-evaluate based on its result.
func ensureTLSCA(ctx context.Context, client kubernetes.Interface, namespace string, now time.Time) (*corev1.Secret, error) {
	var secret *corev1.Secret
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var err error
		secret, err = client.CoreV1().Secrets(namespace).Get(ctx, caSecretName, metav1.GetOptions{})
		if kerrors.IsNotFound(err) {
			secret, err = generateTLSCA(ctx, client, namespace)
		}
		if err != nil {
			return err
		}
		data, reason, err := rotateTLSCA(secret.Data, now)
		if err != nil || data == nil {
			return err
		}
		updated := secret.DeepCopy()
		updated.Data = data
		updated, err = client.CoreV1().Secrets(namespace).Update(ctx, updated, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		log.Printf("%s in secret %s/%s", reason, namespace, caSecretName)
		secret = updated
		return nil
	})
	return secret, err
}

// rotateTLSCA returns the new data of the CA secret and the reason for the
// change, or nil if no change is needed. Before the signing CA expires, a
// next CA is added to the trust bundle and later promoted to the signing CA,
// so pods get a chance to trust it before it is used.
func rotateTLSCA(data map[string][]byte, now time.Time) (map[string][]byte, string, error) {
	current, err := tls.X509KeyPair(data[corev1.TLSCertKey], data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, "", fmt.Errorf("parsing CA secret: %w", err)
	}
	if key, ok := current.PrivateKey.(*mldsa.PrivateKey); !ok || key.PublicKey().Parameters() != node.KeyParameters() {
		newData, err := newTLSCAData()
		return newData, fmt.Sprintf("replaced CA with a new %s CA", node.KeyParameters()), err
	}

	remaining := current.Leaf.NotAfter.Sub(now)
	_, hasNext := data[caNextCertKey]
	switch {
	case hasNext && remaining < caPromoteBefore:
		bundle, err := trustBundle(data, now)
		if err != nil {
			return nil, "", err
		}
		return map[string][]byte{
			corev1.TLSCertKey:       data[caNextCertKey],
			corev1.TLSPrivateKeyKey: data[caNextKeyKey],
			caBundleKey:             bundle,
		}, "promoted next CA to signing CA", nil
	case remaining <= 0:
		newData, err := newTLSCAData()
		return newData, "replaced expired CA", err
	case !hasNext && remaining < caNextBefore:
		cert, key, err := newCA()
		if err != nil {
			return nil, "", err
		}
		newData := maps.Clone(data)
		newData[caNextCertKey] = cert
		newData[caNextKeyKey] = key
		newData[caBundleKey], err = trustBundle(newData, now)
		if err != nil {
			return nil, "", err
		}
		return newData, "added next CA to trust bundle", nil
	}
	return nil, "", nil
}

// trustBundle returns all CA certificates of the secret data that are not
// expired yet.
func trustBundle(data map[string][]byte, now time.Time) ([]byte, error) {
	var bundle []byte
	seen := map[string]bool{}
	for _, key := range []string{corev1.TLSCertKey, caNextCertKey, caBundleKey} {
		rest := data[key]
		for {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type != "CERTIFICATE" || seen[string(block.Bytes)] {
				continue
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parsing CA certificate in %s: %w", key, err)
			}
			if cert.NotAfter.Before(now) {
				continue
			}
			seen[string(block.Bytes)] = true
			bundle = append(bundle, pem.EncodeToMemory(block)...)
		}
	}
	return bundle, nil
}

func generateTLSCA(ctx context.Context, client kubernetes.Interface, namespace string) (*corev1.Secret, error) {
	data, err := newTLSCAData()
	if err != nil {
		return nil, err
	}
	secret := &corev1.Secret{
		Name:      caSecretName,
		Namespace: namespace,
		Data:      data,
		Type:      corev1.SecretTypeTLS,
	}
	secret, err = client.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
	if kerrors.IsAlreadyExists(err) {
		return client.CoreV1().Secrets(namespace).Get(ctx, caSecretName, metav1.GetOptions{})
	}

	return secret, err
}

func newTLSCAData() (map[string][]byte, error) {
	cert, key, err := newCA()
	if err != nil {
		return nil, err
	}
	return map[string][]byte{
		corev1.TLSCertKey:       cert,
		corev1.TLSPrivateKeyKey: key,
		caBundleKey:             cert,
	}, nil
}

func newCA() ([]byte, []byte, error) {
	ca, err := node.GenCert(nil, nil)
	if err != nil {
		return nil, nil, err
	}
	privBytes, err := x509.MarshalPKCS8PrivateKey(ca.PrivateKey)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to marshal private key: %w", err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]})
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privBytes})
	return cert, key, nil
}

func linkTar(opt string) error {
	if err := os.Symlink("/bin/tar", filepath.Join(opt, "bin", "tar")); !os.IsExist(err) {
		return err
	}
	return nil
}

// runcSystemdCgroup returns whether the node's own runc runtime uses the
// systemd cgroup driver, so zeropod can use the same. A mismatch with the
// kubelet's driver puts the containers into the wrong cgroups. k3s for example
// only uses systemd if it is started by systemd, so we can't assume it.
// Defaults to true if the setting can't be found.
func runcSystemdCgroup(plugins map[string]any) bool {
	for _, plugin := range []string{"io.containerd.cri.v1.runtime", "io.containerd.grpc.v1.cri"} {
		v, ok := lookupKeys(plugins, plugin, "containerd", "runtimes", "runc", "options", "SystemdCgroup")
		if !ok {
			continue
		}
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return true
}

func lookupKeys(m map[string]any, keys ...string) (any, bool) {
	var cur any = m
	for _, k := range keys {
		next, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = next[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// errUpdatePodAnnotations marks failures while updating an existing install.
var errUpdatePodAnnotations = errors.New("updating pod annotations of the existing containerd config failed")

// updateConfiguredRuntimeV2 handles a node that already has the zeropod import.
// The runtime file was written by an earlier install, so it may lack pod
// annotations that this version of the shim needs. containerd only hands a
// pod annotation to the shim if it is listed there, a missing one disables the
// feature without any error.
func updateConfiguredRuntimeV2(ctx context.Context, containerdConfig string) (bool, error) {
	runtimeFile := zeropodRuntimeConfigPath(containerdConfig)
	before, err := os.ReadFile(runtimeFile)
	if err != nil {
		return false, fmt.Errorf("%w: reading %s: %w", errUpdatePodAnnotations, runtimeFile, err)
	}

	changed, err := updatePodAnnotations(runtimeFile, v1.ContainerdAnnotations)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errUpdatePodAnnotations, err)
	}
	if !changed {
		log.Println("runtime already configured and up to date, no need to restart containerd")
		return false, nil
	}

	// sanity check config by loading it again, put the old file back if it
	// does not load
	if err := config.LoadConfig(ctx, containerdConfig, &config.Config{}); err != nil {
		if werr := os.WriteFile(runtimeFile, before, 0644); werr != nil {
			return false, fmt.Errorf("%w: loading updated containerd config: %w, restoring failed: %w", errUpdatePodAnnotations, err, werr)
		}
		return false, fmt.Errorf("%w: loading updated containerd config: %w", errUpdatePodAnnotations, err)
	}
	log.Printf("updated pod annotations in %s, containerd has to be restarted", runtimeFile)
	return true, nil
}

// updateConfiguredRuntimeV1 is the same for containerd 1.x, where the runtime
// is a table in the config itself (config.toml.tmpl on k3s and rke2).
func updateConfiguredRuntimeV1(runtime containerRuntime, containerdConfig string) (bool, error) {
	target := containerdConfigFile(runtime, containerdConfig)
	before, err := os.ReadFile(target)
	if err != nil {
		log.Printf("runtime already configured but %s can not be read, not updating pod annotations: %s", target, err)
		return false, nil
	}
	changed, err := updatePodAnnotations(target, v1.ContainerdAnnotations)
	if err != nil {
		if werr := os.WriteFile(target, before, 0644); werr != nil {
			return false, fmt.Errorf("%w: %w, restoring failed: %w", errUpdatePodAnnotations, err, werr)
		}
		return false, fmt.Errorf("%w: %w", errUpdatePodAnnotations, err)
	}
	if !changed {
		log.Println("runtime already configured and up to date, no need to restart containerd")
		return false, nil
	}
	log.Printf("updated pod annotations in %s, containerd has to be restarted", target)
	return true, nil
}

// criuConfigFor returns the content of the CRIU config file. With compress
// the memory pages are LZ4 compressed and decompressed with as many threads
// as the node has CPUs available (decompress-threads 0 is auto).
func criuConfigFor(compress bool, acceleration int) string {
	if !compress {
		return criuConfig
	}
	if acceleration < 1 {
		acceleration = defaultCompressAcceleration
	}
	return criuConfig + fmt.Sprintf("compress\ncompress-acceleration %d\ndecompress-threads 0\n", acceleration)
}
