package portal

import (
	"crypto/tls"
	"net"
)

// TLSConfig returns the TLS configuration of the user listener and of the
// metrics listener: TLS 1.2 or later, HTTP/1.1 only, and the certificate
// getCertificate returns for each handshake (a certwatcher's
// GetCertificate, so a renewed service-serving certificate is used without
// a restart).
func TLSConfig(getCertificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: getCertificate,
		NextProtos:     []string{"http/1.1"},
	}
}

// TLSListener wraps l so that every connection is served with cfg.
func TLSListener(l net.Listener, cfg *tls.Config) net.Listener {
	return tls.NewListener(l, cfg)
}
