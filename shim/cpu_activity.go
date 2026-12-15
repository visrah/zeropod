package shim

import (
	"sync"
	"time"

	"github.com/containerd/log"
)

// cpuSample is the CPU usage of the container at a point in time.
type cpuSample struct {
	mu   sync.Mutex
	usec uint64
	at   time.Time
	// warned is set once reading the usage failed, to log it only once.
	warned bool
}

// sampleCPU records the current CPU usage as the start of the window the next
// cpuBusy call looks at. It is a no-op if the CPU activity check is not
// configured.
func (c *Container) sampleCPU() {
	if c.cfg == nil || c.cfg.CPUActivityThreshold <= 0 {
		return
	}
	usec, err := newCgroupLimiter().cpuUsageUsec(c.Pid())
	c.cpuSample.mu.Lock()
	defer c.cpuSample.mu.Unlock()
	if err != nil {
		c.cpuSample.at = time.Time{}
		return
	}
	c.cpuSample.usec, c.cpuSample.at = usec, time.Now()
}

// cpuBusy reports whether the container used more CPU than the configured
// threshold since the last sample, and takes a new sample. TCP activity is the
// only signal for scale down otherwise, which misses background work like
// vacuuming, merges or long running queries. If there is no previous sample
// or the usage can't be read, it returns false so scale down is not blocked.
func (c *Container) cpuBusy() (bool, float64) {
	threshold := c.cfg.CPUActivityThreshold
	if threshold <= 0 {
		return false, 0
	}
	usec, err := newCgroupLimiter().cpuUsageUsec(c.Pid())
	now := time.Now()
	c.cpuSample.mu.Lock()
	defer c.cpuSample.mu.Unlock()
	prevUsec, prevAt := c.cpuSample.usec, c.cpuSample.at
	if err != nil {
		if !c.cpuSample.warned {
			c.cpuSample.warned = true
			log.G(c.context).WithError(err).Warn("unable to read CPU usage, cpu-activity-threshold has no effect (cgroup v2 is required)")
		}
		c.cpuSample.at = time.Time{}
		return false, 0
	}
	c.cpuSample.usec, c.cpuSample.at = usec, now
	if prevAt.IsZero() || usec < prevUsec {
		return false, 0
	}
	return cpuPercent(prevUsec, usec, now.Sub(prevAt)) >= threshold, cpuPercent(prevUsec, usec, now.Sub(prevAt))
}

// cpuPercent returns the average CPU usage in percent of one CPU.
func cpuPercent(prevUsec, usec uint64, window time.Duration) float64 {
	if window <= 0 {
		return 0
	}
	return float64(usec-prevUsec) / float64(window.Microseconds()) * 100
}
