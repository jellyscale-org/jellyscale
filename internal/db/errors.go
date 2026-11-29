package db

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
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
			return cannotReach(settings)
		}
		cause, advice := fixedCause(pgErr.Code)
		return stepRefusal(cause, "connecting to Postgres", advice)
	}

	message := strings.ToLower(err.Error())
	if settings.TLS != "disable" && (strings.Contains(message, "tls") || strings.Contains(message, "x509") || strings.Contains(message, "certificate")) {
		return tlsRefusal(settings)
	}
	return cannotReach(settings)
}

func cannotReach(settings Settings) error {
	return named(fmt.Sprintf("cannot reach Postgres at %s:%d. Check database.host, database.port and that Postgres is running", settings.Host, settings.Port))
}

func tlsRefusal(settings Settings) error {
	return named(fmt.Sprintf("the TLS connection to Postgres failed with database.tls set to %s. Check database.caFile and the server's certificate. The connection is not retried without TLS", settings.TLS))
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
	if strings.Contains(strings.ToLower(err.Error()), "certificate") && settings.TLS != "disable" {
		return tlsRefusal(settings)
	}
	cause, advice := unexpectedCause(handled)
	return stepRefusal(cause, "migrating the database", advice)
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
