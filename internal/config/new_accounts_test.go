package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewAccountsSeeNothing(t *testing.T) {
	base := `listen = 127.0.0.1:8080
publicAddress = https://media.example.test
database.host = db.example.test
database.port = 5432
database.name = jellyscale
database.user = jellyscale
identity.issuer = https://id.example.test
identity.clientId = jellyscale
identity.operators = op-1
`
	cases := []struct {
		name    string
		extra   string
		want    bool
		wantErr bool
	}{
		{name: "omitted defaults false", extra: "", want: false},
		{name: "explicit false", extra: "people.newAccountsSeeNothing = false\n", want: false},
		{name: "explicit true", extra: "people.newAccountsSeeNothing = true\n", want: true},
		{name: "invalid rejected", extra: "people.newAccountsSeeNothing = yes\n", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jellyscale.conf")
			if err := os.WriteFile(path, []byte(base+tc.extra), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Read(path)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "people.newAccountsSeeNothing") {
					t.Fatalf("Read() err = %v, want error naming people.newAccountsSeeNothing", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Read() unexpected err: %v", err)
			}
			if cfg.PeopleNewAccountsSeeNothing != tc.want {
				t.Fatalf("PeopleNewAccountsSeeNothing = %v, want %v", cfg.PeopleNewAccountsSeeNothing, tc.want)
			}
		})
	}
}
