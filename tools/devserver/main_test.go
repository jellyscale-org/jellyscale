package main

import "testing"

func TestWorkerCPUQuota(t *testing.T) {
	for cores, want := range map[string]string{"": "", "1": "100%", "0.5": "50%", "2.72": "272%", "1.5": "150%"} {
		got, err := options{workerCPU: cores}.quota()
		if err != nil {
			t.Fatalf("quota(%q): %v", cores, err)
		}
		if got != want {
			t.Errorf("quota(%q) is %q, want %q", cores, got, want)
		}
	}
	for _, cores := range []string{"0", "-1", "fast"} {
		set := options{workerCPU: cores}
		if _, err := set.quota(); err == nil {
			t.Errorf("quota(%q) stands, want a refusal", cores)
		}
	}
}

func TestOptionsStand(t *testing.T) {
	valid := options{workers: 2, storage: "s3", workerCPU: "1.5"}
	if err := valid.validate(); err != nil {
		t.Fatalf("a standing set of options: %v", err)
	}
	for name, set := range map[string]options{
		"no workers":      {workers: 0, storage: "disk"},
		"unknown storage": {workers: 1, storage: "tape"},
		"bad worker cpu":  {workers: 1, storage: "disk", workerCPU: "lots"},
	} {
		if err := set.validate(); err == nil {
			t.Errorf("%s stands, want a refusal", name)
		}
	}
}
