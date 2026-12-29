package shim

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/log"
)

// cpuLimit is the CPU limit file of one cgroup. On cgroup v2 this is cpu.max
// ("<quota|max> <period>"), on cgroup v1 cpu.cfs_quota_us ("<quota>", -1 for
// no limit).
type cpuLimit struct {
	dir string
	v2  bool
}

// cpuLimitOf finds the cgroup the process pid lives in. It looks at cgroup v2
// first and falls back to the cgroup v1 cpu controller.
func (l cgroupLimiter) cpuLimitOf(pid int) (cpuLimit, error) {
	if dir, err := l.cgroupDir(pid); err == nil {
		return cpuLimit{dir: dir, v2: true}, nil
	} else if !errors.Is(err, errNotCgroupV2) {
		return cpuLimit{}, err
	}
	f, err := os.Open(filepath.Join(l.proc, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return cpuLimit{}, err
	}
	//nolint:errcheck
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// format: <id>:<comma separated controllers>:<path>
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		for ctrl := range strings.SplitSeq(parts[1], ",") {
			if ctrl != "cpu" {
				continue
			}
			rel := filepath.Clean("/" + parts[2])
			dir := filepath.Join(l.sysfs, parts[1], rel)
			if _, err := os.Stat(dir); err != nil {
				dir = filepath.Join(l.sysfs, "cpu", rel)
			}
			return cpuLimit{dir: dir}, nil
		}
	}
	if err := sc.Err(); err != nil {
		return cpuLimit{}, err
	}
	return cpuLimit{}, errors.New("no cpu cgroup found")
}

func (c cpuLimit) file() string {
	if c.v2 {
		return filepath.Join(c.dir, "cpu.max")
	}
	return filepath.Join(c.dir, "cpu.cfs_quota_us")
}

// parent is the cgroup above c, for a pod that is the cgroup of the pod.
func (c cpuLimit) parent() cpuLimit {
	return cpuLimit{dir: filepath.Dir(c.dir), v2: c.v2}
}

// read returns the raw content of the limit file.
func (c cpuLimit) read() (string, error) {
	b, err := os.ReadFile(c.file())
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (c cpuLimit) write(raw string) error {
	return os.WriteFile(c.file(), []byte(raw), 0)
}

// withQuota returns the raw file content for the given quota, based on the raw
// content that is currently in the file. A negative quota means no limit.
func (c cpuLimit) withQuota(current string, quota int64) string {
	if !c.v2 {
		return strconv.FormatInt(quota, 10)
	}
	period := "100000"
	if f := strings.Fields(current); len(f) == 2 {
		period = f[1]
	}
	if quota < 0 {
		return "max " + period
	}
	return fmt.Sprintf("%d %s", quota, period)
}

// limited tells if the raw file content has a limit set.
func (c cpuLimit) limited(raw string) bool {
	if c.v2 {
		f := strings.Fields(raw)
		return len(f) > 0 && f[0] != "max"
	}
	q, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && q > 0
}

// weight is the CPU weight file of the cgroup, with the value of a request of
// one CPU: cpu.weight on cgroup v2 and cpu.shares on cgroup v1.
func (c cpuLimit) weight() (string, int) {
	if c.v2 {
		return filepath.Join(c.dir, "cpu.weight"), 39
	}
	return filepath.Join(c.dir, "cpu.shares"), 1024
}

// raiseWeight gives the cgroup at least the weight of one CPU and returns what
// it had before, or "" if it was not raised.
func (c cpuLimit) raiseWeight() (string, error) {
	file, floor := c.weight()
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	old := strings.TrimSpace(string(b))
	if n, err := strconv.Atoi(old); err != nil || n >= floor {
		return "", err
	}
	return old, os.WriteFile(file, []byte(strconv.Itoa(floor)), 0)
}

// resetWeight puts old back, unless someone else has set a weight since.
func (c cpuLimit) resetWeight(old string) error {
	file, floor := c.weight()
	b, err := os.ReadFile(file)
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(floor) {
		return err
	}
	return os.WriteFile(file, []byte(old), 0)
}

// setBundleCPUQuota sets linux.resources.cpu.quota in the config.json of the
// bundle and returns the original file content. The document is edited
// generically so no field of it is lost.
func setBundleCPUQuota(bundle string, quota int64) ([]byte, error) {
	path := filepath.Join(bundle, "config.json")
	orig, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(orig))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	var cpu map[string]any
	if linux, ok := doc["linux"].(map[string]any); ok {
		if res, ok := linux["resources"].(map[string]any); ok {
			cpu, _ = res["cpu"].(map[string]any)
		}
	}
	if cpu == nil {
		return nil, errors.New("config.json has no cpu resources")
	}
	cpu["quota"] = quota
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(path, out); err != nil {
		return nil, err
	}
	return orig, nil
}

// cpuBoost lifts the CPU limit of a container while it is restored and for a
// short time after. A restore reads the snapshot and rebuilds the process and
// the application then handles the request that woke it, which is bursty work
// that a small CPU limit stretches a lot. The pod also gets the CPU weight of
// one CPU, as a scaled down pod has the lowest one and on a busy node its
// restore would wait for everyone else. All is put back by finish().
type cpuBoost struct {
	log      *log.Entry
	limiter  cgroupLimiter
	bundle   string
	origConf []byte
	quota    int64
	pod      cpuLimit
	podRaw   string
	podSet   bool
	// podWeight is the weight of the pod from before, "" if not raised.
	podWeight string

	mu       sync.Mutex
	pid      int
	timer    *time.Timer
	confDone bool
	finished bool
}

// startCPUBoost lifts the limits. quota is the CPU quota of the container in
// the spec, boost is skipped when it has none. podOf is the CPU cgroup the
// container lived in before, or the zero value if not known.
func startCPUBoost(entry *log.Entry, limiter cgroupLimiter, bundle string, quota int64, podOf cpuLimit) *cpuBoost {
	if quota <= 0 {
		return nil
	}
	b := &cpuBoost{log: entry, limiter: limiter, bundle: bundle, quota: quota}
	orig, err := setBundleCPUQuota(bundle, -1)
	if err != nil {
		entry.WithError(err).Warn("restore cpu boost skipped, unable to edit config.json")
		return nil
	}
	b.origConf = orig
	if podOf.dir != "" {
		pod := podOf.parent()
		raw, err := pod.read()
		if err == nil && pod.limited(raw) {
			if err := pod.write(pod.withQuota(raw, -1)); err != nil {
				entry.WithError(err).Warn("unable to lift the CPU limit of the pod cgroup")
			} else {
				b.pod, b.podRaw, b.podSet = pod, raw, true
			}
		}
		b.pod = pod
		if b.podWeight, err = pod.raiseWeight(); err != nil {
			entry.WithError(err).Warn("unable to raise the CPU weight of the pod cgroup")
		}
	}
	entry.Infof("restore cpu boost on: container quota lifted, pod quota lifted %t", b.podSet)
	return b
}

// restoreConfig puts config.json back. It has to happen as soon as runc is
// done with it.
func (b *cpuBoost) restoreConfig() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.confDone {
		return
	}
	b.confDone = true
	if err := writeFileAtomic(filepath.Join(b.bundle, "config.json"), b.origConf); err != nil {
		b.log.WithError(err).Error("unable to put config.json back after the CPU boost")
	}
}

// settle is called when the restore is done. The limits stay lifted for
// window, then finish() puts them back. pid is the restored process.
func (b *cpuBoost) settle(pid int, window time.Duration) {
	if b == nil {
		return
	}
	b.restoreConfig()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return
	}
	b.pid = pid
	if window <= 0 || pid <= 0 {
		go b.finish()
		return
	}
	b.timer = time.AfterFunc(window, b.finish)
}

// abort puts everything back after a failed restore.
func (b *cpuBoost) abort() {
	if b == nil {
		return
	}
	b.restoreConfig()
	b.finish()
}

// keepWeight leaves the CPU weight of the pod as it is when the boost ends.
func (b *cpuBoost) keepWeight() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.podWeight = ""
}

// finish puts the pod and container limits back. It is safe to call more than
// once.
func (b *cpuBoost) finish() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.finished {
		return
	}
	b.finished = true
	if b.timer != nil {
		b.timer.Stop()
	}
	// a limit which is back already was set by someone else, such as the
	// kubelet resizing the pod, and is newer than the one from before
	if current, err := b.pod.read(); b.podSet && (err != nil || !b.pod.limited(current)) {
		if err := b.pod.write(b.podRaw); err != nil {
			b.log.WithError(err).Error("unable to put the pod CPU limit back")
		}
	}
	if b.podWeight != "" {
		if err := b.pod.resetWeight(b.podWeight); err != nil {
			b.log.WithError(err).Debug("unable to put the pod CPU weight back")
		}
	}
	if b.pid <= 0 {
		return
	}
	// runc created the container cgroup from the edited config.json, so it
	// has no limit yet. The process may be gone again if it scaled down in
	// the meantime, then there is nothing to put back.
	ctr, err := b.limiter.cpuLimitOf(b.pid)
	if err != nil {
		b.log.WithError(err).Debug("restored cgroup is gone, no CPU limit to put back")
		return
	}
	raw, err := ctr.read()
	if err != nil {
		b.log.WithError(err).Debug("restored cgroup is gone, no CPU limit to put back")
		return
	}
	if err := ctr.write(ctr.withQuota(raw, b.quota)); err != nil {
		b.log.WithError(err).Error("unable to put the container CPU limit back")
	}
}
