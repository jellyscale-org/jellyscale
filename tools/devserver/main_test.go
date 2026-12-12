package main

import "testing"

func TestWorkerCPUQuota(t *testing.T) {
	for cores, want := range map[string]string{
		"": "", "1": "100%", "0.5": "50%", "2.72": "272%", "1.5": "150%",
		// Exact decimals: a float's 0.29*100 is 28.999999999999996, which
		// must never reach systemd as anything but 29%.
		"0.29": "29%", "2.725": "272.5%", ".5": "50%", "0.005": "0.5%", "1e-2": "1%",
	} {
		got, err := options{workerCPU: cores}.quota()
		if err != nil {
			t.Fatalf("quota(%q): %v", cores, err)
		}
		if got != want {
			t.Errorf("quota(%q) is %q, want %q", cores, got, want)
		}
	}
	for _, cores := range []string{"0", "-1", "fast", "3/2", "1.5x"} {
		set := options{workerCPU: cores}
		if _, err := set.quota(); err == nil {
			t.Errorf("quota(%q) stands, want a refusal", cores)
		}
	}
}

func TestOptionsStand(t *testing.T) {
	valid := options{workers: 2, storage: "s3", workerCPU: "1.5", workerMemory: 2700}
	if err := valid.validate(); err != nil {
		t.Fatalf("a standing set of options: %v", err)
	}
	for name, set := range map[string]options{
		"no workers":       {workers: 0, storage: "disk", workerMemory: 8192},
		"unknown storage":  {workers: 1, storage: "tape", workerMemory: 8192},
		"bad worker cpu":   {workers: 1, storage: "disk", workerCPU: "lots", workerMemory: 8192},
		"no worker memory": {workers: 1, storage: "disk"},
	} {
		if err := set.validate(); err == nil {
			t.Errorf("%s stands, want a refusal", name)
		}
	}
}
