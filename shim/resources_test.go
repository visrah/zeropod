package shim

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetBundleResources(t *testing.T) {
	bundle := t.TempDir()
	path := filepath.Join(bundle, "config.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"ociVersion":"1.2.0","custom":{"big":9223372036854775807},
		"linux":{"cgroupsPath":"/a","resources":{"devices":[{"allow":false,"access":"rwm"}],
		"cpu":{"shares":256,"quota":100000,"period":100000},"memory":{"limit":268435456}}}}`), 0o644))

	spec, err := setBundleResources(bundle, []byte(`{"cpu":{"quota":26000},"memory":{"limit":536870912},
		"unified":{"memory.high":"1"},"devices":[{"allow":true}]}`))
	require.NoError(t, err)

	res := spec.Linux.Resources
	assert.Equal(t, int64(26000), *res.CPU.Quota)
	assert.Equal(t, uint64(100000), *res.CPU.Period, "unset fields are kept")
	assert.Equal(t, uint64(256), *res.CPU.Shares)
	assert.Equal(t, int64(536870912), *res.Memory.Limit)
	assert.Equal(t, "1", res.Unified["memory.high"])
	require.Len(t, res.Devices, 1)
	assert.False(t, res.Devices[0].Allow, "device rules are not taken over")

	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(written), "9223372036854775807", "numbers keep their precision")
	assert.Contains(t, string(written), `"cgroupsPath":"/a"`)
	assert.NoFileExists(t, path+".tmp")

	_, err = setBundleResources(bundle, []byte(`not json`))
	assert.Error(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, written, after)
}
