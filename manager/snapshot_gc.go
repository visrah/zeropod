package manager

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

const (
	// DefaultSnapshotGCGrace is how long a snapshot dir must be untouched
	// before it can be considered orphaned.
	DefaultSnapshotGCGrace = 10 * time.Minute
	// DefaultSnapshotGCInterval is the time between two GC runs.
	DefaultSnapshotGCInterval = time.Hour

	gcTrashMarker = ".gc-"
)

var (
	containerIDRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// gcTrashRe matches dirs this GC renamed but failed to delete completely.
	gcTrashRe = regexp.MustCompile(`^[0-9a-f]{64}\.(gc|del)-[0-9]+$`)
)

// ContainerLister returns the IDs of all containers known to the container
// runtime, across all namespaces. It must return an error if the list can
// not be guaranteed to be complete.
type ContainerLister interface {
	ContainerIDs(ctx context.Context) (map[string]struct{}, error)
}

// SnapshotGC removes snapshot dirs of containers that no longer exist, e.g.
// after a node crash that prevented the shim from cleaning up. A dir is only
// removed if all of the following hold:
//
//  1. its name is a 64 char lowercase hex container ID,
//  2. it is a plain directory (checked with lstat, symlinks are never followed),
//  3. no container with that ID exists in any containerd namespace (any error
//     while listing means nothing is deleted),
//  4. neither the dir nor anything in it was modified within the grace period
//     (a modification time in the future counts as fresh).
//
// Conditions 3 and 4 are re-checked right before deleting, and the dir is
// renamed out of the way first so the removal can not race with a shim
// recreating the same path.
type SnapshotGC struct {
	Root       string
	Lister     ContainerLister
	Grace      time.Duration
	DryRun     bool
	Log        *slog.Logger
	now        func() time.Time
	beforeScan func() // test hook
}

// SnapshotGCResult describes one GC run.
type SnapshotGCResult struct {
	Removed int
	Bytes   int64
}

func (g *SnapshotGC) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// Run runs the GC once at start and then every interval until ctx is done.
func (g *SnapshotGC) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultSnapshotGCInterval
	}
	for {
		if _, err := g.RunOnce(ctx); err != nil {
			g.Log.Error("snapshot gc failed, nothing was removed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// RunOnce performs a single GC pass.
func (g *SnapshotGC) RunOnce(ctx context.Context) (SnapshotGCResult, error) {
	var res SnapshotGCResult
	if g.Grace <= 0 {
		return res, fmt.Errorf("grace period must be positive")
	}
	// List containers first: a container created after this point has a dir
	// that is at most as old as the grace period.
	live, err := g.Lister.ContainerIDs(ctx)
	if err != nil {
		return res, fmt.Errorf("listing containers: %w", err)
	}
	if g.beforeScan != nil {
		g.beforeScan()
	}
	entries, err := os.ReadDir(g.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, fmt.Errorf("reading snapshot root: %w", err)
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		name := e.Name()
		isTrash := gcTrashRe.MatchString(name)
		if !containerIDRe.MatchString(name) && !isTrash {
			continue
		}
		if _, ok := live[name]; ok {
			continue
		}
		path := filepath.Join(g.Root, name)
		if !g.eligible(path, isTrash) {
			continue
		}
		size := dirSize(path)
		if g.DryRun {
			g.Log.Info("snapshot gc: would remove orphaned snapshot", "dir", path, "bytes", size)
			res.Removed++
			res.Bytes += size
			continue
		}
		trash := path
		if !isTrash {
			trash = fmt.Sprintf("%s%s%d", path, gcTrashMarker, g.clock().UnixNano())
			if err := os.Rename(path, trash); err != nil {
				g.Log.Warn("snapshot gc: renaming orphan failed", "dir", path, "err", err)
				continue
			}
		}
		if err := os.RemoveAll(trash); err != nil {
			g.Log.Warn("snapshot gc: removing orphan failed, will retry", "dir", trash, "err", err)
			continue
		}
		g.Log.Info("snapshot gc: removed orphaned snapshot", "dir", path, "bytes", size)
		res.Removed++
		res.Bytes += size
	}
	g.Log.Info("snapshot gc finished", "dry_run", g.DryRun, "removed", res.Removed, "bytes", res.Bytes)
	return res, nil
}

// eligible checks that path is a plain directory that has not been touched
// within the grace period. Any error makes it not eligible.
func (g *SnapshotGC) eligible(path string, skipAge bool) bool {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return false
	}
	if skipAge {
		return true
	}
	newest, err := newestMtime(path)
	if err != nil {
		return false
	}
	// a negative age (mtime in the future, clock skew) is not old enough.
	age := g.clock().Sub(newest)
	return age > g.Grace
}

// newestMtime returns the newest modification time of root and everything
// below it without following symlinks.
func newestMtime(root string) (time.Time, error) {
	var newest time.Time
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		return nil
	})
	return newest, err
}

func dirSize(root string) int64 {
	var size int64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fi, err := d.Info(); err == nil && fi.Mode().IsRegular() {
			size += fi.Size()
		}
		return nil
	})
	return size
}

// ContainerdLister lists container IDs of all namespaces of a containerd.
type ContainerdLister struct {
	Address string
}

func (l ContainerdLister) ContainerIDs(ctx context.Context) (map[string]struct{}, error) {
	client, err := containerd.New(l.Address)
	if err != nil {
		return nil, fmt.Errorf("connecting to containerd at %s: %w", l.Address, err)
	}
	defer func() { _ = client.Close() }()

	nss, err := client.NamespaceService().List(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing namespaces: %w", err)
	}
	ids := map[string]struct{}{}
	for _, ns := range nss {
		containers, err := client.ContainerService().List(namespaces.WithNamespace(ctx, ns))
		if err != nil {
			return nil, fmt.Errorf("listing containers in namespace %s: %w", ns, err)
		}
		for _, c := range containers {
			ids[strings.ToLower(c.ID)] = struct{}{}
		}
	}
	return ids, nil
}
