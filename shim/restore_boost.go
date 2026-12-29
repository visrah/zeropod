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

// weight is the CPU weight file of the cgroup and the value of a boost,
// cpu.weight on cgroup v2 and cpu.shares on cgroup v1. The value is just under
// that of a request of one CPU (39 and 1024), so that a resize done during a
// boost is not mistaken for the boost and put back.
func (c cpuLimit) weight() (string, int) {
	if c.v2 {
		return filepath.Join(c.dir, "cpu.weight"), 38
	}
	return filepath.Join(c.dir, "cpu.shares"), 1023
}

// raiseWeight gives the cgroup at least the weight of a boost and returns what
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

// podBoosts counts the boosts holding up the weight of a pod cgroup, as the
// containers of a pod share it and can be restored at the same time.
var podBoosts = struct {
	sync.Mutex
	m map[string]*podBoost
}{m: map[string]*podBoost{}}

type podBoost struct {
	n   int
	old string
}

// holdWeight raises the weight of the cgroup until releaseWeight is called, and
// tells if there is something to release.
func (c cpuLimit) holdWeight() (bool, error) {
	podBoosts.Lock()
	defer podBoosts.Unlock()
	if p := podBoosts.m[c.dir]; p != nil {
		p.n++
		// a resize may have lowered it since the first boost raised it
		_, err := c.raiseWeight()
		return true, err
	}
	old, err := c.raiseWeight()
	if err != nil || old == "" {
		return false, err
	}
	podBoosts.m[c.dir] = &podBoost{n: 1, old: old}
	return true, nil
}

// releaseWeight puts the weight back when the last holder lets go.
func (c cpuLimit) releaseWeight() error {
	podBoosts.Lock()
	defer podBoosts.Unlock()
	p := podBoosts.m[c.dir]
	if p == nil {
		return nil
	}
	if p.n--; p.n > 0 {
		return nil
	}
	delete(podBoosts.m, c.dir)
	return c.resetWeight(p.old)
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
// about one CPU, as a scaled down pod has the lowest one and on a busy node its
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
	// podHeld tells that this boost holds up the weight of the pod.
	podHeld bool

	mu       sync.Mutex
	pid      int
	timer    *time.Timer
	confDone bool
	finished bool
}

// startCPUBoost lifts the limits. quota is the CPU quota of the container in
// the spec, zero or less if it has none, then only the weight of the pod is
// raised. podOf is the CPU cgroup the container lived in before, or the zero
// value if not known. It returns nil if there is nothing to boost.
func startCPUBoost(entry *log.Entry, limiter cgroupLimiter, bundle string, quota int64, podOf cpuLimit) *cpuBoost {
	b := &cpuBoost{log: entry, limiter: limiter, bundle: bundle, quota: quota, confDone: true}
	if quota > 0 {
		orig, err := setBundleCPUQuota(bundle, -1)
		if err != nil {
			entry.WithError(err).Warn("restore cpu boost of the quota skipped, unable to edit config.json")
			b.quota = 0
		} else {
			b.origConf, b.confDone = orig, false
		}
	}
	if podOf.dir != "" {
		b.pod = podOf.parent()
		if b.quota > 0 {
			raw, err := b.pod.read()
			if err == nil && b.pod.limited(raw) {
				if err := b.pod.write(b.pod.withQuota(raw, -1)); err != nil {
					entry.WithError(err).Warn("unable to lift the CPU limit of the pod cgroup")
				} else {
					b.podRaw, b.podSet = raw, true
				}
			}
		}
		var err error
		if b.podHeld, err = b.pod.holdWeight(); err != nil {
			entry.WithError(err).Warn("unable to raise the CPU weight of the pod cgroup")
		}
	}
	if b.quota <= 0 && !b.podHeld {
		return nil
	}
	entry.Infof("restore cpu boost on: container quota lifted %t, pod quota lifted %t, pod weight raised %t",
		b.quota > 0, b.podSet, b.podHeld)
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
	if b.podHeld {
		if err := b.pod.releaseWeight(); err != nil {
			b.log.WithError(err).Debug("unable to put the pod CPU weight back")
		}
	}
	if b.pid <= 0 || b.quota <= 0 {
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
