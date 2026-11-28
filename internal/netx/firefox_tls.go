package netx

import (
	"context"
	"net"

	utls "github.com/refraction-networking/utls"
)

const FirefoxUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:158.0) Gecko/20100101 Firefox/158.0"

// FirefoxHello updates uTLS's Firefox 120 preset with the current browser's
// hybrid key exchange and certificate compression. HelloFirefox_Auto still
// selects Firefox 120 even in uTLS 1.8.2.
func FirefoxHello(protocols ...string) (*utls.ClientHelloSpec, error) {
	spec, err := utls.UTLSIdToSpec(utls.HelloFirefox_120)
	if err != nil {
		return nil, err
	}
	suites := spec.CipherSuites[:0]
	for _, suite := range spec.CipherSuites {
		if suite != utls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA {
			suites = append(suites, suite)
		}
	}
	spec.CipherSuites = suites
	extensions := make([]utls.TLSExtension, 0, len(spec.Extensions)+3)
	for _, extension := range spec.Extensions {
		switch ext := extension.(type) {
		case *utls.ALPNExtension:
			ext.AlpnProtocols = append([]string(nil), protocols...)
		case *utls.SupportedCurvesExtension:
			ext.Curves = []utls.CurveID{utls.X25519MLKEM768, utls.X25519, utls.CurveP256, utls.CurveP384, utls.CurveP521}
		case *utls.KeyShareExtension:
			ext.KeyShares = []utls.KeyShare{{Group: utls.X25519MLKEM768}, {Group: utls.X25519}, {Group: utls.CurveP256}}
		case *utls.GREASEEncryptedClientHelloExtension:
			ext.CandidatePayloadLens = []uint16{224}
			extensions = append(extensions, &utls.UtlsCompressCertExtension{Algorithms: []utls.CertCompressionAlgo{
				utls.CertCompressionZlib, utls.CertCompressionBrotli, utls.CertCompressionZstd,
			}})
		}
		extensions = append(extensions, extension)
		if _, ok := extension.(*utls.FakeDelegatedCredentialsExtension); ok {
			extensions = append(extensions, &utls.SCTExtension{})
		}
	}
	spec.Extensions = append(extensions, &utls.UtlsPreSharedKeyExtension{})
	return &spec, nil
}

var firefoxSessions = utls.NewLRUClientSessionCache(64)

// FirefoxTLS verifies the original host, even when raw travels through a relay.
func FirefoxTLS(ctx context.Context, raw net.Conn, host string, protocols ...string) (*utls.UConn, error) {
	spec, err := FirefoxHello(protocols...)
	if err != nil {
		return nil, err
	}
	conn := utls.UClient(raw, &utls.Config{ServerName: host, MinVersion: utls.VersionTLS12,
		ClientSessionCache: firefoxSessions, OmitEmptyPsk: true}, utls.HelloCustom)
	if err := conn.ApplyPreset(spec); err != nil {
		return nil, err
	}
	if err := conn.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	return conn, nil
}
