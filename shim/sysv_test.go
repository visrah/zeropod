package shim

import (
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
)

func TestOrphanedShmIDs(t *testing.T) {
	in := `       key      shmid perms                  size  cpid  lpid nattch   uid   gid  cuid  cgid      atime      dtime      ctime                   rss                  swap
   1237746          0   600                    56     1     1      0     0     0     0     0          0          0 1765824000                     0                     0
         0          5   600                  4096     9     9      2     0     0     0     0          0          0 1765824000                  4096                     0
`
	assert.Equal(t, []int{0}, orphanedShmIDs(strings.NewReader(in)))
	assert.Empty(t, orphanedShmIDs(strings.NewReader("")))
}

func TestPodIPCNamespacePath(t *testing.T) {
	assert.Equal(t, "", podIPCNamespacePath(nil))
	spec := &specs.Spec{Linux: &specs.Linux{Namespaces: []specs.LinuxNamespace{
		{Type: specs.NetworkNamespace, Path: "/proc/1/ns/net"},
		{Type: specs.IPCNamespace, Path: "/proc/9/ns/ipc"},
	}}}
	assert.Equal(t, "/proc/9/ns/ipc", podIPCNamespacePath(spec))
	spec.Linux.Namespaces[1].Path = ""
	assert.Equal(t, "", podIPCNamespacePath(spec))
}
