package netx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

func TestFirefoxProfileNegotiatesTLS13AndVerifiesCertificates(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	spec, err := FirefoxHello("http/1.1")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	conn := utls.UClient(raw, &utls.Config{ServerName: "example.com", RootCAs: roots, OmitEmptyPsk: true}, utls.HelloCustom)
	if err := conn.ApplyPreset(spec); err != nil {
		t.Fatal(err)
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if conn.ConnectionState().Version != utls.VersionTLS13 {
		t.Fatal("TLS 1.3 was not negotiated")
	}
	raw2, err := (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw2.Close()
	if _, err := FirefoxTLS(ctx, raw2, "wrong.example.invalid", "http/1.1"); err == nil {
		t.Fatal("untrusted server certificate was accepted")
	}
}
