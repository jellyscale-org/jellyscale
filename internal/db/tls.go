package db

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
)

var errBadCAFile = errors.New("bad CA file")

// buildTLS makes the connection's TLS config, or none when TLS is off. A
// verify-full failure stops the start; there is no fallback to plaintext.
func buildTLS(mode, host, caFile string) (*tls.Config, error) {
	if mode == "disable" {
		return nil, nil
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errBadCAFile
		}
		cfg.RootCAs = pool
	} else {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}
