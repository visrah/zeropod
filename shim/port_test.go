package shim

import (
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"

	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListeningPorts(t *testing.T) {
	ts := httptest.NewServer(nil)
	ts2 := httptest.NewServer(nil)
	ports, err := listeningPortsDeep(os.Getpid())
	require.NoError(t, err)

	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	u2, err := url.Parse(ts2.URL)
	require.NoError(t, err)

	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	port2, err := strconv.Atoi(u2.Port())
	require.NoError(t, err)
	assert.Contains(t, ports, uint16(port))
	assert.Contains(t, ports, uint16(port2))
}

func TestAppListening(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := uint16(l.Addr().(*net.TCPAddr).Port)

	assert.True(t, appListening(os.Getpid(), []uint16{port}))
	require.NoError(t, l.Close())
	assert.False(t, appListening(os.Getpid(), []uint16{port}), "not listening yet")
	assert.True(t, appListening(os.Getpid(), nil), "no ports to judge by")
}

// A queue worker listens on nothing: its port only wakes it.
func TestWorkerIsNotWaitedOn(t *testing.T) {
	c := &Container{cfg: &v1.Config{CPUActivityThreshold: 2, Ports: []uint16{50555}}}
	assert.False(t, c.stillStarting())
}
