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
	"reflect"
	"runtime"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sys/unix"
)

const (
	causeConnectionFailed = "the connection to Postgres failed"
	causeRestarting       = "Postgres is restarting or shutting down"
)

var plainErrorType = reflect.TypeOf(errors.New(""))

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

// refusal is a start-up failure already named in the operator's fixed words.
// cause keeps the underlying library error so detailed start-up logs can show it.
type refusal struct {
	message string
	cause   error
}

func (failure *refusal) Error() string { return failure.message }

// Underlying returns the raw library error behind a db start-up refusal, or
// err itself when err is not a refusal with a cause.
func Underlying(err error) error {
	var failure *refusal
	if errors.As(err, &failure) && failure.cause != nil {
		return failure.cause
	}
	return err
}

// named makes one "Not started: ..." line with its full stop.
func named(message string) error {
	return &refusal{message: "Not started: " + message + "."}
}

func namedWith(message string, cause error) error {
	return &refusal{message: "Not started: " + message + ".", cause: cause}
}

// stepRefusal names a failure that has no message of its own. The advice is a
// sentence, and its full stop ends the line.
func stepRefusal(cause, step, advice string, underlying error) error {
	return &refusal{
		message: fmt.Sprintf("Not started: %s while %s. %s", cause, step, advice),
		cause:   underlying,
	}
}

func connectRefusal(err error, settings Settings) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "28P01":
			return namedWith("Postgres refused the password for database.user. Check JELLYSCALE_DATABASE_PASSWORD", err)
		case "28000":
			return namedWith("Postgres does not let database.user connect from here. Its access rules refuse it, or the user does not exist", err)
		case "3D000":
			return namedWith(fmt.Sprintf("database %s does not exist. Create it, or point database.name at one that does", settings.Name), err)
		}
		if strings.HasPrefix(pgErr.Code, "08") {
			return cannotReach(err, settings)
		}
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, "connecting to Postgres", advice, err)
	}

	if settings.TLS != "disable" {
		if reason, advice, ok := tlsFailureReason(err, settings.Host); ok {
			return tlsRefusalWith(settings, reason, advice, err)
		}
	}
	return cannotReach(err, settings)
}

func cannotReach(err error, settings Settings) error {
	var dnsErr *net.DNSError
	var netErr net.Error
	var errno syscall.Errno
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return namedWith(fmt.Sprintf("cannot reach Postgres at %s:%d: the host refused the connection. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port), err)
	case errors.As(err, &dnsErr):
		return namedWith(fmt.Sprintf("cannot reach Postgres at %s:%d: the host name could not be resolved. Check database.host and DNS", settings.Host, settings.Port), err)
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
		return namedWith(fmt.Sprintf("cannot reach Postgres at %s:%d: it did not answer within 5 seconds. Check database.host, database.port, firewalls and that Postgres is running", settings.Host, settings.Port), err)
	case errors.As(err, &errno):
		if name := unix.ErrnoName(errno); name != "" {
			return namedWith(fmt.Sprintf("cannot reach Postgres at %s:%d: %s. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port, name), err)
		}
	}
	return namedWith(fmt.Sprintf("cannot reach Postgres at %s:%d. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port), err)
}

func caFileRefusal(err error, settings Settings) error {
	if errors.Is(err, errBadCAFile) {
		return namedWith("database.caFile holds no valid PEM certificate. Check database.caFile", err)
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return namedWith("cannot read database.caFile: it does not exist. Check database.caFile", err)
	case errors.Is(err, os.ErrPermission):
		return namedWith("cannot read database.caFile: permission is denied. Check database.caFile", err)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if name := unix.ErrnoName(errno); name != "" {
			return namedWith(fmt.Sprintf("cannot read database.caFile: %s. Check database.caFile", name), err)
		}
	}
	if reason, advice, ok := tlsFailureReason(err, settings.Host); ok {
		return tlsRefusalWith(settings, reason, advice, err)
	}
	return tlsRefusalWith(settings, "", "Check database.caFile and the server's certificate.", err)
}

func tlsRefusalWith(settings Settings, reason, advice string, underlying error) error {
	if reason != "" {
		return &refusal{
			message: fmt.Sprintf("Not started: the TLS connection to Postgres failed with database.tls set to %s: %s. %s The connection is not retried without TLS.", settings.TLS, reason, advice),
			cause:   underlying,
		}
	}
	return &refusal{
		message: fmt.Sprintf("Not started: the TLS connection to Postgres failed with database.tls set to %s. %s The connection is not retried without TLS.", settings.TLS, advice),
		cause:   underlying,
	}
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
	case isServerRefusedTLS(err) || errors.As(err, &recordHeader):
		return "Postgres does not accept TLS connections", "Turn on TLS in Postgres, or set database.tls = disable.", true
	case errors.As(err, &unknownAuth):
		return "its certificate is signed by an unknown authority", "Check database.caFile and the server's certificate.", true
	case errors.As(err, &hostErr):
		return fmt.Sprintf("its certificate is not valid for %s", host), "Check database.host and the server's certificate.", true
	case errors.As(err, &certInvalid):
		if certInvalid.Reason == x509.Expired {
			return "its certificate has expired or is not yet valid", "Renew or replace the server's certificate.", true
		}
		return "its certificate is not valid", "Renew or replace the server's certificate.", true
	case errors.As(err, &sysRoots):
		return "system root certificates are unavailable", "Check database.caFile and the system certificate store.", true
	case errors.As(err, &constraintErr),
		errors.As(err, &insecureAlg),
		errors.As(err, &criticalExt),
		errors.As(err, &alertErr),
		errors.As(err, &verifyErr),
		isTLSAlertOpError(err):
		return "", "Check database.caFile and the server's certificate.", true
	}
	return "", "", false
}

// isTLSAlertOpError reports whether err contains a *net.OpError with Op
// "remote error" or "local error", which crypto/tls returns for TLS alerts.
func isTLSAlertOpError(root error) bool {
	return walkErrors(root, func(current error) bool {
		opErr, ok := current.(*net.OpError)
		return ok && (opErr.Op == "remote error" || opErr.Op == "local error")
	})
}

func isServerRefusedTLS(err error) bool {
	return hasExactPlainError(err, "server refused TLS connection")
}

func isConnClosed(err error) bool {
	return err != nil && strings.Contains(err.Error(), "conn closed")
}

func hasExactPlainError(root error, exact string) bool {
	return walkErrors(root, func(current error) bool {
		return reflect.TypeOf(current) == plainErrorType && current.Error() == exact
	})
}

func walkErrors(root error, match func(error) bool) bool {
	stack := []error{root}
	for visited := 0; len(stack) > 0 && visited < 64; visited++ {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if current == nil {
			continue
		}
		if match(current) {
			return true
		}
		if multi, ok := current.(interface{ Unwrap() []error }); ok {
			children := multi.Unwrap()
			for index := len(children) - 1; index >= 0; index-- {
				stack = append(stack, children[index])
			}
			continue
		}
		if single, ok := current.(interface{ Unwrap() error }); ok {
			stack = append(stack, single.Unwrap())
		}
	}
	return false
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
			return namedWith("database.user may not create the tables jellyscale needs. Grant it that right, then start again", err)
		}
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, "migrating the database", advice, err)
	}
	if settings.TLS != "disable" {
		if reason, advice, ok := tlsFailureReason(err, settings.Host); ok {
			return tlsRefusalWith(settings, reason, advice, err)
		}
	}
	if IsAway(err) {
		return stepRefusal(causeConnectionFailed, "migrating the database", "Check database.host, database.port and that Postgres is running.", err)
	}
	cause, advice := unexpectedCause(handled)
	return stepRefusal(cause, "migrating the database", advice, err)
}

// StepRefusal names a failed database start-up step (such as recording a worker
// or queueing a scan) in fixed words only.
func StepRefusal(err error, step, location string) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, step, advice, err).Error()
	}
	if IsAway(err) {
		return stepRefusal(causeConnectionFailed, step, "Check database.host, database.port and that Postgres is running.", err).Error()
	}
	cause, advice := unexpectedCause(location)
	return stepRefusal(cause, step, advice, err).Error()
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
