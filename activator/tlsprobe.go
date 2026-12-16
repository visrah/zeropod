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

// ErrNotProbe is returned by [ServeTLSProbe] if a TLS request was not sent by
// kube-probe. The connection is closed without a response so a client can
// retry once the application has been restored.
var ErrNotProbe = errors.New("tls request is not from kube-probe")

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
// enough. The request has to come from kube-probe. Anything else gets
// [ErrNotProbe] and a closed connection, since the TLS session can't be handed
// over to the application anymore. conn is closed.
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
	tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err := tc.Handshake(); err != nil {
		return fmt.Errorf("tls handshake: %w", err)
	}
	// read until the end of the request header, it may be split over records
	var buf [4096]byte
	n := 0
	for n < len(buf) && !bytes.Contains(buf[:n], []byte("\r\n\r\n")) {
		m, err := tc.Read(buf[n:])
		n += m
		if err != nil {
			break
		}
	}
	if n == 0 {
		return errors.New("reading probe request: no data")
	}
	if !bytes.Contains(bytes.ToLower(buf[:n]), []byte("\r\nuser-agent: kube-probe/")) {
		_ = tc.Close()
		return ErrNotProbe
	}
	if _, err := tc.Write([]byte("HTTP/1.1 200 OK\r\nServer: zeropod probe\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")); err != nil {
		return fmt.Errorf("writing probe response: %w", err)
	}
	// the kubelet may have hung up already, failing to say goodbye is fine
	_ = tc.Close()
	return nil
}
