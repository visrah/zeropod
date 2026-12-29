package shim

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/containerd/cgroups/v3/cgroup1"
	cgroupsv2 "github.com/containerd/cgroups/v3/cgroup2"
	"github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/process"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	runcC "github.com/containerd/go-runc"
	"github.com/containerd/log"
	"github.com/containerd/ttrpc"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/laravel/zeropod/activator"
	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/shim/v1"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	ErrAlreadyRestored      = errors.New("container is already restored")
	ErrNoCapacity           = errors.New("no capacity to restore")
	ErrRestoreRequestFailed = errors.New("restore request failed")
	ErrRestoreDial          = errors.New("failed to connect to node socket")
	ErrInvalidCheckpoint    = errors.New("checkpoint data invalid")
	ErrRecoveryFailed       = errors.New("restore recovery failed")
	// ErrNotAttempted means no restore was started, so the container is still
	// intact and must not be exited.
	ErrNotAttempted = errors.New("restore not attempted")
)

// Restore starts the container either from a checkpoint or from scratch
// depending on the configuration. If a restore from checkpoint fails, it will
// retry without the checkpoint and disable checkpointing for the rest of the
// container lifetime.
func (c *Container) Restore(ctx context.Context) (*runc.Container, process.Process, error) {
	return c.restoreAs(ctx, false)
}

// restoreAs restores the container, quietly if only a quiet port asked for it.
// A normal request for a quietly awake container makes it a normal wake.
func (c *Container) restoreAs(ctx context.Context, quiet bool) (*runc.Container, process.Process, error) {
	c.CheckpointRestore.Lock()
	defer c.CheckpointRestore.Unlock()

	if c.restoreFailed {
		return nil, nil, ErrRecoveryFailed
	}

	if c.EvacDrainStarted() {
		log.G(ctx).Info("evac drain started, not proceeding with restore")
		return c.Container, c.Process(), nil
	}

	if !c.ScaledDown() {
		if !quiet {
			c.promote()
		}
		return nil, nil, ErrAlreadyRestored
	}
	if c.stopping.Load() {
		return nil, nil, fmt.Errorf("%w: container is stopping", ErrNotAttempted)
	}
	// without a scale down there is nothing to put a quiet wake back to sleep
	c.quiet.Store(quiet && c.cfg.ScaleDownDuration != 0)
	c.quietSince.Store(time.Now().UnixNano())
	resp, err := c.restoreCapacityRequest(ctx)
	if err != nil {
		// log the error but continue with restoring
		log.G(ctx).WithError(err).Error("requesting restore capacity")
	} else if !resp.Allowed {
		if resp.RedirectAddr != "" {
			c.activator.SetConnectTimeout(time.Duration(c.cfg.ForwardConnectTimeout))
			if err := c.activator.ForwardToTarget(ctx, resp.RedirectAddr); err != nil {
				return nil, nil, fmt.Errorf("%w: %w", ErrNotAttempted, err)
			}
		}
		return nil, nil, ErrNoCapacity
	}
	// a caller that gave up while waiting for room must not start a restore
	// which can only fail and take the container with it
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrNotAttempted, err)
	}
	// from here on a caller which gives up must not cut a restore or its
	// recovery short, the restore has its own timeout
	ctx = context.WithoutCancel(ctx)
	cont, p, err := c.restore(ctx)
	// D: a failure may be passing, and the snapshot is the only copy of the
	// memory, so try it once more before giving it up
	if err != nil && !c.cfg.DisableCheckpointing {
		log.G(ctx).Errorf("restore failed, trying the snapshot again: %s", err)
		if killErr := killCgroupProcesses(c.cgroup); killErr != nil {
			log.G(ctx).WithError(killErr).Warn("killing leftover processes after failed restore")
		}
		cont, p, err = c.restore(ctx)
	}
	if err != nil && !c.cfg.DisableCheckpointing {
		log.G(ctx).Errorf("restore failed, disabling checkpointing and retrying: %s", err)
		c.disableCheckpointing()
		// a quiet wake which starts over has to be reported as running
		c.quiet.Store(false)
		cont, p, err = c.restore(ctx)
		if err != nil {
			c.restoreFailed = true
			err = fmt.Errorf("%w: %w", ErrRecoveryFailed, err)
			if killErr := killCgroupProcesses(c.cgroup); killErr != nil {
				log.G(ctx).WithError(killErr).Warn("killing leftover processes after failed restore")
			}
		}
	}
	c.ReleaseLogFIFOs()
	return cont, p, err
}

func (c *Container) restore(ctx context.Context) (_ *runc.Container, _ process.Process, retErr error) {
	// a failed restore keeps the image for another attempt
	defer func() {
		if retErr == nil {
			c.deleteImageAsync(ctx)
		}
	}()
	beforeRestore := time.Now()

	createReq := &task.CreateTaskRequest{
		ID:               c.ID(),
		Options:          c.createOpts,
		Bundle:           c.Bundle,
		Terminal:         false,
		Stdin:            c.initialProcess.Stdio().Stdin,
		Stdout:           c.initialProcess.Stdio().Stdout,
		Stderr:           c.initialProcess.Stdio().Stderr,
		ParentCheckpoint: "",
		Checkpoint:       nodev1.SnapshotPath(c.ID()),
	}

	if c.cfg.DisableCheckpointing {
		createReq.Checkpoint = ""
	}

	if createReq.Checkpoint != "" {
		c.removeStaleSysV(ctx)
		go prefetchPages(createReq.Checkpoint)
	}

	// a boost of an earlier restore may still be running, end it first
	c.cpuBoost.finish()
	var boost *cpuBoost
	if c.cfg.RestoreCPUBoost > 0 && createReq.Checkpoint != "" {
		var quota int64
		if r := c.cfg.Spec.Linux; r != nil && r.Resources != nil && r.Resources.CPU != nil && r.Resources.CPU.Quota != nil {
			quota = *r.Resources.CPU.Quota
		}
		boost = startCPUBoost(log.G(ctx), newCgroupLimiter(), c.Bundle, quota, c.cpuCgroup)
	}
	c.cpuBoost = boost
	// always put the limits back, also when the restore fails
	restored := false
	defer func() {
		if !restored {
			boost.abort()
		}
	}()

	container, err := runc.NewContainer(namespaces.WithNamespace(ctx, c.cfg.ContainerdNamespace), c.platform, createReq)
	if err != nil {
		return nil, nil, err
	}
	// it's important to restore the cgroup as NewContainer won't set it as
	// the process is not yet restored.
	container.CgroupSet(c.cgroup)

	var handleStarted HandleStartedFunc
	if c.preRestore != nil {
		var cleanup func()
		handleStarted, cleanup = c.preRestore()
		defer cleanup()
	}

	p, err := container.Process("")
	if err != nil {
		return nil, nil, err
	}
	log.G(ctx).Info("restore: process created")

	startCtx, startCancel := context.WithTimeout(ctx, time.Duration(c.cfg.CheckpointRestoreTimeout))
	defer startCancel()
	if err := p.Start(startCtx); err != nil {
		c.cleanupFailedStart(ctx, p)
		lines := printCriuLogs(ctx, filepath.Join(container.Bundle, "work", "restore.log"))
		c.sendFailEvent(v1.ContainerPhase_RESTORE_FAILED, lines)
		return nil, nil, fmt.Errorf("start failed during restore: %w", err)
	}
	// The cgroup from before the checkpoint can't be used on cgroup v1: the
	// library remembers that it was deleted, so stats, the OOM watcher and
	// cleanup would fail on it for the rest of the container's life.
	if cg, err := loadCgroupV1(p.Pid()); err != nil {
		log.G(ctx).WithError(err).Warn("loading cgroup of restored process")
	} else if cg != nil {
		c.cgroup = cg
		container.CgroupSet(cg)
	}
	c.Container = container
	c.process = p
	restored = true
	boost.settle(p.Pid(), c.cfg.RestoreCPUBoost)
	if l, err := newCgroupLimiter().cpuLimitOf(p.Pid()); err == nil {
		c.cpuCgroup = l
	}
	c.setPhaseNotify(v1.ContainerPhase_RUNNING, time.Since(beforeRestore))
	log.G(ctx).Printf("restored process: %d in %s", p.Pid(), c.metrics.LastRestoreDuration.AsDuration())

	if c.postRestore != nil {
		c.postRestore(container, handleStarted)
	}

	// process is running again, we don't need to redirect traffic anymore
	// The process is restored and running at this point. A failure to turn
	// the redirects off must not fail the restore, the caller would retry and
	// kill a healthy container. While the redirects stay on, the activator
	// still proxies to the process, which only costs some latency.
	if err := disableRedirectsWithRetry(ctx, c.activator.DisableRedirects); err != nil {
		log.G(ctx).WithError(err).Error("could not disable redirects after restore, traffic is proxied until the next attempt")
	}
	if c.cfg.DisableCheckpointing {
		// when checkpointing is disabled, container processes can take a while
		// to start listening on the configured ports. We wait for all ports to
		// be ready to avoid routing traffic into a void.
		for _, port := range c.cfg.Ports {
			listeningPortReady(c.Pid(), port)
		}
	}

	return container, p, nil
}

// cleanupFailedStart cleans up after runc got killed during restore (e.g.
// timeout or OOM). runc bind mounts the rootfs to criu-root in its state dir
// and can't unmount it when killed. This leaks the mount and makes runc delete
// fail to remove the state dir (while still succeeding with --force), so the
// next runc create with the same ID fails. We don't use p.Delete as that also
// unmounts the rootfs.
func (c *Container) cleanupFailedStart(ctx context.Context, p process.Process) {
	initProc, ok := p.(*process.Init)
	if !ok {
		return
	}
	criuRoot := filepath.Join(initProc.Runtime().Root, c.ID(), "criu-root")
	if err := unix.Unmount(criuRoot, unix.MNT_DETACH); err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) {
		log.G(ctx).WithError(err).Warn("unmounting criu root after failed start")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := initProc.Runtime().Delete(ctx, c.ID(), &runcC.DeleteOpts{Force: true}); err != nil {
		log.G(ctx).WithError(err).Warn("deleting runc container after failed start")
	}
}

// MigrationRestore requests a restore from the node. If a matching migration is
// found, it sets the Checkpoint path in the CreateTaskRequest.
func MigrationRestore(ctx context.Context, r *task.CreateTaskRequest, cfg *v1.Config) (bool, error) {
	conn, err := net.Dial("unix", nodev1.SocketPath)
	if err != nil {
		return false, fmt.Errorf("%w: dialing node service: %w", ErrRestoreDial, err)
	}
	log.G(ctx).Infof("creating restore request for container: %s", cfg.ContainerName)

	podIP := ""
	sandboxIP, err := getSandboxIP(cfg)
	if err != nil {
		log.G(ctx).Warnf("getting sandbox IP failed: %s, connections won't be forwarded during migration", err)
	} else {
		podIP = sandboxIP.String()
	}

	restoreReq := &nodev1.RestoreRequest{
		MigrationInfo: &nodev1.MigrationInfo{ImageId: r.ID},
		PodInfo: &nodev1.PodInfo{
			Name:          cfg.PodName,
			Namespace:     cfg.PodNamespace,
			ContainerName: cfg.ContainerName,
			Ip:            podIP,
		},
	}
	nodeClient := nodev1.NewNodeClient(ttrpc.NewClient(conn))
	//nolint:errcheck
	defer conn.Close()
	resp, err := nodeClient.Restore(ctx, restoreReq)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrRestoreRequestFailed, err)
	}
	if len(cfg.Ports) == 0 {
		for _, p := range resp.MigrationInfo.Ports {
			cfg.Ports = append(cfg.Ports, uint16(p))
		}
	}

	log.G(ctx).Infof("restore response: %v", resp.MigrationInfo)

	if err := validateCheckpointData(nodev1.SnapshotPath(resp.MigrationInfo.ImageId)); err != nil {
		return false, fmt.Errorf("%w: %w", ErrInvalidCheckpoint, err)
	}
	r.Checkpoint = nodev1.SnapshotPath(resp.MigrationInfo.ImageId)
	log.G(ctx).Infof("setting checkpoint dir for restore: %s", r.Checkpoint)

	// we set the criu work path for the live migration to work (the lazy pages
	// socket needs to be there) and also so the restore stats are stored in the
	// image directory.
	if err := setCriuWorkPath(r, r.Checkpoint); err != nil {
		return false, err
	}

	if !resp.MigrationInfo.LiveMigration {
		return true, nil
	}

	// wait for the lazy pages socket file to exist to ensure the pages
	// server is up and running.
	if err := waitForLazyPagesSocket(ctx, r.Checkpoint, time.Second); err != nil {
		log.G(ctx).Errorf("aborting restore: %s", err)
		r.Checkpoint = ""
		return false, nil
	}

	return false, nil
}

// waitForLazyPagesSocket waits until the lazy-pages.socket file exists in the
// supplied checkpointPath.
func waitForLazyPagesSocket(ctx context.Context, checkpointPath string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("timeout waiting for lazy-pages.socket")
		default:
			_, err := os.Stat(filepath.Join(checkpointPath, "lazy-pages.socket"))
			if err == nil {
				return nil
			}
			time.Sleep(time.Millisecond)
		}
	}
}

func setCriuWorkPath(r *task.CreateTaskRequest, path string) error {
	m := new(options.Options)
	if err := r.Options.UnmarshalTo(m); err != nil {
		return err
	}
	m.CriuWorkPath = path
	any, err := anypb.New(m)
	if err != nil {
		return err
	}
	r.Options = any
	return nil
}

func FinishRestore(ctx context.Context, id string, cfg *v1.Config, startTime time.Time) error {
	conn, err := net.Dial("unix", nodev1.SocketPath)
	if err != nil {
		return fmt.Errorf("dialing node service: %w", err)
	}
	//nolint:errcheck
	defer conn.Close()

	restoreReq := &nodev1.RestoreRequest{
		PodInfo: &nodev1.PodInfo{
			Name:          cfg.PodName,
			Namespace:     cfg.PodNamespace,
			ContainerName: cfg.ContainerName,
		},
		MigrationInfo: &nodev1.MigrationInfo{
			ImageId:      id,
			RestoreStart: timestamppb.New(startTime),
			RestoreEnd:   timestamppb.Now(),
		},
	}
	nodeClient := nodev1.NewNodeClient(ttrpc.NewClient(conn))
	if _, err := nodeClient.FinishRestore(ctx, restoreReq); err != nil {
		return err
	}

	return nil
}

func validateCheckpointData(snapshotPath string) error {
	_, err := os.Stat(filepath.Join(snapshotPath, "descriptors.json"))
	return err
}

func getSandboxIP(cfg *v1.Config) (*netip.Addr, error) {
	netNSPath, err := GetNetworkNS(cfg.Spec)
	if err != nil {
		return nil, err
	}
	targetNS, err := ns.GetNS(netNSPath)
	if err != nil {
		return nil, err
	}
	var sandboxIPs []netip.Addr
	if err := targetNS.Do(func(nn ns.NetNS) error {
		sandboxIPs, err = activator.GetSandboxIPs("eth0")
		return err
	}); err != nil {
		return nil, err
	}
	if len(sandboxIPs) == 0 {
		return nil, fmt.Errorf("sandbox IP not found")
	}
	return &sandboxIPs[0], nil
}

// removeStaleSysV cleans up SysV shared memory the checkpointed container left
// in the IPC namespace it shares with its pod, as CRIU can't restore it
// otherwise. Failures are only logged, the restore decides about success.
func (c *Container) removeStaleSysV(ctx context.Context) {
	spec, err := GetSpec(c.Bundle)
	if err != nil {
		log.G(ctx).Warnf("reading spec to clean up sysv ipc: %s", err)
		return
	}
	path := podIPCNamespacePath(spec)
	if path == "" {
		return
	}
	n, err := removeStaleSysVShm(ctx, path)
	if err != nil {
		log.G(ctx).Warnf("cleaning up sysv shm in %s: %s", path, err)
		return
	}
	if n > 0 {
		log.G(ctx).Infof("removed %d stale sysv shm segments from %s", n, path)
	}
}

// loadCgroupV1 returns the cgroup of pid on a cgroup v1 or hybrid node, and
// nil on cgroup v2.
func loadCgroupV1(pid int) (cgroup1.Cgroup, error) {
	if cgroups.Mode() == cgroups.Unified {
		return nil, nil
	}
	return cgroup1.Load(cgroup1.PidPath(pid))
}

// killCgroupProcesses sends SIGKILL to all processes in the cgroup.
func killCgroupProcesses(cg any) error {
	switch cg := cg.(type) {
	case nil:
		return nil
	case *cgroupsv2.Manager:
		if err := cg.Kill(); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	case cgroup1.Cgroup:
		procs, err := cg.Processes(cgroup1.Freezer, true)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("listing cgroup processes: %w", err)
		}
		for _, p := range procs {
			if err := unix.Kill(p.Pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported cgroup type %T", cg)
	}
}

// disableRedirectsWithRetry calls disable up to three times.
func disableRedirectsWithRetry(ctx context.Context, disable func() error) error {
	var err error
	for i := range 3 {
		if err = disable(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(i+1) * 5 * time.Millisecond):
		}
	}
	return err
}
