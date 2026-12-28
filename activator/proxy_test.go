package activator

import (
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client which shuts its write side down must still get the answer.
func TestProxyHalfClose(t *testing.T) {
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	server, front := listen(), listen()
	go func() {
		c, err := server.Accept()
		if err != nil {
			return
		}
		req, _ := io.ReadAll(c)
		_, _ = c.Write(append([]byte("re:"), req...))
		_ = c.Close()
	}()
	go func() {
		in, err := front.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", server.Addr().String())
		if err != nil {
			return
		}
		_ = proxy(t.Context(), in, out)
	}()

	c, err := net.Dial("tcp", front.Addr().String())
	require.NoError(t, err)
	_, err = c.Write([]byte("ping"))
	require.NoError(t, err)
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	resp, err := io.ReadAll(c)
	require.NoError(t, err)
	assert.Equal(t, "re:ping", string(resp))
}
