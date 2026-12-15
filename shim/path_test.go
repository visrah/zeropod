package shim

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReorderPath(t *testing.T) {
	in := "/var/lib/rancher/k3s/data/cni:/var/lib/rancher/k3s/data/abc/bin:/usr/local/bin:/usr/bin:/bin"
	assert.Equal(t, "/usr/local/bin:/usr/bin:/bin:/var/lib/rancher/k3s/data/cni:/var/lib/rancher/k3s/data/abc/bin", ReorderPath(in))
	assert.Equal(t, "/usr/bin:/bin", ReorderPath("/usr/bin:/bin"))
	assert.Equal(t, "", ReorderPath(""))
}
