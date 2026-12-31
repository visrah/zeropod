package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/process"
	runcC "github.com/containerd/go-runc"
	"github.com/containerd/log"
	"github.com/icza/backscanner"
	"github.com/laravel/zeropod/activator"
	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/shim/v1"
)

// errActiveDuringScaleDown is returned when a connection reached the app after
// it was found to be idle.
var errActiveDuringScaleDown = errors.New("activity while scaling down")

// errHeld is returned while the pod is held, see [nodev1.HoldPath].
var errHeld = errors.New("not scaling down, the pod is held")

// held reports whether the pod may not be scaled down. It keeps the pod awake
// when that can not be told.
func (c *Container) held() bool {
	if c.cfg.PodUID == "" {
		return false
	}
	_, err := os.Stat(nodev1.HoldPath(c.cfg.PodUID))
	return !errors.Is(err, os.ErrNotExist)
}

func (c *Container) scaleDown(ctx context.Context) error {
	return c.scaleDownIfIdle(ctx, nil)
}

// scaleDownIfIdle scales down, unless there was activity after *seen. A nil
// seen skips the check.
func (c *Container) scaleDownIfIdle(ctx context.Context, seen *time.Time) error {
	if c.cfg.DryRun {
		return c.dryRunScaleDown(ctx)
	}

	c.CheckpointRestore.Lock()
	defer c.CheckpointRestore.Unlock()

	if c.ScaledDown() || c.stopping.Load() {
		return nil
	}
	// only the annotation may scale down by killing, see checkpointFallback
	if c.checkpointFallback.Load() {
		return nil
	}

	if n := c.inFlightExecs(); n > 0 {
		log.G(ctx).Infof("not scaling down, %d exec(s) in flight", n)
		return nil
	}

	// a nil seen is the start of a migrated container: it has no process whose
	// memory could be lost, and must end up scaled down.
	if seen != nil && c.held() {
		return errHeld
	}

	c.scalingDown.Store(true)
	defer c.scalingDown.Store(false)
	if err := c.activator.Reset(); err != nil {
		return err
	}
	// New connections go to the activator from here on. One which the app
	// accepted just before would be closed by the restore, so look again.
	if seen != nil {
		if last, err := c.lastActivity(); err == nil && last.After(*seen) {
			if err := c.activator.DisableRedirects(); err != nil {
				return err
			}
			return errActiveDuringScaleDown
		}
	}

	c.holdLogFIFOs(ctx)
	scaleDownFunc := c.checkpoint
	if c.cfg.DisableCheckpointing {
		scaleDownFunc = c.kill
	}
	if err := scaleDownFunc(ctx); err != nil {
		c.ReleaseLogFIFOs()
		return err
	}

	return nil
}

func (c *Container) kill(ctx context.Context) error {
	log.G(ctx).Infof("checkpointing is disabled, scaling down by killing")

	// we access the initProcess so we can force delete
	initProcess, ok := c.process.(*process.Init)
	if !ok {
		return fmt.Errorf("process is not of type %T, got %T", process.Init{}, c.process)
	}

	before := time.Now()
	if sig, ok := c.cfg.StopSignal.(syscall.Signal); ok {
		c.gracefulStop(ctx, initProcess, sig)
	}
	// we force-delete the container from runc, which executes a kill
	// signal if the process is still alive and then waits until the process
	// is fully stopped.
	if err := initProcess.Runtime().Delete(ctx, c.id, &runcC.DeleteOpts{Force: true}); err != nil {
		return err
	}

	c.setPhaseNotify(v1.ContainerPhase_SCALED_DOWN, time.Since(before))
	return nil
}

func (c *Container) prepareSnapshotDir() (string, string, error) {
	snapshotDir := nodev1.SnapshotPath(c.ID())
	if err := os.RemoveAll(snapshotDir); err != nil {
		return "", "", fmt.Errorf("unable to prepare snapshot dir: %w", err)
	}
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		return "", "", err
	}
	return snapshotDir, nodev1.WorkDirPath(c.ID()), nil
}

func (c *Container) checkpoint(ctx context.Context) error {
	c.cpuBoost.finish()
	snapshotDir, workDir, err := c.prepareSnapshotDir()
	if err != nil {
		return err
	}
	log.G(ctx).Infof("checkpointing process %d of container to %s", c.process.Pid(), snapshotDir)
	// remember the cgroup before the process is gone, restore-cpu-boost needs it
	if l, err := newCgroupLimiter().cpuLimitOf(c.process.Pid()); err == nil {
		c.cpuCgroup = l
	}

	initProcess, ok := c.process.(*process.Init)
	if !ok {
		return fmt.Errorf("process is not of type %T, got %T", process.Init{}, c.process)
	}

	opts := &runcC.CheckpointOpts{
		WorkDir:                  workDir,
		AllowOpenTCP:             false,
		AllowExternalUnixSockets: true,
		AllowTerminal:            false,
		FileLocks:                true,
		EmptyNamespaces:          []string{},
		ExtraArgs:                c.checkpointExtraArgs(),
	}

	resetOnErr := func() {
		_ = c.activator.DisableRedirects()
		lines := printCriuLogs(ctx, filepath.Join(workDir, "dump.log"))
		c.sendFailEvent(v1.ContainerPhase_CHECKPOINT_FAILED, lines)
	}

	if err := c.storeListeners(ctx); err != nil {
		log.G(ctx).WithError(err).Error("storing listeners in snaphsot path")
	}

	if c.cfg.PreDump {
		// for the pre-dump we set the ImagePath to be a sub-path of our container image path
		opts.ImagePath = nodev1.PreDumpDir(c.ID())

		beforePreDump := time.Now()
		preDumpCtx, preDumpCancel := context.WithTimeout(ctx, time.Duration(c.cfg.CheckpointRestoreTimeout))
		err := initProcess.Runtime().Checkpoint(preDumpCtx, c.ID(), opts, runcC.PreDump)
		preDumpCancel()
		if err != nil {
			log.G(ctx).Errorf("error pre-dumping container: %s", err)
			resetOnErr()
			return err
		}

		log.G(ctx).Infof("pre-dumping done in %s", time.Since(beforePreDump))
	}

	if c.cfg.PreDump {
		// ParentPath is the relative path from the ImagePath to the pre-dump dir.
		opts.ParentPath = nodev1.RelativePreDumpDir()
	}

	// ImagePath is always the same, regardless of pre-dump
	opts.ImagePath = snapshotDir

	beforeCheckpoint := time.Now()
	if err := func() error {
		runcCtx, runcCancel := context.WithTimeout(ctx, time.Duration(c.cfg.CheckpointRestoreTimeout))
		defer runcCancel()
		return initProcess.Runtime().Checkpoint(runcCtx, c.ID(), opts)
	}(); err != nil {
		log.G(ctx).Errorf("error checkpointing container: %s", err)
		resetOnErr()
		return err
	}

	c.setPhaseNotify(v1.ContainerPhase_SCALED_DOWN, time.Since(beforeCheckpoint))
	log.G(ctx).Infof("checkpointing done in %s", c.metrics.LastCheckpointDuration.AsDuration())

	return nil
}

const checkpointArgSkipTCPInFlight = "--tcp-skip-in-flight"

func (c *Container) checkpointExtraArgs() []string {
	def := []string{}
	spl := strings.Split(c.runcVersion, ".")
	if len(spl) < 2 {
		return def
	}
	maj, err := strconv.Atoi(spl[0])
	if err != nil {
		return def
	}
	min, err := strconv.Atoi(spl[1])
	if err != nil {
		return def
	}
	if maj == 1 && min >= 3 || maj > 1 {
		return []string{checkpointArgSkipTCPInFlight}
	}
	return def
}

func (c *Container) storeListeners(ctx context.Context) error {
	f, err := os.Create(nodev1.ListenersFile(c.ID()))
	if err != nil {
		return err
	}
	//nolint:errcheck
	defer f.Close()
	return json.NewEncoder(f).Encode(c.activator.GetListeners(ctx, c.Pid()))
}

func (c *Container) loadListeners(ports ...uint16) (activator.Listeners, error) {
	f, err := os.Open(nodev1.ListenersFile(c.ID()))
	if err != nil {
		return nil, err
	}
	//nolint:errcheck
	defer f.Close()
	listeners := activator.Listeners{}
	if err := json.NewDecoder(f).Decode(&listeners); err != nil {
		return nil, err
	}

	filtered := activator.Listeners{}
	for _, ln := range listeners {
		if slices.Contains(ports, ln.Port) {
			filtered = append(filtered, ln)
		}
	}
	return filtered, nil
}

func printCriuLogs(ctx context.Context, file string) string {
	lines, err := getLastLines(file, 20)
	if err != nil {
		log.G(ctx).Errorf("error reading criu log: %s", err)
	}
	log.G(ctx).Errorf("last 20 lines of criu log: %s", lines)
	if hint := criuFailureHint(file); hint != "" {
		log.G(ctx).Error(hint)
		lines += "\n" + hint
	}
	return lines
}

// criuFailureHint looks for well known causes of a failed dump in the whole
// criu log and returns a short hint on how to fix it.
func criuFailureHint(file string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	log := string(b)
	switch {
	case strings.Contains(log, "Unsupported proto 262"):
		return "hint: the application uses MPTCP sockets which CRIU can not dump. " +
			"For Go programs set GODEBUG=multipathtcp=0 in the container environment."
	case strings.Contains(log, "Can't get rlimit"):
		return "hint: criu could not read the rlimits of the container process, " +
			"the shim needs CAP_SYS_RESOURCE to checkpoint processes of other users."
	}
	return ""
}

func getLastLines(filepath string, num int) (string, error) {
	file, err := os.Open(filepath)
	if err != nil {
		return "", err
	}
	//nolint:errcheck
	defer file.Close()
	stat, err := os.Stat(filepath)
	if err != nil {
		return "", err
	}
	lines := make([]string, 0, num)
	scanner := backscanner.New(file, int(stat.Size()))
	linesRead := 0
	for {
		line, _, err := scanner.Line()
		if err != nil {
			if err == io.EOF {
				return strings.Join(lines, `\n`), nil
			}
			return "", fmt.Errorf("reading log lines: %w", err)
		}
		lines = slices.Insert(lines, 0, line)
		if linesRead >= num {
			break
		}
		linesRead++
	}
	return strings.Join(lines, "\n"), nil
}

// gracefulStop sends sig to the container's init process and waits until it
// has stopped or the stop timeout is over. It cannot use the process' Wait as
// exit handling is blocked on the checkpoint/restore lock we are holding, so
// it polls the runc state instead. Errors are logged only, the caller falls
// back to force-deleting the container.
func (c *Container) gracefulStop(ctx context.Context, p *process.Init, sig syscall.Signal) {
	log.G(ctx).Infof("sending %s and waiting up to %s for process to stop", sig, c.cfg.StopTimeout)
	if err := p.Kill(ctx, uint32(sig), false); err != nil {
		log.G(ctx).WithError(err).Warn("sending stop signal, killing instead")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.cfg.StopTimeout)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := p.Runtime().State(ctx, c.id)
		if err != nil {
			if ctx.Err() == nil {
				log.G(ctx).WithError(err).Warn("getting container state, killing instead")
			}
			break
		}
		if state.Status == "stopped" {
			return
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
			continue
		}
		break
	}
	log.G(ctx).Warnf("process did not stop within %s, killing", c.cfg.StopTimeout)
}
