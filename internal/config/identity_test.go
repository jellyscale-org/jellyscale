package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What a person types and the server's secret never travel over plain HTTP off
// the machine, and someone must be able to be an operator.
func TestSignInSettingsAreCheckedAtStart(t *testing.T) {
	base := []string{
		"listen = 127.0.0.1:0",
		"database.host = 127.0.0.1",
		"database.port = 5432",
		"database.name = jellyscale",
		"database.user = jellyscale",
		"identity.clientId = jellyscale",
	}
	cases := []struct {
		name  string
		lines []string
		want  string // Empty: the configuration is accepted.
	}{
		{"https", []string{"publicAddress = https://films.example.test", "identity.issuer = https://id.example.test/realms/home", "identity.operators = one,two"}, ""},
		{"loopback http", []string{"publicAddress = http://[::1]:8096", "identity.issuer = http://localhost:1411", "identity.operatorGroup = operators"}, ""},
		{"plain http", []string{"publicAddress = http://films.example.test", "identity.issuer = https://id.example.test", "identity.operatorGroup = operators"}, "setting publicAddress at line 7"},
		{"a public address with a path", []string{"publicAddress = https://films.example.test/", "identity.issuer = https://id.example.test", "identity.operatorGroup = operators"}, "setting publicAddress at line 7"},
		{"a plain http provider", []string{"publicAddress = https://films.example.test", "identity.issuer = http://192.168.1.2", "identity.operatorGroup = operators"}, "setting identity.issuer at line 8"},
		{"an empty operator", []string{"publicAddress = https://films.example.test", "identity.issuer = https://id.example.test", "identity.operators = one,,two"}, "setting identity.operators at line 9"},
		{"no way to be an operator", []string{"publicAddress = https://films.example.test", "identity.issuer = https://id.example.test"}, "set identity.operatorGroup or identity.operators"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jellyscale.conf")
			lines := strings.Join(append(append([]string{}, base...), item.lines...), "\n")
			if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Read(path)
			if item.want == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if item.want != "" && (err == nil || !strings.Contains(err.Error(), item.want)) {
				t.Fatalf("got %v, want a refusal naming %q", err, item.want)
			}
		})
	}
}
