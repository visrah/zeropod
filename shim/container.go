// Package shim contains the zeropod container handling
package shim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/process"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/runc"
	"github.com/containerd/containerd/v2/pkg/stdio"
	"github.com/containerd/containerd/v2/pkg/sys/reaper"
	"github.com/containerd/errdefs"
	runcC "github.com/containerd/go-runc"
	"github.com/containerd/log"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/laravel/zeropod/activator"
	"github.com/laravel/zeropod/activator/reuse"
	nodev1 "github.com/laravel/zeropod/api/node/v1"
	v1 "github.com/laravel/zeropod/api/shim/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type HandleStartedFunc func(*runc.Container, process.Process)

type Container struct {
	*runc.Container
	// mutex to lock during checkpoint/restore operations to ensure we don't try
	// to restore during checkpoint or the other way around.
	CheckpointRestore *sync.Mutex

	context        context.Context
	id             string
	createOpts     *anypb.Any
	rootfs         []*types.Mount
	activator      activator.Activator
	cfg            *v1.Config
	initialProcess process.Process
	process        process.Process
	cgroup         any
	logFIFOs       []*os.File
	logFIFOsMu     sync.Mutex
	scaledDown     atomic.Bool
	// scalingDown is set from the moment a scale down redirects connections
	// until it ends, so peek ports don't dial into it and wake the container.
	scalingDown atomic.Bool
	// quiet is set while the container is awake only because a quiet port was
	// connected to. The manager is not told, so the pod is left as it was.
	quiet atomic.Bool
	// quietSince is when the current quiet wake began, in Unix nanoseconds.
	quietSince       atomic.Int64
	execs            map[string]struct{}
	execsMu          sync.Mutex
	dryRunScaledDown bool
	dryRunSince      time.Time
	dryRunPollTimer  *time.Timer
	// checkpointFallback is set when checkpointing had to be disabled at
	// runtime after a failure, so a config reload does not undo it.
	checkpointFallback atomic.Bool
	// stopping is set once the container is killed or deleted.
	stopping atomic.Bool
	// checkpointFailures counts scale downs that failed in a row.
	checkpointFailures atomic.Int32
	cpuSample          cpuSample
	// cpuCgroup is the CPU cgroup the container last ran in, used to find the
	// pod cgroup for restore-cpu-boost.
	cpuCgroup cpuLimit
	// cpuBoost is the boost of the last restore, nil if there was none.
	cpuBoost       *cpuBoost
	skipStart      bool
	netNS          ns.NetNS
	peekListeners  []net.Listener
	scaleDownTimer *time.Timer
	// listened is set once the app has been seen listening on its port.
	listened         atomic.Bool
	initTimer        *time.Timer
	initBackoff      time.Duration
	evacDrainStarted atomic.Bool
	drainTimer       *time.Timer
	drainStartTime   time.Time
	platform         stdio.Platform
	preRestore       func() (HandleStartedFunc, func())
	postRestore      func(*runc.Container, HandleStartedFunc)
	events           chan *v1.ContainerStatus
	evacuation       sync.Once
	metrics          *v1.ContainerMetrics
	runcVersion      string
	lastConfigReload time.Time
	restoreFailed    bool
}

func New(ctx context.Context, cfg *v1.Config, r *taskAPI.CreateTaskRequest, pt stdio.Platform, events chan *v1.ContainerStatus) (*Container, error) {
	ctx = WithContainerLogger(ctx, r.ID)
	// get network ns of our container and store it for later use
	netNSPath, err := GetNetworkNS(cfg.Spec)
	if err != nil {
		return nil, err
	}

	targetNS, err := ns.GetNS(netNSPath)
	if err != nil {
		return nil, err
	}

	vers, err := (&runcC.Runc{}).Version(ctx)
	if err != nil {
		log.G(ctx).Warnf("unable to get runc version: %s", err)
	}
	log.G(ctx).Debugf("configuring zeropod shim with runc version %q", vers.Runc)

	c := &Container{
		id:                r.ID,
		createOpts:        r.Options,
		rootfs:            r.Rootfs,
		context:           ctx,
		platform:          pt,
		cfg:               cfg,
		netNS:             targetNS,
		CheckpointRestore: &sync.Mutex{},
		events:            events,
		metrics:           newMetrics(cfg, true),
		runcVersion:       vers.Runc,
	}

	if c.cfg.ReuseportActivator {
		log.G(ctx).Info("using reuseport activator")
		act, err := reuse.New(ctx, c.netNS, c.cfg.Spec.Linux.CgroupsPath, c.activatorOpts(ctx)...)
		if err != nil {
			return nil, err
		}
		c.activator = act
	}

	return c, nil
}

func (c *Container) Register(ctx context.Context, container *runc.Container) error {
	c.Container = container
	c.cgroup = container.Cgroup()

	p, err := container.Process("")
	if err != nil {
		return errdefs.Resolve(err)
	}
	c.process = p
	c.initialProcess = p

	if c.SkipStart() {
		c.setPhaseNotify(v1.ContainerPhase_SCALED_DOWN, 0)
	} else {
		c.setPhaseNotify(v1.ContainerPhase_RUNNING, 0)
	}
	if !c.SkipStart() {
		if l, err := newCgroupLimiter().cpuLimitOf(c.Pid()); err == nil {
			c.cpuCgroup = l
		}
	}
	if err := ensureRootOnlyDir(KdatDir); err != nil {
		// not fatal: without the directory CRIU just skips its cache
		log.G(ctx).Warnf("preparing criu cache dir: %s", err)
	}
	if err := c.initActivator(ctx); err != nil {
		log.G(ctx).Warnf("activator init failed, disabling scale down: %s", err)
		c.cfg.ScaleDownDuration = 0
	}
	// without peek ports a caller falls back to the real port, so this is not fatal
	if err := c.startPeekPorts(c.context); err != nil {
		log.G(ctx).Warnf("peek ports: %s", err)
	}
	if c.SkipStart() {
		if err := c.scaleDown(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (c *Container) Config() *v1.Config {
	return c.cfg
}

func (c *Container) reloadConfig(ctx context.Context) error {
	if c.cfg.LastModified().Equal(c.lastConfigReload) {
		log.G(ctx).Debugf("config file up to date: %s", c.lastConfigReload)
		return nil
	}
	log.G(ctx).Debug("reloading config")
	spec, err := GetSpec(c.Bundle)
	if err != nil {
		return fmt.Errorf("getting container spec: %w", err)
	}
	// copy ports since they might have been discovered on first startup
	ports := c.cfg.Ports
	cfg, err := v1.NewConfig(ctx, spec)
	if err != nil {
		return fmt.Errorf("creating config: %w", err)
	}
	c.cfg = cfg
	if len(c.cfg.Ports) == 0 {
		c.cfg.Ports = ports
	}
	if c.checkpointFallback.Load() {
		c.disableCheckpointing()
	}
	if act, ok := c.activator.(*reuse.Activator); ok {
		if err := act.Reload(c.activatorOpts(ctx)...); err != nil {
			return err
		}
	}
	c.lastConfigReload = c.cfg.LastModified()
	return nil
}

func (c *Container) ScheduleScaleDown() {
	c.scheduleScaleDownIn(c.cfg.ScaleDownDuration)
}

func (c *Container) scheduleScaleDownIn(in time.Duration) {
	// cancel any potential pending scaledonws
	c.CancelScaleDown()

	if in == 0 {
		log.G(c.context).Info("scale down is disabled")
		return
	}
	if c.checkpointFallback.Load() {
		log.G(c.context).Info("staying awake, checkpointing failed before and killing would lose the memory")
		return
	}

	log.G(c.context).Infof("scheduling scale down in %s", in)
	if c.scaleDownTimer == nil {
		c.scaleDownTimer = time.AfterFunc(in, func() {
			c.scaleDownCheck()
		})
		return
	}
	c.scaleDownTimer.Reset(in)
}

// promote turns a quiet wake into a normal one, reporting it as running.
func (c *Container) promote() {
	if c.quiet.CompareAndSwap(true, false) {
		c.sendEvent(c.Status())
		c.ScheduleScaleDown()
	}
}

// quietCheck puts a quietly woken container back to sleep, unless a client has
// connected to one of its own ports since.
func (c *Container) quietCheck() {
	last, err := c.lastActivity()
	if err == nil && last.UnixNano() > c.quietSince.Load() {
		c.promote()
		return
	}
	// a client may connect while this is going to sleep
	since := time.Unix(0, c.quietSince.Load())
	if err := c.scaleDownIfIdle(c.context, &since); err != nil {
		if errors.Is(err, errHeld) {
			log.G(c.context).Info(err)
			c.scheduleScaleDownIn(c.cfg.ScaleDownDuration)
			return
		}
		log.G(c.context).Warnf("sleeping again after a quiet wake failed: %s", err)
		c.promote()
	}
}

// stillStarting reports whether the app has yet to listen on its port, for
// example while it runs its installer: freezing it there drops its connections
// half way through. A container with a CPU activity threshold is a worker whose
// port exists only to wake it, so nothing will ever listen there.
func (c *Container) stillStarting() bool {
	if c.cfg.CPUActivityThreshold > 0 || c.listened.Load() {
		return false
	}
	if !appListening(c.process.Pid(), c.cfg.Ports) {
		return true
	}
	c.listened.Store(true)
	return false
}

func (c *Container) scaleDownCheck() {
	if c.quiet.Load() {
		c.quietCheck()
		return
	}
	if !c.activator.Started() {
		c.scaleDownTimer.Reset(c.initRetry())
		log.G(c.context).Infof("activator not ready, delaying scale down by %s", c.initBackoff)
		return
	}
	if c.stillStarting() {
		log.G(c.context).Infof("delaying scale down by %s, nothing listens on %v yet", c.cfg.ScaleDownDuration, c.cfg.Ports)
		c.scaleDownTimer.Reset(c.cfg.ScaleDownDuration)
		return
	}

	last, err := c.lastActivity()
	if errors.Is(err, activator.NoActivityRecordedErr{}) {
		log.G(c.context).Info(err)
	} else if err != nil {
		log.G(c.context).Warnf("unable to get last TCP activity from tracker, staying awake: %s", err)
		c.scaleDownTimer.Reset(c.cfg.ScaleDownDuration)
		return
	} else {
		log.G(c.context).Infof("last activity was %s ago", time.Since(last))

		if time.Since(last) < c.cfg.ScaleDownDuration {
			// we want to delay the scaledown by c.cfg.ScaleDownDuration
			// after the last activity
			delay := c.cfg.ScaleDownDuration - time.Since(last)
			// do not schedule into the past :)
			if delay < 0 {
				return
			}

			log.G(c.context).Infof("delaying scale down by %s", delay)
			// start the CPU window now, so the busy period that kept the
			// container awake does not count against the next check.
			c.sampleCPU()
			c.scaleDownTimer.Reset(delay)
			// we reload the config here to ensure ignored addresses are up to
			// date and potentially fix a scaledown issue.
			if err := c.reloadConfig(c.context); err != nil {
				log.G(c.context).WithError(err).Error("reloading config")
			}
			return
		}
	}

	if busy, pct := c.cpuBusy(); busy {
		log.G(c.context).Infof("delaying scale down by %s, container used %.1f%% CPU", c.cfg.ScaleDownDuration, pct)
		c.scaleDownTimer.Reset(c.cfg.ScaleDownDuration)
		return
	}

	log.G(c.context).Info("scaling down after scale down duration is up")

	if err := c.scaleDownIfIdle(c.context, &last); err != nil {
		if errors.Is(err, errActiveDuringScaleDown) || errors.Is(err, errHeld) {
			log.G(c.context).Info(err)
			c.scaleDownTimer.Reset(c.cfg.ScaleDownDuration)
			return
		}
		// A failed dump leaves the process running, so it is safe to try
		// again later. Only give up on checkpointing when it keeps failing.
		if n := c.checkpointFailures.Add(1); n >= maxCheckpointFailures {
			log.G(c.context).Errorf("scale down failed %d times in a row, staying awake from now on: %s", n, err)
			c.disableCheckpointing()
			return
		} else {
			log.G(c.context).Warnf("scale down failed (%d of %d), will try again: %s", n, maxCheckpointFailures, err)
		}
		c.scaleDownTimer.Reset(c.cfg.ScaleDownDuration)
		return
	}
	c.checkpointFailures.Store(0)
}

func (c *Container) CancelScaleDown() {
	if c.scaleDownTimer == nil {
		return
	}
	c.scaleDownTimer.Stop()
}

func (c *Container) setPhase(phase v1.ContainerPhase, duration time.Duration) {
	switch phase {
	case v1.ContainerPhase_RUNNING:
		if duration != 0 {
			c.metrics.LastRestore = timestamppb.Now()
		}
		c.scaledDown.Store(false)
		c.sampleCPU()
		c.metrics.Running = true
	case v1.ContainerPhase_SCALED_DOWN:
		if duration != 0 {
			c.metrics.LastCheckpoint = timestamppb.Now()
		}
		c.scaledDown.Store(true)
		c.metrics.Running = false
		if err := c.updateCheckpointMemoryBytes(); err != nil {
			log.G(c.context).WithError(err).Error("updating checkpoint memory metric")
		}
	}
}

func (c *Container) setPhaseNotify(phase v1.ContainerPhase, duration time.Duration) {
	c.setPhase(phase, duration)
	if c.quiet.Load() {
		return
	}
	if duration != 0 {
		switch phase {
		case v1.ContainerPhase_RUNNING:
			c.metrics.LastRestoreDuration = durationpb.New(duration)
		case v1.ContainerPhase_SCALED_DOWN:
			c.metrics.LastCheckpointDuration = durationpb.New(duration)
		}
	}
	c.sendEvent(c.Status())
}

func (c *Container) sendFailEvent(phase v1.ContainerPhase, l string) {
	switch phase {
	case v1.ContainerPhase_CHECKPOINT_FAILED:
		c.metrics.CheckpointErrors += 1
	case v1.ContainerPhase_RESTORE_FAILED:
		c.metrics.RestoreErrors += 1
	}
	status := c.Status()
	status.Phase = phase
	status.EventLog = l
	c.sendEvent(status)
}

// sendDryRunEvent sends a status event carrying a simulated dry-run action in
// EventLog, with DryRun set and the real phase left untouched (dry-run never
// changes it), so the manager can create a distinct Kubernetes Event without
// affecting phase-based logic like in-place resource scaling or status
// labels.
func (c *Container) sendDryRunEvent(eventLog string) {
	status := c.Status()
	status.DryRun = true
	status.EventTime = timestamppb.Now()
	status.EventLog = eventLog
	c.sendEvent(status)
}

func (c *Container) SetSkipStart(skip bool) {
	c.skipStart = skip
}

func (c *Container) SkipStart() bool {
	return c.skipStart
}

func (c *Container) Status() *v1.ContainerStatus {
	eventTime := timestamppb.Now()
	phase := v1.ContainerPhase_RUNNING
	if c.metrics.LastRestore != nil {
		eventTime = c.metrics.LastRestore
	}
	eventDuration := c.metrics.LastRestoreDuration
	if c.ScaledDown() {
		phase = v1.ContainerPhase_SCALED_DOWN
		if c.metrics.LastCheckpoint != nil {
			eventTime = c.metrics.LastCheckpoint
		}
		eventDuration = c.metrics.LastCheckpointDuration
	}
	return &v1.ContainerStatus{
		Id:            c.ID(),
		Name:          c.cfg.ContainerName,
		PodName:       c.cfg.PodName,
		PodNamespace:  c.cfg.PodNamespace,
		Phase:         phase,
		EventTime:     eventTime,
		EventDuration: eventDuration,
	}
}

func (c *Container) sendEvent(event *v1.ContainerStatus) {
	select {
	case c.events <- event:
	default:
		log.G(c.context).Infof("channel full, discarding event: %v", event)
	}
}

func (c *Container) ScaledDown() bool {
	return c.scaledDown.Load()
}

// AddExec tracks an exec as in flight, which prevents scaling down until it
// is removed with RemoveExec. It waits for any checkpoint or restore in
// progress and returns whether the container is scaled down.
func (c *Container) AddExec(id string) bool {
	c.CheckpointRestore.Lock()
	defer c.CheckpointRestore.Unlock()
	c.execsMu.Lock()
	defer c.execsMu.Unlock()
	if c.execs == nil {
		c.execs = map[string]struct{}{}
	}
	c.execs[id] = struct{}{}
	if !c.scaledDown.Load() {
		// someone is in the container, a quiet wake is no longer just a check
		c.promote()
	}
	return c.scaledDown.Load()
}

// RemoveExec stops tracking an exec and returns the number of execs still in
// flight.
func (c *Container) RemoveExec(id string) int {
	c.execsMu.Lock()
	defer c.execsMu.Unlock()
	delete(c.execs, id)
	return len(c.execs)
}

func (c *Container) inFlightExecs() int {
	c.execsMu.Lock()
	defer c.execsMu.Unlock()
	return len(c.execs)
}

func (c *Container) ID() string {
	return c.id
}

func (c *Container) InitialProcess() process.Process {
	return c.initialProcess
}

// WaitInit blocks until the container's init process exits. Every restore
// replaces the process object and a checkpoint never completes the one it
// replaces, so only the first one is certain to be completed. The runtime waits
// again after it restarts and would otherwise never learn of the exit. ok is
// false if the container has no init process yet.
func (c *Container) WaitInit(ctx context.Context) (status int, exitedAt time.Time, ok bool, err error) {
	p := c.InitialProcess()
	if p == nil {
		return 0, time.Time{}, false, nil
	}
	if err := p.Wait(ctx); err != nil {
		return 0, time.Time{}, true, err
	}
	return p.ExitStatus(), p.ExitedAt(), true, nil
}

func (c *Container) StopActivator(ctx context.Context) {
	if c.activator != nil {
		c.activator.Stop(ctx)
	}
}

// MarkStopping waits for a wake or scale down in progress and prevents any
// further one. It must not be called with CheckpointRestore held.
func (c *Container) MarkStopping() {
	c.CheckpointRestore.Lock()
	defer c.CheckpointRestore.Unlock()
	c.stopping.Store(true)
}

// ClearStopping undoes MarkStopping after a kill which was not delivered.
func (c *Container) ClearStopping() {
	c.stopping.Store(false)
}

func (c *Container) Stop(ctx context.Context) {
	c.stopping.Store(true)
	c.cancelInit()
	c.CancelScaleDown()
	c.cancelDryRunPoll()
	status := c.Status()
	status.Phase = v1.ContainerPhase_STOPPING
	c.sendEvent(status)
	c.stopPeekPorts()
	c.StopActivator(ctx)
	c.cleanupImage(ctx)
	c.ReleaseLogFIFOs()
	_ = c.netNS.Close()
}

func (c *Container) ExitOK(ctx context.Context) {
	if c.drainTimer != nil {
		c.drainTimer.Stop()
		c.drainTimer = nil
	}
	c.Process().SetExited(0)
	c.InitialProcess().SetExited(0)
	c.Stop(ctx)
}

func (c *Container) cleanupImage(ctx context.Context) {
	// with migration, the shim might exit before the image data has been
	// transferred to the new node. The cleanup is the responsibility of the
	// node service.
	if c.cfg.AnyMigrationEnabled() {
		return
	}
	c.deleteImage(ctx)
}

func (c *Container) deleteImage(ctx context.Context) {
	if err := os.RemoveAll(nodev1.ImagePath(c.ID())); err != nil {
		if !os.IsNotExist(err) {
			log.G(ctx).Warnf("unable to cleanup image path: %s", err)
		}
	}
}

// deleteImageAsync moves the image out of the way and deletes it in the
// background. Removing hundreds of MB of page files takes a while and nothing
// has to wait for it: after the rename the next checkpoint can use the path
// right away. If the rename fails, it falls back to deleting in place.
func (c *Container) deleteImageAsync(ctx context.Context) {
	path := nodev1.ImagePath(c.ID())
	trash := fmt.Sprintf("%s.del-%d", path, time.Now().UnixNano())
	if err := os.Rename(path, trash); err != nil {
		if !os.IsNotExist(err) {
			c.deleteImage(ctx)
		}
		return
	}
	go func() {
		if err := os.RemoveAll(trash); err != nil {
			log.G(ctx).Warnf("unable to cleanup image path: %s", err)
		}
	}()
}

func (c *Container) Process() process.Process {
	return c.process
}

func (c *Container) RegisterPreRestore(f func() (HandleStartedFunc, func())) {
	c.preRestore = f
}

func (c *Container) RegisterPostRestore(f func(*runc.Container, HandleStartedFunc)) {
	c.postRestore = f
}

func (c *Container) EvacDrainStarted() bool {
	return c.evacDrainStarted.Load()
}

func (c *Container) activatorOpts(ctx context.Context) []reuse.Option {
	opts := []reuse.Option{
		reuse.RestoreHook(c.restoreHandler(c.context)),
		reuse.TrackerIgnoreLocalhost(c.cfg.TrackerIgnoreLocalhost),
	}
	if c.cfg.ProbeAddress != "" {
		addr, err := netip.ParseAddr(c.cfg.ProbeAddress)
		if err != nil {
			log.G(ctx).WithError(err).Warn("invalid probe address configured")
		} else {
			opts = append(opts, reuse.ProbeAddr(&addr))
		}
	}
	if c.cfg.ConnectTimeout > 0 {
		opts = append(opts, reuse.ConnectTimeout(c.cfg.ConnectTimeout))
	}
	return opts
}

func (c *Container) initActivator(ctx context.Context) error {
	c.cancelInit()

	if c.activator == nil && !c.cfg.ReuseportActivator {
		log.G(ctx).Info("using legacy activator")
		act, err := activator.NewServer(ctx, c.netNS, c.detectProbe(ctx), c.restoreHandler(c.context),
			activator.QuietRestore(c.cfg.QuietPorts, c.wakeHandler(c.context, true)))
		if err != nil {
			return err
		}
		c.activator = act
		// zero disables the timeout, the config defaults to 5s when unset
		c.activator.SetProxyTimeout(c.cfg.ProxyTimeout)
		if c.cfg.ConnectTimeout > 0 {
			c.activator.SetConnectTimeout(c.cfg.ConnectTimeout)
		}
	}

	if len(c.cfg.Ports) == 0 {
		log.G(ctx).Info("no ports defined in config, detecting listening ports")
		// if no ports are specified in the config, we try to find all listening ports
		ports, err := listeningPortsDeep(c.initialProcess.Pid())
		if err != nil || len(ports) == 0 {
			// our initialProcess might not even be running yet, so finding the listening
			// ports might fail in various ways. We schedule a retry.
			retryIn := c.initRetry()
			log.G(ctx).Infof("no ports detected, retrying init in %s", retryIn)
			c.retryInitIn(retryIn)
			return nil
		}

		c.cfg.Ports = ports
	}

	log.G(ctx).Infof("starting activator with ports: %v", c.cfg.Ports)
	if err := c.startActivator(ctx, c.cfg.Ports...); err != nil {
		if errors.Is(err, activator.ErrMapNotFound) || errors.Is(err, activator.ErrExpectedListeningSockets) {
			log.G(ctx).Warn(err)
			c.retryInitIn(c.initRetry())
			return nil
		}
		log.G(ctx).WithError(err).Error("failed to start activator")
		return err
	}
	return nil
}

// initRetry returns the duration in which the next init should be retried. It
// backs off exponentially with an initial wait of 100 milliseconds.
func (c *Container) initRetry() time.Duration {
	const initial, max = time.Millisecond * 10, time.Minute * 5
	c.initBackoff = min(max, c.initBackoff*2)

	if c.initBackoff == 0 {
		c.initBackoff = initial
	}

	return c.initBackoff
}

func (c *Container) retryInitIn(in time.Duration) {
	log.G(c.context).Infof("scheduling init in %s", in)
	timer := time.AfterFunc(in, func() {
		if err := c.initActivator(c.context); err != nil {
			log.G(c.context).Warnf("error initializing activator: %s", err)
		}
	})
	c.initTimer = timer
}

func (c *Container) cancelInit() {
	if c.initTimer == nil {
		return
	}
	c.initTimer.Stop()
}

// getListeners prepares the activator listeners from a migrated snapshot. If
// this container has been migrated it will call [nodev1.NetinfoBinary] to
// extract/write the listeners from the criu checkpoint since that's the most
// accurate representation.
func (c *Container) getListeners(ports ...uint16) activator.Listeners {
	if c.cfg.DisableCheckpointing {
		return emptyListeners(ports...)
	}

	if c.SkipStart() {
		out, err := execCombinedOutput(exec.Command(nodev1.NetinfoBinary, "-id", c.ID()))
		if err != nil {
			log.G(c.context).WithError(err).Errorf("calling %s: %s", nodev1.NetinfoBinary, out)
		}
	}

	lns, err := c.loadListeners(ports...)
	if err == nil {
		return c.withMissingPorts(lns, ports...)
	}

	return emptyListeners(ports...)
}

// withMissingPorts adds a fallback listener for each port nothing listened on at
// checkpoint. Without one its traffic is never tracked and the container could
// scale down while serving on it. The reuseport activator needs the app to
// listen on every port it was given, so it only gets what is there.
func (c *Container) withMissingPorts(lns activator.Listeners, ports ...uint16) activator.Listeners {
	if _, ok := c.activator.(*reuse.Activator); ok {
		return lns
	}
	have := lns.Ports()
	for _, port := range ports {
		if !slices.Contains(have, port) {
			lns = append(lns, emptyListeners(port)...)
		}
	}
	return lns
}

func emptyListeners(ports ...uint16) activator.Listeners {
	listeners := activator.Listeners{}
	for _, port := range ports {
		// fallback to just a dual-stack listener for each port. If !skipStart,
		// the listeners will anyways be detected from the app so this is more
		// of a last resort if we skipStart and the listeners from the
		// checkpoint are empty or failed to extract.
		listeners = append(
			listeners,
			activator.Listener{Port: port, Network: activator.NetworkTCPAny},
		)
	}
	return listeners
}

// startActivator starts the activator
func (c *Container) startActivator(ctx context.Context, ports ...uint16) error {
	if c.activator.Started() {
		return nil
	}
	if err := c.activator.AttachExec(execCombinedOutput); err != nil {
		log.G(ctx).WithError(err).Error("failed to attach activator")
		return err
	}

	if err := c.activator.Start(c.context, c.Pid(), c.getListeners(ports...), c.SkipStart()); err != nil {
		if errors.Is(err, activator.ErrMapNotFound) {
			return err
		}

		return err
	}
	log.G(ctx).Printf("activator started")
	return nil
}

// quietAwake is how long a quiet wake lasts, enough to answer a status request.
const quietAwake = 5 * time.Second

func (c *Container) restoreHandler(ctx context.Context) activator.RestoreHook {
	return c.wakeHandler(ctx, false)
}

func (c *Container) wakeHandler(ctx context.Context, quiet bool) activator.RestoreHook {
	return func() (int, error) {
		_, _, err := c.restoreAs(ctx, quiet)
		if err != nil {
			if errors.Is(err, ErrAlreadyRestored) {
				log.G(ctx).Info("container is already restored, ignoring request")
				return c.Pid(), nil
			}
			if errors.Is(err, ErrNoCapacity) {
				log.G(ctx).Info("no capacity to restore, requests are being forwarded")
				return 0, nil
			}
			if errors.Is(err, ErrNotAttempted) {
				log.G(ctx).WithError(err).Info("not restoring")
				return 0, err
			}
			// restore failed unrecoverably, so we set the process to exited and
			// let the runtime recreate it.
			c.Process().SetExited(1)
			c.InitialProcess().SetExited(1)
			log.G(ctx).Errorf("error restoring container, exiting process: %s", err)
			return 0, err
		}
		if !quiet {
			c.ScheduleScaleDown()
			return c.Pid(), nil
		}
		// a client may have promoted the wake already, keep its timer then
		c.CheckpointRestore.Lock()
		defer c.CheckpointRestore.Unlock()
		if c.quiet.Load() {
			c.scheduleScaleDownIn(min(quietAwake, c.cfg.ScaleDownDuration))
		}
		return c.Pid(), nil
	}
}

// lastActivity returns a [time.Time] of the last recorded network activity on
// any port of the container.
func (c *Container) lastActivity() (time.Time, error) {
	if c.activator == nil {
		return time.Time{}, activator.NoActivityRecordedErr{}
	}
	act := []time.Time{}
	for _, port := range c.cfg.Ports {
		if slices.Contains(c.cfg.QuietPorts, port) {
			continue
		}
		last, err := c.activator.LastActivity(port)
		if err != nil {
			if errors.Is(err, activator.NoActivityRecordedErr{}) {
				continue
			}
			return time.Time{}, err
		}
		act = append(act, last)
	}
	if len(act) == 0 {
		return time.Time{}, activator.NoActivityRecordedErr{}
	}
	slices.SortFunc(act, func(a, b time.Time) int { return a.Compare(b) })
	return act[len(act)-1], nil
}

func (c *Container) GetMetrics() *v1.ContainerMetrics {
	m := proto.Clone(c.metrics)
	c.clearMetrics()
	return m.(*v1.ContainerMetrics)
}

func (c *Container) clearMetrics() {
	c.metrics.LastCheckpoint = nil
	c.metrics.LastRestore = nil
	c.metrics.LastCheckpointDuration = nil
	c.metrics.LastRestoreDuration = nil
	c.metrics.CheckpointErrors = 0
	c.metrics.RestoreErrors = 0
	c.metrics.DryRunScaleDowns = 0
	c.metrics.DryRunRestores = 0
}

// maxCheckpointFailures is how many scale downs in a row may fail before
// checkpointing is turned off for the container.
const maxCheckpointFailures = 3

// disableCheckpointing turns checkpointing off after a failure. Unlike the
// annotation it survives config reloads.
func (c *Container) disableCheckpointing() {
	c.checkpointFallback.Store(true)
	c.cfg.DisableCheckpointing = true
}

// execCombinedOutput is like [exec.Cmd.CombinedOutput] but registers the
// process with the shim reaper. The shim reaps all children on SIGCHLD, so a
// plain cmd.Wait races with it and can fail with "waitid: no child processes",
// losing the exit status. Only call this from within the shim process, as it
// blocks until the reaper reports the exit.
func execCombinedOutput(cmd *exec.Cmd) ([]byte, error) {
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	ec, err := reaper.Default.Start(cmd)
	if err != nil {
		return nil, err
	}
	status, err := reaper.Default.Wait(cmd, ec)
	if err != nil {
		return out.Bytes(), err
	}
	if status != 0 {
		return out.Bytes(), fmt.Errorf("exit status %d", status)
	}
	return out.Bytes(), nil
}
