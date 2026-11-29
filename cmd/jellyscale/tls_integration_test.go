//go:build integration

package main_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// tlsRefusal is what the server says when it will not connect to Postgres over a
// TLS connection it cannot verify (docs/design/JS-301.md, Starting the api role).
const tlsRefusal = "the TLS connection to Postgres failed with database.tls set to verify-full"

// The server verifies Postgres's certificate against database.caFile when it is set,
// and against nothing else: not the system roots, and not the CA that libpq reads
// from PGSSLROOTCERT or ~/.postgresql/root.crt. The run's Postgres speaks no TLS, so
// a terminator in front of it stands in for a Postgres with TLS.
func TestJS301TLSIsVerifiedAgainstTheCAFileAndNothingElse(t *testing.T) {
	authority := newAuthority(t)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, authority.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("a certificate from the CA file that names 127.0.0.1 is accepted", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		port := terminateTLS(t, authority.serverCertificate(t, "127.0.0.1"))
		servertest.Serve(t, servertest.Env(db.Password), servertest.ConfigFile(t, tlsSettings(t, db, port, caFile)))
	})
	t.Run("a certificate that names another host is refused", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		port := terminateTLS(t, authority.serverCertificate(t, "other.invalid"))
		refusedForTLS(t, db, servertest.Env(db.Password), tlsSettings(t, db, port, caFile))
	})
	t.Run("the CA libpq reads by default is not trusted when no caFile is set", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		port := terminateTLS(t, authority.serverCertificate(t, "127.0.0.1"))
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".postgresql"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".postgresql", "root.crt"), authority.pem, 0o600); err != nil {
			t.Fatal(err)
		}
		env := servertest.Env(db.Password, "HOME="+home, "PGSSLROOTCERT="+caFile)
		refusedForTLS(t, db, env, tlsSettings(t, db, port, ""))
	})
}

// tlsSettings are a check's settings, reaching Postgres through the terminator on
// port. The line that turns TLS off is left out, so the default mode applies.
func tlsSettings(t *testing.T, db servertest.Database, port, caFile string) []string {
	t.Helper()
	lines := servertest.WithoutLine(servertest.WithLine(servertest.Settings(t, db, "127.0.0.1:0"), 2, "database.port = "+port), 5)
	if caFile != "" {
		lines = servertest.WithAppended(lines, "database.caFile = "+caFile)
	}
	return lines
}

// refusedForTLS starts the server with lines and checks that it exits, says the TLS
// connection failed, and sets up nothing.
func refusedForTLS(t *testing.T, db servertest.Database, env []string, lines []string) {
	t.Helper()
	p := servertest.Start(t, env, "api", "--config", servertest.ConfigFile(t, lines))
	if code := p.ExitCode(t); code == 0 {
		t.Errorf("the server exited 0 without a verified TLS connection")
	}
	if out := p.Out().String(); !strings.Contains(out, tlsRefusal) {
		t.Errorf("the output does not name the TLS refusal:\n%s", out)
	}
	if got := servertest.TablesIn(t, db.Name); len(got) != 0 {
		t.Errorf("the server set up the database over an unverified connection: tables %v", got)
	}
}

// terminateTLS listens on a free port and answers Postgres's TLS request with cert.
// What follows is relayed to the run's Postgres. It returns the port.
func terminateTLS(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	upstream := net.JoinHostPort(host, strconv.Itoa(int(port)))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go relayTLS(client, cert, upstream)
		}
	}()
	return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
}

// relayTLS answers the request that opens client with 'S', secures the connection
// with cert, and relays it to upstream.
func relayTLS(client net.Conn, cert tls.Certificate, upstream string) {
	defer client.Close()
	sslRequest := make([]byte, 8)
	if _, err := io.ReadFull(client, sslRequest); err != nil {
		return
	}
	if _, err := client.Write([]byte("S")); err != nil {
		return
	}
	secured := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{cert}})
	if err := secured.Handshake(); err != nil {
		return
	}
	backend, err := net.Dial("tcp", upstream)
	if err != nil {
		return
	}
	defer backend.Close()
	go func() {
		_, _ = io.Copy(backend, secured)
		_ = backend.Close()
	}()
	_, _ = io.Copy(secured, backend)
}

// authority is the CA the checks sign their server certificates with.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

// newAuthority makes a self-signed CA.
func newAuthority(t *testing.T) authority {
	t.Helper()
	key := newKey(t)
	template := certTemplate(t)
	template.Subject = pkix.Name{CommonName: "js301 test CA"}
	template.IsCA = true
	template.BasicConstraintsValid = true
	template.KeyUsage = x509.KeyUsageCertSign
	der := createCertificate(t, template, template, &key.PublicKey, key)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return authority{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// serverCertificate issues a certificate for host, an IP address or a DNS name,
// signed by the authority.
func (a authority) serverCertificate(t *testing.T, host string) tls.Certificate {
	t.Helper()
	key := newKey(t)
	template := certTemplate(t)
	template.Subject = pkix.Name{CommonName: host}
	template.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	if ip := net.ParseIP(host); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{host}
	}
	der := createCertificate(t, template, a.cert, &key.PublicKey, a.key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// certTemplate is a certificate that is valid now, with a serial number of its own.
func certTemplate(t *testing.T) *x509.Certificate {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	return &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
}

// createCertificate signs template with signer, for the key of parent.
func createCertificate(t *testing.T, template, parent *x509.Certificate, public *ecdsa.PublicKey, signer *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, template, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	return der
}
