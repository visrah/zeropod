package shim

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/containerd/log"
	"github.com/laravel/zeropod/activator"
)

// squeezePollInterval is how often the activity of a squeezed container is
// checked. It adds to the time it takes to give the resources back, so it is
// much shorter than the dry-run interval. Reading the tracker is a map lookup.
const squeezePollInterval = 25 * time.Millisecond

type squeezeState struct {
	mu     sync.Mutex
	limits *squeezedLimits
	since  time.Time
	timer  *time.Timer
}

// squeezeScaleDown keeps the process running but limits its cgroup. The
// limits are lifted again once there is new activity (see squeezeCheck).
func (c *Container) squeezeScaleDown(ctx context.Context) error {
	c.squeeze.mu.Lock()
	defer c.squeeze.mu.Unlock()
	if c.squeeze.limits != nil {
		return nil
	}
	if n := c.inFlightExecs(); n > 0 {
		log.G(ctx).Infof("not squeezing, %d exec(s) in flight", n)
		return nil
	}
	limits, err := newCgroupLimiter().squeeze(c.Pid(), c.cfg.SqueezeCPU, c.cfg.SqueezeMemoryHigh)
	if err != nil {
		// not squeezing must never take the container down, so we just
		// try again after the next scale down duration.
		log.G(ctx).WithError(err).Warn("squeeze: unable to limit cgroup")
		c.ScheduleScaleDown()
		return nil
	}
	c.squeeze.limits = limits
	c.squeeze.since = time.Now()
	log.G(ctx).Infof("squeeze: limited %s (cpu.max=%q memory.high=%d) after %s of inactivity",
		limits.dir, c.cfg.SqueezeCPU, c.cfg.SqueezeMemoryHigh, c.cfg.ScaleDownDuration)
	c.scheduleSqueezeCheckLocked()
	return nil
}

func (c *Container) scheduleSqueezeCheckLocked() {
	if c.squeeze.timer == nil {
		c.squeeze.timer = time.AfterFunc(squeezePollInterval, c.squeezeCheck)
		return
	}
	c.squeeze.timer.Reset(squeezePollInterval)
}

func (c *Container) squeezeCheck() {
	c.squeeze.mu.Lock()
	if c.squeeze.limits == nil {
		c.squeeze.mu.Unlock()
		return
	}
	last, err := c.lastActivity()
	if err != nil && !errors.Is(err, activator.NoActivityRecordedErr{}) {
		log.G(c.context).Warnf("squeeze: unable to get last TCP activity: %s", err)
	}
	if err == nil && last.After(c.squeeze.since) {
		c.squeezeLiftLocked(c.context, fmt.Sprintf("last activity %s ago", time.Since(last)), true)
		c.squeeze.mu.Unlock()
		return
	}
	if after := c.cfg.SqueezeStopAfter; after > 0 && time.Since(c.squeeze.since) >= after {
		c.squeezeLiftLocked(c.context, fmt.Sprintf("idle for %s, scaling down", after), false)
		c.squeeze.mu.Unlock()
		c.scaleDownAfterSqueeze()
		return
	}
	c.scheduleSqueezeCheckLocked()
	c.squeeze.mu.Unlock()
}

// scaleDownAfterSqueeze does the real scale down (checkpoint or stop) once a
// container has been squeezed for long enough.
func (c *Container) scaleDownAfterSqueeze() {
	c.squeezeStop.Store(true)
	defer c.squeezeStop.Store(false)
	if err := c.scaleDown(c.context); err != nil {
		log.G(c.context).Errorf("squeeze: scale down failed: %s", err)
		c.ScheduleScaleDown()
	}
}

// SqueezeExec gives the resources back when an exec comes in, as there is no
// connection to detect it on. Like for dry-run, rescheduling the scale down is
// left to the caller once all execs are done.
func (c *Container) SqueezeExec(ctx context.Context) {
	c.squeeze.mu.Lock()
	defer c.squeeze.mu.Unlock()
	if c.squeeze.limits == nil {
		return
	}
	c.squeezeLiftLocked(ctx, "got exec", false)
}

// squeezeLiftLocked puts the original limits back. If reschedule is true the
// regular scale down timer is started again.
func (c *Container) squeezeLiftLocked(ctx context.Context, reason string, reschedule bool) {
	limits := c.squeeze.limits
	c.squeeze.limits = nil
	if c.squeeze.timer != nil {
		c.squeeze.timer.Stop()
	}
	before := time.Now()
	if err := newCgroupLimiter().lift(limits); err != nil {
		log.G(ctx).WithError(err).Error("squeeze: unable to restore cgroup limits")
	}
	log.G(ctx).Infof("squeeze: lifted limits in %s, %s", time.Since(before), reason)
	if reschedule {
		c.ScheduleScaleDown()
	}
}

// cancelSqueeze stops the poller and restores the limits. Must be called on
// container shutdown.
func (c *Container) cancelSqueeze() {
	c.squeeze.mu.Lock()
	defer c.squeeze.mu.Unlock()
	if c.squeeze.limits != nil {
		c.squeezeLiftLocked(c.context, "shutting down", false)
	}
	if c.squeeze.timer != nil {
		c.squeeze.timer.Stop()
	}
}
