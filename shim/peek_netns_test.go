package shim

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	v1 "github.com/laravel/zeropod/api/shim/v1"
	"github.com/stretchr/testify/require"
)

// Runs startPeekPorts against a real network namespace. Needs one of its own:
//
//	PEEK_NETNS_TEST=1 unshare -rn sh -c 'ip link set lo up; go test ./shim/ -run PeekPortsInNetNS'
func TestPeekPortsInNetNS(t *testing.T) {
	if os.Getenv("PEEK_NETNS_TEST") == "" {
		t.Skip("needs its own network namespace, see the comment")
	}
	backend, err := net.Listen("tcp", "127.0.0.1:6379")
	require.NoError(t, err)
	defer backend.Close()
	go func() {
		for {
			conn, err := backend.Accept()
			if err != nil {
				return
			}
			go func() { defer conn.Close(); _, _ = io.Copy(conn, conn) }()
		}
	}()

	netNS, err := ns.GetNS("/proc/thread-self/ns/net")
	require.NoError(t, err)
	c := &Container{netNS: netNS, CheckpointRestore: &sync.Mutex{},
		cfg: &v1.Config{AnnotationConfig: v1.AnnotationConfig{PeekPorts: map[uint16]uint16{6380: 6379}}}}
	require.NoError(t, c.startPeekPorts(context.Background()))

	ask := func() error {
		conn, err := net.Dial("tcp", "127.0.0.1:6380")
		if err != nil {
			return err
		}
		defer conn.Close()
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, _ = conn.Write([]byte("ping"))
		_, err = io.ReadFull(conn, make([]byte, 4))
		return err
	}
	require.NoError(t, ask(), "awake: forwarded to the container")
	c.scaledDown.Store(true)
	require.Error(t, ask(), "scaled down: hung up")
	c.scaledDown.Store(false)
	require.NoError(t, ask(), "restored: forwarded again")
	c.stopPeekPorts()
	require.Error(t, ask(), "stopped: nothing listens")
}
