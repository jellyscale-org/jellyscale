package config

import "testing"

// A database host may be an IPv6 address: the colons are part of the address,
// not a separator a configuration would reject.
func TestIPv6HostIsAValidHost(t *testing.T) {
	var host func(string) bool
	for _, entry := range databaseKeys() {
		if entry.name == "database.host" {
			host = entry.valid
		}
	}
	if host == nil {
		t.Fatal("no rule for database.host")
	}
	for _, value := range []string{"::1", "2001:db8::5", "127.0.0.1", "postgres.example"} {
		if !host(value) {
			t.Errorf("host %q was refused", value)
		}
	}
	for _, value := range []string{"postgres://user@host/films", "host name", "host/name", "user@host"} {
		if host(value) {
			t.Errorf("host %q was accepted", value)
		}
	}
}
