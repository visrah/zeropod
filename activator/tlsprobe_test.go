package activator

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServeTLSProbe(t *testing.T) {
	for name, tc := range map[string]struct {
		ua      string
		status  int
		wantErr bool
		noResp  bool
	}{
		"kube-probe": {ua: "kube-probe/1.36", status: 200},
		"other":      {ua: "curl/8", wantErr: true, noResp: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv, cli := net.Pipe()
			errCh := make(chan error, 1)
			go func() { errCh <- ServeTLSProbe(srv) }()

			c := &http.Client{Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
				DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
					tc := tls.Client(cli, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec
					return tc, tc.Handshake()
				},
			}}
			req, err := http.NewRequest(http.MethodGet, "https://probe/healthz", nil)
			require.NoError(t, err)
			req.Header.Set("User-Agent", tc.ua)
			resp, err := c.Do(req)
			if tc.noResp {
				require.Error(t, err)
				_ = cli.Close()
				assert.ErrorIs(t, <-errCh, ErrNotProbe)
				return
			}
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			_ = cli.Close()
			assert.Equal(t, tc.status, resp.StatusCode)
			if tc.wantErr {
				assert.Error(t, <-errCh)
			} else {
				assert.NoError(t, <-errCh)
			}
		})
	}
}

func TestIsTLSHandshake(t *testing.T) {
	assert.True(t, IsTLSHandshake([]byte{0x16, 0x03, 0x01, 0x02}))
	assert.False(t, IsTLSHandshake([]byte("GET / HTTP/1.1")))
	assert.False(t, IsTLSHandshake(nil))
}
