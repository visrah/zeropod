package reuse

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveProbe runs handleProbe for one connection on a loopback listener and
// returns the address and a channel with the result.
func serveProbe(t *testing.T) (string, chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	errCh := make(chan error, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			errCh <- err
			return
		}
		errCh <- handleProbe(conn.(*net.TCPConn))
	}()
	return l.Addr().String(), errCh
}

func TestHandleProbeHTTP(t *testing.T) {
	addr, errCh := serveProbe(t)
	c := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := c.Get("http://" + addr)
	require.NoError(t, err)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "ok\n", string(body))
	assert.NoError(t, <-errCh)
}

func TestHandleProbeHTTPS(t *testing.T) {
	for name, tc := range map[string]struct {
		ua      string
		wantErr bool
	}{
		"kube-probe": {ua: "kube-probe/1.36"},
		"other":      {ua: "curl/8", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			addr, errCh := serveProbe(t)
			c := http.Client{Transport: &http.Transport{
				DisableKeepAlives: true,
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
			}}
			req, err := http.NewRequest(http.MethodGet, "https://"+addr, nil)
			require.NoError(t, err)
			req.Header.Set("User-Agent", tc.ua)
			resp, err := c.Do(req)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Error(t, <-errCh)
				return
			}
			require.NoError(t, err)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			assert.NoError(t, <-errCh)
		})
	}
}
