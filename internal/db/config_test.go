package db

import (
	"maps"
	"testing"
)

// The pool takes its connection from the settings alone. A library default or
// a fallback host would silently connect to a database nobody configured.
func TestConnectionConfigHasNoLibraryDefaults(t *testing.T) {
	t.Setenv("PGHOST", "nonexistent.invalid")
	t.Setenv("PGPORT", "1")
	t.Setenv("PGUSER", "nobody")
	t.Setenv("PGDATABASE", "not_this_one")
	t.Setenv("PGPASSWORD", "wrong")
	t.Setenv("PGSSLMODE", "prefer")
	t.Setenv("PGOPTIONS", "-c default_transaction_read_only=on")

	settings := Settings{
		Host:     "db.example",
		Port:     5433,
		Name:     "films",
		User:     "viewer",
		Password: "the-configured-password",
		TLS:      "verify-full",
	}
	config, err := configFrom(settings)
	if err != nil {
		t.Fatal(err)
	}
	connection := config.ConnConfig
	if connection.Host != settings.Host || connection.Port != settings.Port {
		t.Errorf("address is %s:%d, want %s:%d", connection.Host, connection.Port, settings.Host, settings.Port)
	}
	if connection.User != settings.User || connection.Database != settings.Name || connection.Password != settings.Password {
		t.Errorf("login is %s/%s with password %q, want the settings", connection.User, connection.Database, connection.Password)
	}
	if len(connection.Fallbacks) != 0 {
		t.Errorf("connection has %d fallbacks, want none", len(connection.Fallbacks))
	}
	if own := map[string]string{"idle_in_transaction_session_timeout": "5s"}; !maps.Equal(connection.RuntimeParams, own) {
		t.Errorf("connection has runtime parameters %v, want only the server's own %v", connection.RuntimeParams, own)
	}
	if connection.TLSConfig == nil || connection.TLSConfig.ServerName != settings.Host {
		t.Errorf("TLS does not verify the configured host: %v", connection.TLSConfig)
	}

	settings.TLS = "disable"
	config, err = configFrom(settings)
	if err != nil {
		t.Fatal(err)
	}
	if config.ConnConfig.TLSConfig != nil {
		t.Error("TLS is on with database.tls = disable")
	}
	if len(config.ConnConfig.Fallbacks) != 0 {
		t.Errorf("disabled TLS left %d fallbacks, want none", len(config.ConnConfig.Fallbacks))
	}
}
