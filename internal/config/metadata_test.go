package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The TMDB key is a secret and comes only from the environment: a config line
// naming it is refused and its value is never shown.
func TestTMDBKeyInConfigIsRefused(t *testing.T) {
	const key = "tmdb-secret-value-never-shown"
	lines := []string{
		"listen = 127.0.0.1:0",
		"database.host = 127.0.0.1",
		"database.port = 5432",
		"database.name = jellyscale",
		"database.user = jellyscale",
		"publicAddress = https://films.example.test",
		"identity.issuer = https://id.example.test",
		"identity.clientId = jellyscale",
		"identity.operatorGroup = operators",
		"metadata.tmdbKey = " + key,
	}
	path := filepath.Join(t.TempDir(), "jellyscale.conf")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Read(path)
	if err == nil {
		t.Fatal("a config holding metadata.tmdbKey was accepted")
	}
	if !strings.Contains(err.Error(), "metadata.tmdbKey") || !strings.Contains(err.Error(), "JELLYSCALE_TMDB_API_KEY") {
		t.Errorf("refusal does not name the setting and its environment variable: %v", err)
	}
	if strings.Contains(err.Error(), key) {
		t.Errorf("refusal shows the key's value: %v", err)
	}

	t.Setenv("JELLYSCALE_TMDB_API_KEY", "  from-environment  ")
	if got := TMDBKey(); got != "from-environment" {
		t.Errorf("TMDBKey() = %q, want the trimmed environment value", got)
	}
	t.Setenv("JELLYSCALE_TMDB_API_KEY", "")
	if got := TMDBKey(); got != "" {
		t.Errorf("TMDBKey() with no variable = %q, want empty", got)
	}
}

func TestMetadataLanguageDefaultsCanonicalizesAndRejectsBadValues(t *testing.T) {
	cfg, err := readWith(t)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.EffectiveMetadataLanguage(); got != DefaultMetadataLanguage || DefaultMetadataLanguage != "en-US" {
		t.Fatalf("unset EffectiveMetadataLanguage() = %q, want en-US", got)
	}
	for input, want := range map[string]string{
		"en-US": "en-US",
		"pt-br": "pt-BR",
		"FR-fr": "fr-FR",
		"JA":    "ja",
		"es":    "es",
	} {
		cfg, err := readWith(t, "metadata.language = "+input)
		if err != nil {
			t.Fatalf("%q: unexpected error: %v", input, err)
		}
		if got := cfg.EffectiveMetadataLanguage(); got != want {
			t.Errorf("%q: got %q, want %q", input, got, want)
		}
	}
	for _, bad := range []string{"eng", "en_US", "en-USA", "12-34", "english"} {
		_, err := readWith(t, "metadata.language = "+bad)
		if err == nil || !strings.Contains(err.Error(), "metadata.language") {
			t.Errorf("%q: got err %v, want metadata.language refusal", bad, err)
		}
	}
	if _, err := readWith(t, "metadata.language = en-US", "metadata.language = pt-BR"); err == nil || !strings.Contains(err.Error(), "set again") {
		t.Errorf("duplicate metadata.language: %v", err)
	}
}
