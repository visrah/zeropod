package manager

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeLister struct {
	ids map[string]struct{}
	err error
}

func (f fakeLister) ContainerIDs(context.Context) (map[string]struct{}, error) {
	return f.ids, f.err
}

func gcID(c string) string { return strings.Repeat(c, 64) }

func mkSnapshot(t *testing.T, root, name string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "snapshot"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "snapshot", "pages-1.img"), []byte("0123456789"), 0o600))
	old := time.Now().Add(-age)
	for _, p := range []string{filepath.Join(dir, "snapshot", "pages-1.img"), filepath.Join(dir, "snapshot"), dir} {
		require.NoError(t, os.Chtimes(p, old, old))
	}
	return dir
}

func newTestGC(root string, l ContainerLister) *SnapshotGC {
	return &SnapshotGC{
		Root: root, Lister: l, Grace: 10 * time.Minute,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestSnapshotGC(t *testing.T) {
	const old = time.Hour
	tests := map[string]struct {
		setup       func(t *testing.T, root string) string // returns path to check
		live        map[string]struct{}
		listErr     error
		dryRun      bool
		wantRemoved bool
	}{
		"orphan old": {
			setup:       func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a"), old) },
			wantRemoved: true,
		},
		"orphan old dry run": {
			setup:  func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a"), old) },
			dryRun: true,
		},
		"live id": {
			setup: func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a"), old) },
			live:  map[string]struct{}{gcID("a"): {}},
		},
		"lister error fails closed": {
			setup:   func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a"), old) },
			listErr: errors.New("containerd down"),
		},
		"fresh dir": {
			setup: func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a"), time.Minute) },
		},
		"old dir but fresh file inside": {
			setup: func(t *testing.T, r string) string {
				d := mkSnapshot(t, r, gcID("a"), old)
				f := filepath.Join(d, "snapshot", "pages-1.img")
				require.NoError(t, os.Chtimes(f, time.Now(), time.Now()))
				return d
			},
		},
		"mtime in the future": {
			setup: func(t *testing.T, r string) string {
				d := mkSnapshot(t, r, gcID("a"), old)
				fut := time.Now().Add(24 * time.Hour)
				require.NoError(t, os.Chtimes(d, fut, fut))
				return d
			},
		},
		"non id name": {
			setup: func(t *testing.T, r string) string { return mkSnapshot(t, r, "not-an-id", old) },
		},
		"short hex name": {
			setup: func(t *testing.T, r string) string { return mkSnapshot(t, r, strings.Repeat("a", 63), old) },
		},
		"uppercase hex name": {
			setup: func(t *testing.T, r string) string { return mkSnapshot(t, r, strings.Repeat("A", 64), old) },
		},
		"trash a shim left behind is removed": {
			setup:       func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a")+".del-123", time.Minute) },
			wantRemoved: true,
		},
		"file instead of dir": {
			setup: func(t *testing.T, r string) string {
				p := filepath.Join(r, gcID("a"))
				require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
				require.NoError(t, os.Chtimes(p, time.Now().Add(-old), time.Now().Add(-old)))
				return p
			},
		},
		"symlink to dir": {
			setup: func(t *testing.T, r string) string {
				target := mkSnapshot(t, t.TempDir(), "target", old)
				p := filepath.Join(r, gcID("a"))
				require.NoError(t, os.Symlink(target, p))
				t.Cleanup(func() { assert.True(t, exists(filepath.Join(target, "snapshot", "pages-1.img"))) })
				return p
			},
		},
		"leftover gc trash is removed": {
			setup:       func(t *testing.T, r string) string { return mkSnapshot(t, r, gcID("a")+".gc-123", time.Minute) },
			wantRemoved: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := tc.setup(t, root)
			g := newTestGC(root, fakeLister{ids: tc.live, err: tc.listErr})
			g.DryRun = tc.dryRun
			res, err := g.RunOnce(context.Background())
			if tc.listErr != nil {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantRemoved, !exists(path), "path %s", path)
			if tc.wantRemoved || tc.dryRun {
				assert.Equal(t, 1, res.Removed)
				assert.Equal(t, int64(10), res.Bytes)
			} else {
				assert.Zero(t, res.Removed)
			}
		})
	}
}

func TestSnapshotGCConcurrentCreate(t *testing.T) {
	root := t.TempDir()
	old := mkSnapshot(t, root, gcID("a"), time.Hour)
	var created string
	g := newTestGC(root, fakeLister{ids: map[string]struct{}{}})
	// a new container (not in the list taken before) creates its dir while
	// the scan is starting.
	g.beforeScan = func() {
		created = mkSnapshot(t, root, gcID("b"), 0)
	}
	res, err := g.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, res.Removed)
	assert.False(t, exists(old))
	assert.True(t, exists(created), "freshly created snapshot must survive")
}

func TestSnapshotGCMissingRoot(t *testing.T) {
	g := newTestGC(filepath.Join(t.TempDir(), "nope"), fakeLister{})
	_, err := g.RunOnce(context.Background())
	require.NoError(t, err)
}

func TestSnapshotGCRequiresGrace(t *testing.T) {
	g := newTestGC(t.TempDir(), fakeLister{})
	g.Grace = 0
	_, err := g.RunOnce(context.Background())
	require.Error(t, err)
}
