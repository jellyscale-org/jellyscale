package collection

import (
	"errors"
	"slices"
	"testing"

	"jellyscale/internal/watch"
)

// mountedProbe says which folders are network mounts; every other one is local.
func mountedProbe(network ...string) func(string) watch.Capability {
	return func(path string) watch.Capability {
		return watch.Capability{Watchable: !slices.Contains(network, path)}
	}
}

func mounted(below ...string) func(string) ([]string, error) {
	return func(string) ([]string, error) { return below, nil }
}

func TestStorageClassLooksAtTheMountsBelowALocation(t *testing.T) {
	for name, tt := range map[string]struct {
		loc  Location
		want string
	}{
		"network mounts below a local folder": {
			Location{Path: "/films", ProbeFS: mountedProbe("/films/movies", "/films/tv"), Mounts: mounted("/films/movies", "/films/tv")},
			StorageNAS,
		},
		"local and network folders together": {
			Location{Path: "/films", ProbeFS: mountedProbe("/films/tv"), Mounts: mounted("/films/disk", "/films/tv")},
			StorageNAS,
		},
		"local mounts below": {
			Location{Path: "/films", ProbeFS: mountedProbe(), Mounts: mounted("/films/disk")},
			StorageLocal,
		},
		"a mount table that can't be read": {
			Location{Path: "/films", ProbeFS: mountedProbe(), Mounts: func(string) ([]string, error) { return nil, errors.New("no table") }},
			StorageNAS,
		},
	} {
		if got := tt.loc.StorageClass(); got != tt.want {
			t.Errorf("%s: class = %q, want %q", name, got, tt.want)
		}
	}
}

func TestReadLimit(t *testing.T) {
	local := Location{Path: "/films", ProbeFS: mountedProbe(), Mounts: mounted()}
	shared := Location{Path: "/films", ProbeFS: mountedProbe("/films"), Mounts: mounted()}
	s3 := Location{Kind: "s3"}
	for name, tt := range map[string]struct {
		loc     Location
		setting string
		want    int64
	}{
		"shared storage":             {shared, "", 20_000_000},
		"shared storage, changed":    {shared, "50", 50_000_000},
		"shared storage, turned off": {shared, "off", 0},
		"local disk":                 {local, "", 0},
		"local disk, set":            {local, "5", 5_000_000},
		"object storage":             {s3, "", 0},
		"object storage, set":        {s3, "7", 7_000_000},
	} {
		if got := tt.loc.ReadLimitFor(tt.setting); got != tt.want {
			t.Errorf("%s: limit = %d, want %d", name, got, tt.want)
		}
	}
}
