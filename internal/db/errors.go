package db

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sys/unix"

	"jellyscale/internal/safelog"
)

const (
	causeConnectionFailed = "the connection to Postgres failed"
	causeRestarting       = "Postgres is restarting or shutting down"
)

// here names the file and line where a failure was handled, skip calls above
// the caller of here, as the start-up messages promise. Library text is never
// part of it.
func here(skip int) string {
	_, file, line, ok := runtime.Caller(skip + 1)
	if !ok {
		return "an unknown location"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}

// refusal is a start-up failure already named in the operator's words.
type refusal struct {
	message string
}

func (failure *refusal) Error() string { return failure.message }

// named makes one "Not started: ..." line with its full stop.
func named(message string) error {
	return &refusal{"Not started: " + message + "."}
}

// stepRefusal names a failure that has no message of its own. The advice is a
// sentence, and its full stop ends the line.
func stepRefusal(cause, step, advice string) error {
	return &refusal{fmt.Sprintf("Not started: %s while %s. %s", cause, step, advice)}
}

func connectRefusal(err error, settings Settings) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "28P01":
			return named("Postgres refused the password for database.user. Check JELLYSCALE_DATABASE_PASSWORD")
		case "28000":
			return named("Postgres does not let database.user connect from here. Its access rules refuse it, or the user does not exist")
		case "3D000":
			return named(fmt.Sprintf("database %s does not exist. Create it, or point database.name at one that does", settings.Name))
		}
		if strings.HasPrefix(pgErr.Code, "08") {
			return cannotReach(err, settings)
		}
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, "connecting to Postgres", advice)
	}

	if settings.TLS != "disable" {
		if reason, advice, ok := tlsFailureReason(err, settings.Host); ok {
			return tlsRefusalWith(settings, reason, advice)
		}
	}
	return cannotReach(err, settings)
}

func cannotReach(err error, settings Settings) error {
	var dnsErr *net.DNSError
	var netErr net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return named(fmt.Sprintf("cannot reach Postgres at %s:%d: the host refused the connection. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port))
	case errors.As(err, &dnsErr):
		return named(fmt.Sprintf("cannot reach Postgres at %s:%d: the host name could not be resolved. Check database.host and DNS", settings.Host, settings.Port))
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return named(fmt.Sprintf("cannot reach Postgres at %s:%d: it did not answer within 5 seconds. Check database.host, database.port, firewalls and that Postgres is running", settings.Host, settings.Port))
	}
	if detail := safelog.Cause(err); detail != "" {
		return named(fmt.Sprintf("cannot reach Postgres at %s:%d: %s. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port, detail))
	}
	return named(fmt.Sprintf("cannot reach Postgres at %s:%d. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port))
}

func caFileRefusal(err error, settings Settings) error {
	if errors.Is(err, errBadCAFile) {
		return named("database.caFile holds no valid PEM certificate. Check database.caFile")
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return named("cannot read database.caFile: it does not exist. Check database.caFile")
	case errors.Is(err, os.ErrPermission):
		return named("cannot read database.caFile: permission is denied. Check database.caFile")
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if name := unix.ErrnoName(errno); name != "" {
			return named(fmt.Sprintf("cannot read database.caFile: %s. Check database.caFile", name))
		}
	}
	if reason, advice, ok := tlsFailureReason(err, settings.Host); ok {
		return tlsRefusalWith(settings, reason, advice)
	}
	return tlsRefusalWith(settings, safelog.Cause(err), "Check database.caFile and the server's certificate.")
}

func tlsRefusalWith(settings Settings, reason, advice string) error {
	if reason != "" {
		return &refusal{fmt.Sprintf("Not started: the TLS connection to Postgres failed with database.tls set to %s: %s. %s The connection is not retried without TLS.", settings.TLS, reason, advice)}
	}
	return &refusal{fmt.Sprintf("Not started: the TLS connection to Postgres failed with database.tls set to %s. %s The connection is not retried without TLS.", settings.TLS, advice)}
}

// tlsFailureReason classifies Postgres TLS failures strictly by Go error type
// and pgconn's exact TLS refusal error, never by substring search (which would
// match a host name containing "tls").
func tlsFailureReason(err error, host string) (reason, advice string, ok bool) {
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	var sysRoots x509.SystemRootsError
	var constraintErr x509.ConstraintViolationError
	var insecureAlg x509.InsecureAlgorithmError
	var criticalExt x509.UnhandledCriticalExtension
	var recordHeader tls.RecordHeaderError
	var alertErr tls.AlertError
	var verifyErr *tls.CertificateVerificationError
	switch {
	case safelog.IsServerRefusedTLS(err) || errors.As(err, &recordHeader):
		return "Postgres does not accept TLS connections", "Turn on TLS in Postgres, or set database.tls = disable.", true
	case errors.As(err, &unknownAuth):
		return "its certificate is signed by an unknown authority", "Check database.caFile and the server's certificate.", true
	case errors.As(err, &hostErr):
		return fmt.Sprintf("its certificate is not valid for %s", host), "Check database.host and the server's certificate.", true
	case errors.As(err, &certInvalid):
		return safelog.Cause(certInvalid), "Renew or replace the server's certificate.", true
	case errors.As(err, &sysRoots):
		return "system root certificates are unavailable", "Check database.caFile and the system certificate store.", true
	case errors.As(err, &constraintErr):
		return safelog.Cause(constraintErr), "Check database.caFile and the server's certificate.", true
	case errors.As(err, &insecureAlg):
		return safelog.Cause(insecureAlg), "Check database.caFile and the server's certificate.", true
	case errors.As(err, &criticalExt):
		return safelog.Cause(criticalExt), "Check database.caFile and the server's certificate.", true
	case errors.As(err, &alertErr):
		return safelog.Cause(alertErr), "Check database.caFile and the server's certificate.", true
	case errors.As(err, &verifyErr):
		return safelog.Cause(verifyErr), "Check database.caFile and the server's certificate.", true
	}
	return "", "", false
}

func migrationRefusal(err error, settings Settings) error {
	handled := here(1)
	var already *refusal
	if errors.As(err, &already) {
		return already
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "42501" {
			return named("database.user may not create the tables jellyscale needs. Grant it that right, then start again")
		}
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, "migrating the database", advice)
	}
	if settings.TLS != "disable" {
		if reason, advice, ok := tlsFailureReason(err, settings.Host); ok {
			return tlsRefusalWith(settings, reason, advice)
		}
	}
	if IsAway(err) {
		cause := causeConnectionFailed
		if detail := safelog.Cause(err); detail != "" {
			cause += " (" + detail + ")"
		}
		return stepRefusal(cause, "migrating the database", "Check database.host, database.port and that Postgres is running.")
	}
	cause, advice := unexpectedCause(handled)
	if detail := safelog.Cause(err); detail != "" {
		cause += " (" + detail + ")"
	}
	return stepRefusal(cause, "migrating the database", advice)
}

// StepRefusal names a failed database start-up step (such as recording a worker
// or queueing a scan) with db.Cause words followed by the safe cause detail.
func StepRefusal(err error, step, location string) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, step, advice).Error()
	}
	if IsAway(err) {
		cause := causeConnectionFailed
		if detail := safelog.Cause(err); detail != "" {
			cause += " (" + detail + ")"
		}
		return stepRefusal(cause, step, "Check database.host, database.port and that Postgres is running.").Error()
	}
	cause, advice := unexpectedCause(location)
	if detail := safelog.Cause(err); detail != "" {
		cause += " (" + detail + ")"
	}
	return stepRefusal(cause, step, advice).Error()
}

// Cause names a failed query in the fixed words of the logs and messages, never
// library text. location is where the failure was handled.
func Cause(err error, location string) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		cause, _ := fixedCause(pgErr.Code)
		return cause
	}
	if IsAway(err) {
		return causeConnectionFailed
	}
	cause, _ := unexpectedCause(location)
	return cause
}

func fixedCause(code string) (string, string) {
	switch code {
	case "25006":
		return "the database is read-only (a standby, or read-only mode)", "Connect to the primary."
	case "53300":
		return "Postgres has no free connections", "Free connections, or raise max_connections."
	case "53100":
		return "Postgres's disk is full", "Free disk space."
	}
	if strings.HasPrefix(code, "08") {
		return causeConnectionFailed, "Check database.host, database.port and that Postgres is running."
	}
	if code == "57P01" || code == "57P02" || code == "57P03" {
		return causeRestarting, "Start again once Postgres is up."
	}
	if code != "" {
		return "SQLSTATE " + code, "Check the database, then start again."
	}
	return unexpectedCause(here(1))
}

func unexpectedCause(location string) (string, string) {
	return "an unexpected error at " + location, "Report it with its location."
}
