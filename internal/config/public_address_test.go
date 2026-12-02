package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A public address that is plain HTTP and not the server's own device is refused
// at start with the reason an operator can act on: a sign-in would cross the
// network readable, and passkeys would not work.
func TestAPlainHTTPPublicAddressOffTheMachineIsRefusedWithItsReason(t *testing.T) {
	// The existing form names the setting and its line; the reason follows what the setting must be.
	const want = "must be an https:// address with no path, query or fragment; http:// only for localhost, 127.0.0.1 or ::1, because over plain HTTP a sign-in crosses the network readable and passkeys don't work."
	for name, address := range map[string]string{
		"a host name":       "http://films.example.test",
		"a private address": "http://192.168.1.2:8096",
	} {
		lines := []string{
			"listen = 127.0.0.1:0", "database.host = 127.0.0.1", "database.port = 5432", "database.name = jellyscale",
			"database.user = jellyscale", "identity.clientId = jellyscale", "identity.operatorGroup = operators",
			"identity.issuer = https://id.example.test", "publicAddress = " + address,
		}
		path := filepath.Join(t.TempDir(), "jellyscale.conf")
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Read(path)
		if err == nil || !strings.HasPrefix(err.Error(), "Not started: setting publicAddress at line 9 of ") || !strings.HasSuffix(err.Error(), want) {
			t.Fatalf("%s: got %v, want a refusal of setting publicAddress that ends %q", name, err, want)
		}
	}
}
