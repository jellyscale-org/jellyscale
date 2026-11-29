//go:build integration

package main_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// One location check answers a local folder and both object stores the
// integration tier starts, each by its own name, the same way.
func TestLocationCheckAnswersALocalFolderAndBothObjectStores(t *testing.T) {
	stores := map[string]*url.URL{}
	for _, entry := range testenv.S3(t) {
		name, uri, _ := strings.Cut(entry, "=")
		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = parsed
	}
	seaweed, garage := stores["seaweedfs"], stores["garage"]
	if seaweed == nil || garage == nil {
		t.Fatalf("the integration tier started %d object stores; want seaweedfs and garage", len(stores))
	}
	prefix := fmt.Sprintf("location-check-%d", time.Now().UnixNano())
	lines := append(baseLines(), diskLines("films", t.TempDir())...)
	lines = append(lines,
		"location.seaweedfs.kind = s3",
		"location.seaweedfs.endpoint = "+seaweed.Query().Get("endpoint"),
		"location.seaweedfs.bucket = "+seaweed.Host,
		"location.seaweedfs.region = seaweed",
		"location.seaweedfs.prefix = "+prefix,
		"location.garage.kind = s3",
		"location.garage.endpoint = "+garage.Query().Get("endpoint"),
		"location.garage.bucket = "+garage.Host,
		"location.garage.region = "+garage.Query().Get("region"),
		"location.garage.prefix = "+prefix,
		"made.location = garage",
	)
	env := locationEnv(
		"JELLYSCALE_LOCATION_SEAWEEDFS_ACCESS_KEY_ID="+seaweed.Query().Get("key"),
		"JELLYSCALE_LOCATION_SEAWEEDFS_SECRET_ACCESS_KEY="+seaweed.Query().Get("secret"),
		"JELLYSCALE_LOCATION_GARAGE_ACCESS_KEY_ID="+garage.Query().Get("key"),
		"JELLYSCALE_LOCATION_GARAGE_SECRET_ACCESS_KEY="+garage.Query().Get("secret"),
	)
	code, out := runJellyscale(t, env, "location", "check", "--config", servertest.ConfigFile(t, lines))
	if code != 0 {
		t.Errorf("the check of a folder and two object stores did not pass (exit %d):\n%s", code, out)
	}
	for _, want := range []string{"Location films answers.", "Location seaweedfs answers.", "Location garage answers."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
}
