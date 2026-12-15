package activator

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"time"
)

// IsTLSHandshake reports whether b starts like a TLS handshake record, which
// is how a client hello begins.
func IsTLSHandshake(b []byte) bool {
	return len(b) >= 3 && b[0] == 0x16 && b[1] == 0x03
}

var probeCert = sync.OnceValues(func() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "zeropod probe"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
})

// ServeTLSProbe answers an HTTPS probe of the kubelet on conn. The kubelet does
// not verify the certificate of a probe target, so a throwaway certificate is
// enough. The request has to come from kube-probe, anything else is rejected
// since the TLS session can't be handed over to the application anymore. conn
// is closed.
func ServeTLSProbe(conn net.Conn) error {
	//nolint:errcheck
	defer conn.Close()
	cert, err := probeCert()
	if err != nil {
		return fmt.Errorf("creating probe certificate: %w", err)
	}
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
	if err := tc.Handshake(); err != nil {
		return fmt.Errorf("tls handshake: %w", err)
	}
	var buf [2048]byte
	n, err := tc.Read(buf[:])
	if err != nil && n == 0 {
		return fmt.Errorf("reading probe request: %w", err)
	}
	if !bytes.Contains(bytes.ToLower(buf[:n]), []byte("user-agent: kube-probe/")) {
		_, _ = tc.Write([]byte("HTTP/1.1 421 Misdirected Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"))
		_ = tc.Close()
		return errors.New("tls request on probe path is not from kube-probe")
	}
	if _, err := tc.Write([]byte("HTTP/1.1 200 OK\r\nServer: zeropod probe\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")); err != nil {
		return fmt.Errorf("writing probe response: %w", err)
	}
	// the kubelet may have hung up already, failing to say goodbye is fine
	_ = tc.Close()
	return nil
}
