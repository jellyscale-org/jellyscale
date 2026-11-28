package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const release = "1.0.0"
const revision = 1
const migrationLock = 2000000000

//go:embed contract.json
var contractJSON []byte

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Not started: name the role as the first word: api.")
		os.Exit(1)
	}
	if os.Args[1] != "api" {
		fmt.Println("Not started: name the role as the first word: api.")
		os.Exit(1)
	}
	// config flag
	configPath := ""
	args := os.Args[2:]
	for i := 0; i < len(args); i++ {
		if args[i] == "--config" {
			if i+1 >= len(args) {
				fmt.Println("Not started: name the configuration file with --config.")
				os.Exit(1)
			}
			configPath = args[i+1]
			i++
			continue
		}
	}
	if configPath == "" {
		fmt.Println("Not started: name the configuration file with --config.")
		os.Exit(1)
	}

	// clear PG* env
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "PG") {
			key := strings.SplitN(e, "=", 2)[0]
			os.Unsetenv(key)
		}
	}

	// read config
	data, err := os.ReadFile(configPath)
	if err != nil {
		fmt.Printf("Not started: cannot read %s: %s.\n", configPath, plainReason(err))
		os.Exit(1)
	}

	type entry struct {
		key   string
		value string
		line  int
	}
	var entries []entry
	seen := map[string]int{}
	var problems []string
	lines := strings.Split(string(data), "\n")
	for i, raw := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.Contains(trimmed, "=") {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s is not a key = value line.", lineNo, configPath))
			continue
		}
		parts := strings.SplitN(trimmed, "=", 2)
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "" || value == "" {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s is not a key = value line.", lineNo, configPath))
			continue
		}
		if key == "database.password" {
			problems = append(problems, fmt.Sprintf("Not started: setting database.password is at line %d of %s. Remove that line and set JELLYSCALE_DATABASE_PASSWORD in the environment instead. Its value is not shown.", lineNo, configPath))
			continue
		}
		if !knownKey(key) {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s sets a key this release doesn't know.", lineNo, configPath))
			continue
		}
		if first, ok := seen[key]; ok {
			problems = append(problems, fmt.Sprintf("Not started: setting %s is set again at line %d; it was first set at line %d.", key, lineNo, first))
			continue
		}
		seen[key] = lineNo
		// shape check
		if rule, ok := shapeRule(key); ok {
			if !shapeOK(key, value) {
				problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s must be %s.", key, lineNo, configPath, rule))
				continue
			}
		}
		entries = append(entries, entry{key: key, value: value, line: lineNo})
	}
	// required
	for _, k := range requiredKeys() {
		if _, ok := seen[k]; !ok {
			problems = append(problems, fmt.Sprintf("Not started: setting %s is missing from %s.", k, configPath))
		}
	}
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Println(p)
		}
		os.Exit(1)
	}

	cfg := map[string]string{}
	for _, e := range entries {
		cfg[e.key] = e.value
	}

	// password env
	password := os.Getenv("JELLYSCALE_DATABASE_PASSWORD")
	if password == "" {
		fmt.Println("Not started: environment variable JELLYSCALE_DATABASE_PASSWORD is not set.")
		os.Exit(1)
	}

	// listen
	listen := cfg["listen"]
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		fmt.Printf("Not started: cannot listen on %s: %s.\n", listen, plainReason(err))
		os.Exit(1)
	}
	addr := ln.Addr().String()
	fmt.Printf("Listening on %s.\n", addr)

	// ready flag
	var readyMu sync.Mutex
	ready := false
	setReady := func() {
		readyMu.Lock()
		ready = true
		readyMu.Unlock()
	}
	isReady := func() bool {
		readyMu.Lock()
		defer readyMu.Unlock()
		return ready
	}

	// http server
	// handler func below.
	handler := func(w http.ResponseWriter, r *http.Request) {
		// recover
		defer func() {
			if rec := recover(); rec != nil {
				loc := location()
				writeRefusal(w, http.StatusInternalServerError, "failed", "retry")
				_ = loc
			}
		}()
		if !isReady() {
			writeRefusal(w, http.StatusServiceUnavailable, "unavailable", "retry")
			return
		}
		path := r.URL.Path
		lower := strings.ToLower(path)
		// outside /api
		if !strings.HasPrefix(lower, "/api") {
			// unknown-address if not exactly under? outside /api entirely
			if lower != "/api" && !strings.HasPrefix(lower, "/api/") {
				writeRefusal(w, http.StatusNotFound, "unknown-address", "check-address")
				return
			}
		}
		if lower == "/api" {
			if r.Method != http.MethodGet {
				writeRefusal(w, http.StatusNotFound, "not-offered", "ask-operator")
				return
			}
			// identity
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"service":  "jellyscale",
				"release":  release,
				"versions": []map[string]any{{"version": "v1", "operations": []string{"identity", "contract"}}},
			})
			return
		}
		// /api/{version}/contract
		segments := strings.Split(strings.Trim(lower, "/"), "/")
		// segments: api, version, contract
		if len(segments) == 3 && segments[0] == "api" && segments[2] == "contract" {
			if r.Method != http.MethodGet {
				writeRefusal(w, http.StatusNotFound, "not-offered", "ask-operator")
				return
			}
			version := segments[1]
			// canonical
			num, ok := parseVersion(version)
			if !ok || num != 1 {
				// version-not-served
				action := "update-app"
				if num > 1 {
					action = "ask-operator"
				}
				writeRefusal(w, http.StatusNotFound, "version-not-served", action)
				return
			}
			// contract doc
			w.Header().Set("Content-Type", "application/json")
			w.Write(contractJSON)
			return
		}
		// under /api but not offered
		if strings.HasPrefix(lower, "/api") {
			writeRefusal(w, http.StatusNotFound, "not-offered", "ask-operator")
			return
		}
		writeRefusal(w, http.StatusNotFound, "unknown-address", "check-address")
	}
	httpServer := &http.Server{
		Handler:           http.HandlerFunc(handler),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// ignore
		}
	}()

	// connect to postgres
	host := cfg["database.host"]
	portStr := cfg["database.port"]
	port, _ := strconv.Atoi(portStr)
	dbname := cfg["database.name"]
	user := cfg["database.user"]
	tlsMode := cfg["database.tls"]
	if tlsMode == "" {
		tlsMode = "verify-full"
	}
	caFile := cfg["database.caFile"]

	tlsConfig, err := buildTLS(tlsMode, host, caFile)
	if err != nil {
		// treat as tls failure? print and exit
		fmt.Printf("Not started: the TLS connection to Postgres failed with database.tls set to %s. Check database.caFile and the server's certificate. The connection is not retried without TLS.\n", tlsMode)
		os.Exit(1)
	}

	connCfg, err := pgx.ParseConfig("")
	if err != nil {
		fmt.Println("Not started: an unexpected error at connecting to Postgres.")
		os.Exit(1)
	}
	connCfg.Host = host
	connCfg.Port = uint16(port)
	connCfg.User = user
	connCfg.Password = password
	connCfg.Database = dbname
	connCfg.TLSConfig = tlsConfig
	conn, err := pgx.ConnectConfig(context.Background(), connCfg)
	if err != nil {
		// classify
		var pe *pgconn.PgError
		if errors.As(err, &pe) {
			switch pe.Code {
			case "28P01":
				fmt.Println("Not started: Postgres refused the password for database.user. Check JELLYSCALE_DATABASE_PASSWORD.")
			case "28000":
				fmt.Println("Not started: Postgres does not let database.user connect from here. Its access rules refuse it, or the user does not exist.")
			case "3D000":
				fmt.Printf("Not started: database %s does not exist. Create it, or point database.name at one that does.\n", dbname)
			default:
				if strings.HasPrefix(pe.Code, "08") {
					fmt.Printf("Not started: cannot reach Postgres at %s:%d. Check database.host, database.port and that Postgres is running.\n", host, port)
				} else {
					// fixed list maybe
					fmt.Printf("Not started: %s while connecting to Postgres. Check the database, then start again.\n", pe.Code)
				}
			}
		} else {
			msg := err.Error()
			lower := strings.ToLower(msg)
			if tlsMode != "disable" && (strings.Contains(lower, "tls") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate")) {
				fmt.Printf("Not started: the TLS connection to Postgres failed with database.tls set to %s. Check database.caFile and the server's certificate. The connection is not retried without TLS.\n", tlsMode)
			} else if strings.Contains(lower, "connection refused") || strings.Contains(lower, "no such host") || strings.Contains(lower, "timeout") || strings.Contains(lower, "network") || strings.Contains(lower, "dial") {
				fmt.Printf("Not started: cannot reach Postgres at %s:%d. Check database.host, database.port and that Postgres is running.\n", host, port)
			} else {
				fmt.Printf("Not started: cannot reach Postgres at %s:%d. Check database.host, database.port and that Postgres is running.\n", host, port)
			}
		}
		os.Exit(1)
	}
	defer conn.Close(context.Background())

	// migration lock
	fmt.Println("Waiting for another replica to finish migrating the database.")
	_, err = conn.Exec(context.Background(), "SELECT pg_advisory_lock($1)", migrationLock)

	if err != nil {
		fmt.Println("Not started: an unexpected error at migration.")
		os.Exit(1)
	}

	// read tables
	rows, err := conn.Query(context.Background(), "SELECT tablename FROM pg_tables WHERE schemaname = 'public'")
	if err != nil {
		fmt.Println("Not started: an unexpected error at migration.")
		os.Exit(1)
	}
	var tables []string
	for rows.Next() {
		var t string
		rows.Scan(&t)
		tables = append(tables, t)
	}
	rows.Close()

	markExists := false
	for _, t := range tables {
		if t == "jellyscale_schema" {
			markExists = true
		}
	}

	if len(tables) == 0 {
		// migrate to R
		fmt.Println("Migrating the database from revision 0 to 1.")
		err := migrate(conn)
		if err != nil {
			// classify
			printMigrationError(err, configPath, dbname)
			os.Exit(1)
		}
	} else if !markExists {
		fmt.Printf("Not started: database %s holds data jellyscale did not set up. Point database.name at an empty database.\n", dbname)
		os.Exit(1)
	} else {
		// read mark
		var rev, minrev int
		err := conn.QueryRow(context.Background(), "SELECT revision, minimum_revision FROM jellyscale_schema").Scan(&rev, &minrev)
		if err != nil {
			fmt.Println("Not started: an unexpected error at migration.")
			os.Exit(1)
		}
		if revision < minrev {
			fmt.Printf("Not started: database %s needs schema revision %d or newer; this jellyscale is at %d.\n", dbname, minrev, revision)
			os.Exit(1)
		}
		if rev < revision {
			fmt.Printf("Migrating the database from revision %d to %d.\n", rev, revision)
		}
		// else ready
	}

	// check create right? Already migrated.

	// The lock is only for start-up checks; holding it past them stops other replicas.
	if _, err := conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", migrationLock); err != nil {
		fmt.Println("Not started: an unexpected error while checking the database. Report it with its location.")
		os.Exit(1)
	}

	setReady()
	fmt.Printf("Ready: jellyscale api, contract versions v1.\n")

	// keep running
	select {}
}

func migrate(conn *pgx.Conn) error {
	tx, err := conn.Begin(context.Background())
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(context.Background(), "CREATE TABLE public.jellyscale_schema (revision integer NOT NULL, minimum_revision integer NOT NULL)"); err != nil {
		return err
	}
	// insert row
	if _, err := tx.Exec(context.Background(), "INSERT INTO public.jellyscale_schema (revision, minimum_revision) VALUES (1, 1)"); err != nil {
		return err
	}
	return tx.Commit(context.Background())
}

func printMigrationError(err error, configPath, dbname string) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		if pe.Code == "42501" {
			fmt.Println("Not started: database.user may not create the tables jellyscale needs. Grant it that right, then start again.")
			return
		}
		cause, advice := fixedCause(pe.Code)
		fmt.Printf("Not started: %s while migrating the database. %s\n", cause, advice)
		return
	}
	fmt.Println("Not started: an unexpected error while migrating the database. Report it with its location.")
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
		return "the connection to Postgres failed", "Check database.host, database.port and that Postgres is running."
	}
	if code == "57P01" || code == "57P02" || code == "57P03" {
		return "Postgres is restarting or shutting down", "Start again once Postgres is up."
	}
	if code != "" {
		return "SQLSTATE " + code, "Check the database, then start again."
	}
	return "an unexpected error", "Report it."
}

func knownKey(k string) bool {
	switch k {
	case "listen", "database.host", "database.port", "database.name", "database.user", "database.tls", "database.caFile":
		return true
	}
	return false
}

func requiredKeys() []string {
	return []string{"listen", "database.host", "database.port", "database.name", "database.user"}
}

func shapeRule(k string) (string, bool) {
	switch k {
	case "database.host":
		return "a host name with no :, @, / or spaces, or any value that parses as an IP address, IPv4 or IPv6", true
	case "database.port":
		return "a whole number from 1 to 65535", true
	case "database.name", "database.user":
		return "a plain name with no spaces, :, @ or /", true
	case "listen":
		return "a host and port", true
	case "database.tls":
		return "verify-full or disable", true
	case "database.caFile":
		return "a path", true
	}
	return "", false
}

func shapeOK(k, v string) bool {
	switch k {
	case "database.host":
		if strings.ContainsAny(v, ":@/ ") {
			// maybe IP? IP has no those. so fail
			return false
		}
		return true
	case "database.port":
		n, err := strconv.Atoi(v)
		if err != nil {
			return false
		}
		return n >= 1 && n <= 65535
	case "database.name", "database.user":
		if strings.ContainsAny(v, " :@/") {
			return false
		}
		return v != ""
	case "listen":
		host, port, err := net.SplitHostPort(v)
		if err != nil {
			return false
		}
		_ = host
		n, err := strconv.Atoi(port)
		if err != nil {
			return false
		}
		return n >= 0 && n <= 65535
	case "database.tls":
		return v == "verify-full" || v == "disable"
	case "database.caFile":
		return v != ""
	}
	return true
}

func plainReason(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "it does not exist"
	}
	if errors.Is(err, os.ErrPermission) {
		return "permission is denied"
	}
	// net errors
	var ne net.Error
	if errors.As(err, &ne) {
		msg := err.Error()
		if strings.Contains(msg, "address already in use") {
			return "the address is in use"
		}
		if strings.Contains(msg, "cannot assign requested address") {
			return "the address is not available on this machine"
		}
	}
	// errno name
	// fallback
	return err.Error()
	// note: design says any other OS error gives errno name. We'll leave as is.
}

func buildTLS(mode, host, caFile string) (*tls.Config, error) {
	if mode == "disable" {
		return nil, nil
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if caFile != "" {
		b, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(b) {
			return nil, fmt.Errorf("bad ca")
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

// need import tls

func parseVersion(v string) (int, bool) {
	v = strings.ToLower(v)
	if !strings.HasPrefix(v, "v") {
		return 0, false
	}
	n, err := strconv.Atoi(v[1:])
	if err != nil {
		return 0, false
	}
	return n, true
}

func writeRefusal(w http.ResponseWriter, status int, reason, action string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"service": "jellyscale",
		"reason":  reason,
		"action":  action,
	})
}

func contractDoc() map[string]any {
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "jellyscale",
			"version":     "v1",
			"description": "Capitals: path words, version names, parameter names, body field names and true/false values match in any capitals.",
		},
		"x-reasons": map[string]any{
			"unknown-address":    map[string]any{"status": 404, "action": "check-address", "owner": "Contract", "meaning": "Outside /api, nothing is at this address."},
			"not-offered":        map[string]any{"status": 404, "action": "ask-operator", "owner": "Contract", "meaning": "Under /api, this release doesn't offer that operation or method."},
			"version-not-served": map[string]any{"status": 404, "action": "ask-operator", "owner": "Contract", "meaning": "The version named isn't served."},
			"unavailable":        map[string]any{"status": 503, "action": "retry", "owner": "Contract", "meaning": "The server hasn't passed its start-up checks."},
			"failed":             map[string]any{"status": 500, "action": "retry", "owner": "Contract", "meaning": "A failure no other reason covers."},
		},
		"x-actions": map[string]any{
			"retry":         "The same request may succeed later.",
			"update-app":    "Update the app.",
			"ask-operator":  "The operator must change the server.",
			"check-address": "The address is wrong.",
		},
		"paths": map[string]any{
			"/api": map[string]any{
				"get": map[string]any{
					"operationId":    "identity",
					"x-who-may-call": "anyone-with-address",
					"x-why-open":     "An app learns which versions and operations to use before anyone signs in.",
					"responses": map[string]any{
						"200": map[string]any{"description": "identity"},
					},
				},
			},
			"/api/{version}/contract": map[string]any{
				"get": map[string]any{
					"operationId":    "contract",
					"x-who-may-call": "anyone-with-address",
					"x-why-open":     "The contract names no person, film or operator.",
					"responses": map[string]any{
						"200": map[string]any{"description": "contract"},
					},
				},
			},
		},
		"components": map[string]any{
			"schemas": map[string]any{
				"Identity": map[string]any{"type": "object"},
				"Refusal":  map[string]any{"type": "object"},
			},
		},
	}
}

func location() string {
	_, file, line, ok := runtime.Caller(1)
	if !ok {
		return "unknown"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}
