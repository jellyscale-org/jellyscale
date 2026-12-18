package mediatool_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"jellyscale/internal/mediatool"
)

// runCommandScript starts sh through Command and waits for its check to pass.
// The scripts write nothing, so a failure never prints the child's environment.
func runCommandScript(t *testing.T, script string) error {
	t.Helper()
	cmd := mediatool.Command(context.Background(), "sh", "-c", script)
	if err := mediatool.Start(cmd); err != nil {
		t.Fatal(err)
	}
	return cmd.Wait()
}

func unsetEnvForTest(t *testing.T, name string) {
	t.Helper()
	old, wasSet := os.LookupEnv(name)
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if wasSet {
			os.Setenv(name, old) //nolint:errcheck
			return
		}
		os.Unsetenv(name) //nolint:errcheck
	})
}

func TestAMediaToolGetsNoneOfTheWorkersSecrets(t *testing.T) {
	t.Setenv("JELLYSCALE_DATABASE_PASSWORD", "sentinel-database-password")
	t.Setenv("JELLYSCALE_TMDB_API_KEY", "sentinel-tmdb-key")
	t.Setenv("JELLYSCALE_IDENTITY_CLIENT_SECRET", "sentinel-client-secret")
	t.Setenv("JELLYSCALE_S3_SECRET_KEY", "sentinel-s3-secret")
	t.Setenv("UNRELATED_WORKER_SECRET", "sentinel-unrelated-secret")
	script := `if [ -n "${JELLYSCALE_DATABASE_PASSWORD+x}" ] ||
		[ -n "${JELLYSCALE_TMDB_API_KEY+x}" ] ||
		[ -n "${JELLYSCALE_IDENTITY_CLIENT_SECRET+x}" ] ||
		[ -n "${JELLYSCALE_S3_SECRET_KEY+x}" ] ||
		[ -n "${UNRELATED_WORKER_SECRET+x}" ]; then exit 1; fi`
	if err := runCommandScript(t, script); err != nil {
		t.Fatalf("the child inherited a worker secret: %v", err)
	}
}

func TestAMediaToolKeepsTheVariablesItNeeds(t *testing.T) {
	names := []string{
		"PATH",
		"HOME",
		"TMPDIR", "TMP", "TEMP",
		"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "LC_NUMERIC", "LC_TIME",
		"FONTCONFIG_FILE", "FONTCONFIG_PATH", "FONTCONFIG_SYSROOT",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR",
		"LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH",
	}
	checks := []string{`test -n "${PATH}"`}
	for _, name := range names {
		if name == "PATH" {
			continue
		}
		value := "sentinel-" + strings.ToLower(name)
		t.Setenv(name, value)
		checks = append(checks, `test "${`+name+`}" = "`+value+`"`)
	}
	if err := runCommandScript(t, strings.Join(checks, " && ")); err != nil {
		t.Fatalf("the child lacked a variable it needs: %v", err)
	}
}

func TestAMediaToolKeepsAnAllowlistedEmptyVariableEmpty(t *testing.T) {
	t.Setenv("LANG", "")
	if err := runCommandScript(t, `test "${LANG+x}" = x && test -z "$LANG"`); err != nil {
		t.Fatalf("an empty allowlisted variable was not kept empty: %v", err)
	}
}

func TestAMediaToolLeavesAnAbsentAllowlistedVariableAbsent(t *testing.T) {
	unsetEnvForTest(t, "LIBVA_DRIVER_NAME")
	if err := runCommandScript(t, `test -z "${LIBVA_DRIVER_NAME+x}"`); err != nil {
		t.Fatalf("an absent allowlisted variable was set in the child: %v", err)
	}
}
