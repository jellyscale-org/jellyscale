//go:build integration

package main_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// configRow is one wrong configuration, and what the server must say of it.
type configRow struct {
	name       string
	lines      []string // The configuration file. nil: the settings of the check's database.
	args       []string // The command line. nil: api --config {file}.
	noPassword bool     // The password variable is left unset.
	secret     string   // A value the message must never show, besides the database's password.
	want       []string // Fragments the message must contain. {file} is the configuration's path.
}

// A wrong configuration is named, with what and where, and the server starts nothing:
// it exits, touches no database and shows no secret.
func TestBadConfigurationIsNamedAndStartsNothing(t *testing.T) {
	db := servertest.NewDatabase(t)
	good := servertest.Settings(t, db, "127.0.0.1:0")
	secret := "config-value-" + servertest.RandomHex(t, 8)
	held := servertest.HoldAddress(t)
	rows := []configRow{
		{
			name:  "a missing setting is named",
			lines: servertest.WithoutLine(good, 3),
			want:  []string{"setting database.name is missing from {file}"},
		},
		{
			name:  "an unknown setting is named by its line",
			lines: servertest.WithAppended(good, "databse.host = 127.0.0.1"),
			want:  []string{"line 11 of {file}"},
		},
		{
			name:  "a setting given twice is named with both lines",
			lines: servertest.WithAppended(good, "listen = 127.0.0.1:0"),
			want:  []string{"setting listen is set again at line 11", "first set at line 1"},
		},
		{
			name:   "a value of the wrong shape is named and never shown",
			lines:  servertest.WithLine(good, 2, "database.port = "+secret),
			secret: secret,
			want:   []string{"setting database.port at line 3 of {file}"},
		},
		{
			name:   "a password in the file is refused and its value not shown",
			lines:  servertest.WithAppended(good, "database.password = "+secret),
			secret: secret,
			want:   []string{"setting database.password is at line 11 of {file}", "JELLYSCALE_DATABASE_PASSWORD"},
		},
		{
			name:       "a missing password variable is named",
			lines:      good,
			noPassword: true,
			want:       []string{"environment variable JELLYSCALE_DATABASE_PASSWORD is not set"},
		},
		{
			name:  "every problem is reported in one run",
			lines: servertest.WithAppended(servertest.WithoutLine(good, 3), "databse.host = 127.0.0.1"),
			want:  []string{"setting database.name is missing", "line 10 of {file}"},
		},
		{
			name:   "a mistyped password key is named by its line, its value not shown",
			lines:  servertest.WithAppended(good, "database.pasword = "+secret),
			secret: secret,
			want:   []string{"line 11 of {file}"},
		},
		{
			name:   "a connection URL as the host is refused and not shown",
			lines:  servertest.WithLine(good, 1, "database.host = postgres://jellyscale:"+secret+"@127.0.0.1/films"),
			secret: secret,
			want:   []string{"setting database.host at line 2 of {file}"},
		},
		{
			name:  "a missing role is named",
			lines: good,
			args:  []string{"--config", "{file}"},
			want:  []string{"name the role as the first word: api"},
		},
		{
			name:  "a missing configuration file is named",
			lines: good,
			args:  []string{"api"},
			want:  []string{"name the configuration file with --config"},
		},
		{
			name:  "a listen address in use is named",
			lines: servertest.WithLine(good, 0, "listen = "+held),
			want:  []string{"cannot listen on " + held, "the address is in use"},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			path := servertest.ConfigFile(t, row.lines)
			env := servertest.Env(db.Password)
			if row.noPassword {
				env = servertest.Env("")
			}
			args := row.args
			if args == nil {
				args = []string{"api", "--config", path}
			}
			p := servertest.Start(t, env, servertest.Expand(args, path)...)
			if code := p.ExitCode(t); code == 0 {
				t.Errorf("the server exited 0 with a wrong configuration")
			}
			out := p.Out().String()
			if !strings.Contains(out, servertest.RefusedLine) {
				t.Errorf("the output does not say it did not start: %s", out)
			}
			for _, fragment := range row.want {
				if !strings.Contains(out, strings.ReplaceAll(fragment, "{file}", path)) {
					t.Errorf("the output does not name %q:\n%s", fragment, out)
				}
			}
			for _, value := range []string{db.Password, row.secret} {
				if value != "" && strings.Contains(out, value) {
					t.Errorf("the output shows a secret:\n%s", out)
				}
			}
			if strings.Contains(out, servertest.ReadyLine) {
				t.Errorf("the server reported ready:\n%s", out)
			}
			if got := servertest.TablesIn(t, db.Name); len(got) != 0 {
				t.Errorf("a server that did not start set up the database: tables %v", got)
			}
		})
	}
}

// postgresRow is one wrong Postgres, and what the server must say of it.
type postgresRow struct {
	name     string
	lines    []string
	password string   // The password the server is given. Empty: the database's own.
	exists   bool     // Whether the database the configuration names exists.
	forbid   []string // Values the message must never show.
	want     []string
}

// A wrong Postgres is named with what and where, without its secret, and the server
// starts nothing: no table is made and it never reports ready.
func TestWrongPostgresIsNamedWithoutItsSecretAndStartsNothing(t *testing.T) {
	db := servertest.NewDatabase(t)
	good := servertest.Settings(t, db, "127.0.0.1:0")
	wrongPassword := "wrong-password-" + servertest.RandomHex(t, 8)
	otherUser, otherPassword := servertest.NewRole(t)
	missing := "missing_database_" + servertest.RandomHex(t, 6)
	closed := servertest.ClosedPort(t)
	rows := []postgresRow{
		{
			name:   "an unreachable Postgres is named by its address",
			lines:  servertest.WithLine(good, 2, fmt.Sprintf("database.port = %d", closed)),
			exists: true,
			want:   []string{fmt.Sprintf("cannot reach Postgres at 127.0.0.1:%d", closed)},
		},
		{
			name:     "a refused password is named by its variable, never shown",
			lines:    good,
			password: wrongPassword,
			exists:   true,
			forbid:   []string{wrongPassword, db.Password},
			want:     []string{"Postgres refused the password for database.user", "JELLYSCALE_DATABASE_PASSWORD"},
		},
		{
			name:   "a database that does not exist is named",
			lines:  servertest.WithLine(good, 3, "database.name = "+missing),
			exists: false,
			want:   []string{"database " + missing + " does not exist"},
		},
		{
			name:     "a user who may not create tables is named",
			lines:    servertest.WithLine(good, 4, "database.user = "+otherUser),
			password: otherPassword,
			exists:   true,
			forbid:   []string{otherPassword},
			want:     []string{"database.user may not create the tables jellyscale needs"},
		},
		{
			name:   "a failed TLS connection is named, and Postgres is not tried without TLS",
			lines:  servertest.WithoutLine(good, 5),
			exists: true,
			want:   []string{"the TLS connection to Postgres failed with database.tls set to verify-full"},
		},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			password := row.password
			if password == "" {
				password = db.Password
			}
			p := servertest.Start(t, servertest.Env(password), "api", "--config", servertest.ConfigFile(t, row.lines))
			if code := p.ExitCode(t); code == 0 {
				t.Errorf("the server exited 0 with a wrong Postgres")
			}
			out := p.Out().String()
			if !strings.Contains(out, servertest.RefusedLine) {
				t.Errorf("the output does not say it did not start:\n%s", out)
			}
			for _, fragment := range row.want {
				if !strings.Contains(out, fragment) {
					t.Errorf("the output does not name %q:\n%s", fragment, out)
				}
			}
			for _, value := range row.forbid {
				if strings.Contains(out, value) {
					t.Errorf("the output shows a secret:\n%s", out)
				}
			}
			if strings.Contains(out, servertest.ReadyLine) {
				t.Errorf("the server reported ready:\n%s", out)
			}
			if row.exists {
				if got := servertest.TablesIn(t, db.Name); len(got) != 0 {
					t.Errorf("a server that did not start set up the database: tables %v", got)
				}
			}
		})
	}
}

// Only the configuration tells the server where Postgres is. The PG* variables that
// libpq and pgx read are not its settings.
func TestPostgresEnvironmentVariablesAreIgnored(t *testing.T) {
	db := servertest.NewDatabase(t)
	env := servertest.Env(db.Password,
		"PGHOST=nonexistent.invalid",
		"PGPORT=1",
		"PGUSER=nobody",
		"PGPASSWORD=wrong",
		"PGDATABASE=not_this_database",
		"PGSSLMODE=require",
		"PGPASSFILE=/nonexistent/ignored-pgpass",
		"PGSERVICE=no_such_service",
		"PGTARGETSESSIONATTRS=standby",
		"PGOPTIONS=-c default_transaction_read_only=on",
	)
	_, base := servertest.Serve(t, env, servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0")))
	if res := servertest.Get(t, base, "/api"); res.Status != http.StatusOK {
		t.Errorf("GET /api: status %d, want 200: %s", res.Status, res.Body)
	}
	if !servertest.MarkExists(t, db.Name) {
		t.Errorf("the mark is not in the configured database %s", db.Name)
	}
}
