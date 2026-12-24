package shim

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/containerd/log"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

const ipcRmid = 0

// podIPCNamespacePath returns the path of the IPC namespace the container
// joins, or an empty string if it gets its own one.
func podIPCNamespacePath(spec *specs.Spec) string {
	if spec == nil || spec.Linux == nil {
		return ""
	}
	for _, n := range spec.Linux.Namespaces {
		if n.Type == specs.IPCNamespace {
			return n.Path
		}
	}
	return ""
}

// orphanedShmIDs returns the ids of the SysV shared memory segments in the
// format of /proc/sysvipc/shm that no process is attached to.
func orphanedShmIDs(r io.Reader) []int {
	var ids []int
	sc := bufio.NewScanner(r)
	cols := map[string]int{}
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(cols) == 0 {
			for i, name := range f {
				cols[name] = i
			}
			continue
		}
		idIdx, ok1 := cols["shmid"]
		nIdx, ok2 := cols["nattch"]
		if !ok1 || !ok2 || len(f) <= idIdx || len(f) <= nIdx {
			continue
		}
		id, err1 := strconv.Atoi(f[idIdx])
		n, err2 := strconv.Atoi(f[nIdx])
		if err1 != nil || err2 != nil || n != 0 {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

// removeStaleSysVShm removes SysV shared memory segments nobody is attached to
// from the IPC namespace at nsPath. A container that shares the IPC namespace
// of its pod leaves the segments it created behind when it is checkpointed and
// stopped (Postgres creates one). CRIU recreates them on restore and fails
// with "File exists" if they are still there.
func removeStaleSysVShm(ctx context.Context, nsPath string) (int, error) {
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		// the thread is changed to another namespace, so it must never be
		// reused for other goroutines: no UnlockOSThread makes the runtime
		// discard it when this goroutine returns.
		runtime.LockOSThread()
		fd, err := unix.Open(nsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			ch <- result{err: fmt.Errorf("opening ipc namespace: %w", err)}
			return
		}
		defer func() { _ = unix.Close(fd) }()
		if err := unix.Setns(fd, unix.CLONE_NEWIPC); err != nil {
			ch <- result{err: fmt.Errorf("entering ipc namespace: %w", err)}
			return
		}
		f, err := os.Open("/proc/sysvipc/shm")
		if err != nil {
			ch <- result{err: err}
			return
		}
		defer func() { _ = f.Close() }()
		removed := 0
		for _, id := range orphanedShmIDs(f) {
			if _, _, errno := unix.Syscall(unix.SYS_SHMCTL, uintptr(id), ipcRmid, 0); errno != 0 {
				log.G(ctx).Warnf("removing sysv shm segment %d: %v", id, errno)
				continue
			}
			removed++
		}
		ch <- result{n: removed}
	}()
	r := <-ch
	return r.n, r.err
}
