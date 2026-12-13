package deploy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The example metrics NetworkPolicy: port 9091 from a monitoring namespace
// only, never the client port, and never part of the default install.
func TestMetricsNetworkPolicyExample(t *testing.T) {
	raw, err := os.ReadFile("networkpolicy-metrics.yaml")
	if err != nil {
		t.Fatalf("read the example policy: %v", err)
	}
	policy := string(raw)

	for _, want := range []string{
		"apiVersion: networking.k8s.io/v1",
		"kind: NetworkPolicy",
		"name: jellyscale-metrics",
		"namespace: jellyscale",
		"app.kubernetes.io/component",
		"- api",
		"- stream",
		"- worker",
		"- Ingress",
		"namespaceSelector:",
		"kubernetes.io/metadata.name: monitoring",
		"port: 9091",
	} {
		if !strings.Contains(policy, want) {
			t.Errorf("the example policy does not contain %q", want)
		}
	}
	for _, unwanted := range []string{"8420", "Egress", "podSelector: {}"} {
		if strings.Contains(policy, unwanted) {
			t.Errorf("the example policy contains %q", unwanted)
		}
	}

	// Opt-in only: no kustomization may pull the example in by default.
	err = filepath.WalkDir("kustomize", func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != "kustomization.yaml" {
			return nil
		}
		kustomization, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(kustomization), "networkpolicy-metrics") {
			t.Errorf("%s references the example policy; it must stay opt-in", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the kustomize install: %v", err)
	}

	docsRaw, err := os.ReadFile(filepath.Join("..", "docs", "operating", "installing.md"))
	if err != nil {
		t.Fatalf("read the install docs: %v", err)
	}
	docs := string(docsRaw)
	for _, want := range []string{
		"networkpolicy-metrics.yaml",
		"kubernetes.io/metadata.name",
		"monitoring",
		"opt-in",
		"CNI",
		"metricsListen",
	} {
		if !strings.Contains(docs, want) {
			t.Errorf("the install docs do not mention %q next to the metrics warning", want)
		}
	}
}
