package deploy_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The example metrics NetworkPolicy: port 9091 from a monitoring namespace
// only, every other declared port still open, and never part of the default
// install. Applying it must change nothing except who may reach 9091.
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
		"name: jellyscale-client",
		"port: 8420",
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
	for _, unwanted := range []string{"Egress", "podSelector: {}"} {
		if strings.Contains(policy, unwanted) {
			t.Errorf("the example policy contains %q", unwanted)
		}
	}

	// Every container port the reference install declares, other than the
	// metrics port, must stay allowed from anywhere: once a policy selects
	// a pod, ingress it does not allow is denied, so leaving one out would
	// cut off traffic the install allows today (client port, probes).
	declaredPorts := map[int]bool{}
	err = filepath.WalkDir("kustomize", func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			return nil
		}
		manifest, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, line := range strings.Split(string(manifest), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "containerPort:") {
				continue
			}
			declaredPort, parseErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "containerPort:")))
			if parseErr != nil {
				return parseErr
			}
			declaredPorts[declaredPort] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the kustomize install ports: %v", err)
	}
	if len(declaredPorts) == 0 {
		t.Fatal("the kustomize install declares no container ports")
	}

	// Group the example's ingress rules (one list item each) by whether
	// they name a source: no from: allows every source.
	anywherePorts := map[int]bool{}
	monitoringPorts := map[int]bool{}
	var rulePorts []int
	ruleHasFrom := false
	ruleFromMonitoring := false
	ruleOpen := false
	flushRule := func() {
		if !ruleOpen {
			return
		}
		for _, rulePort := range rulePorts {
			switch {
			case !ruleHasFrom:
				anywherePorts[rulePort] = true
			case ruleFromMonitoring:
				monitoringPorts[rulePort] = true
			}
		}
		rulePorts = nil
		ruleHasFrom = false
		ruleFromMonitoring = false
		ruleOpen = false
	}
	for _, line := range strings.Split(policy, "\n") {
		if line == "---" {
			flushRule()
			continue
		}
		if strings.HasPrefix(line, "    - ") {
			flushRule()
			ruleOpen = true
		}
		if !ruleOpen {
			continue
		}
		if strings.Contains(line, "from:") {
			ruleHasFrom = true
		}
		if strings.Contains(line, "kubernetes.io/metadata.name: monitoring") {
			ruleFromMonitoring = true
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "port:") {
			rulePort, parseErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(trimmed, "port:")))
			if parseErr != nil {
				t.Fatalf("parse a port in the example policy: %v", parseErr)
			}
			rulePorts = append(rulePorts, rulePort)
		}
	}
	flushRule()

	for declaredPort := range declaredPorts {
		if declaredPort == 9091 {
			continue
		}
		if !anywherePorts[declaredPort] {
			t.Errorf("declared port %d is not allowed from anywhere, so applying the example would cut it off", declaredPort)
		}
	}
	if !monitoringPorts[9091] {
		t.Errorf("port 9091 is not allowed from the monitoring namespace")
	}
	if anywherePorts[9091] {
		t.Errorf("port 9091 is allowed from anywhere")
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
		"8420",
	} {
		if !strings.Contains(docs, want) {
			t.Errorf("the install docs do not mention %q next to the metrics warning", want)
		}
	}
}
