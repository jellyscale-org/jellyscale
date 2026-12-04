package db

import (
	"errors"
	"io"
	"net"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// A start-up failure with no library code names the place the start handled it, not the
// line that formats the words, and its line ends in one full stop.
func TestAnUnexpectedStartUpFailureNamesItsPlaceAndEndsOnce(t *testing.T) {
	cause, _ := fixedCause("")
	formatter := strings.TrimPrefix(cause, "an unexpected error at ")
	message := migrationRefusal(errors.New("secret migration text"), Settings{Name: "films", TLS: "disable"}).Error()

	form := regexp.MustCompile(`^Not started: an unexpected error at [a-z_]+\.go:\d+ while migrating the database\. Report it with its location\.$`)
	if !form.MatchString(message) {
		t.Errorf("the refusal is %q; want the design's words with the file and line", message)
	}
	if strings.Contains(message, "secret migration text") {
		t.Errorf("library text leaked into refusal: %q", message)
	}
	if strings.Contains(formatter, ".go:") && strings.Contains(message, formatter) {
		t.Errorf("the refusal names %s, the line that formats it, not where the start failed: %q", formatter, message)
	}

	// A dropped connection during migration is reported as a Postgres connection failure.
	away := migrationRefusal(io.ErrUnexpectedEOF, Settings{Name: "films", TLS: "disable"}).Error()
	wantAway := "Not started: the connection to Postgres failed while migrating the database. Check database.host, database.port and that Postgres is running."
	if away != wantAway {
		t.Errorf("migration away refusal = %q, want %q", away, wantAway)
	}
}

// A Postgres host whose name contains "tls" or "certificate" is never
// misclassified as a TLS failure when TCP or DNS fails, and TLS alerts arriving
// as *net.OpError ("remote error" or "local error") use the fixed TLS refusal
// while preserving the underlying error for detailed logs.
func TestTLSClassificationUsesTypesNotText(t *testing.T) {
	settings := Settings{Host: "postgres-tls-certificate.invalid", Port: 5432, Name: "films", TLS: "verify-full"}

	refused := connectRefusal(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, settings).Error()
	if strings.Contains(refused, "TLS") || !strings.Contains(refused, "the host refused the connection") {
		t.Errorf("refused connection to tls-named host misclassified: %q", refused)
	}

	dnsErr := connectRefusal(&net.DNSError{Name: settings.Host, IsNotFound: true}, settings).Error()
	if strings.Contains(dnsErr, "TLS") || !strings.Contains(dnsErr, "the host name could not be resolved") {
		t.Errorf("DNS failure for tls-named host misclassified: %q", dnsErr)
	}

	wantTLS := "Not started: the TLS connection to Postgres failed with database.tls set to verify-full. Check database.caFile and the server's certificate. The connection is not retried without TLS."
	for _, operation := range []string{"remote error", "local error"} {
		alert := &net.OpError{Op: operation, Net: "tcp", Err: errors.New("tls: handshake failure")}
		got := connectRefusal(alert, settings)
		if got.Error() != wantTLS {
			t.Errorf("%s refusal = %q, want %q", operation, got.Error(), wantTLS)
		}
		if strings.Contains(got.Error(), "handshake failure") {
			t.Errorf("%s leaked OpError.Err text into refusal: %q", operation, got.Error())
		}
		if Underlying(got) != alert {
			t.Errorf("Underlying(%s) = %v, want original alert error", operation, Underlying(got))
		}
	}
}
