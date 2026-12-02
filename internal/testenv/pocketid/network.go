package pocketid

import (
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// addressTentative is the kernel's flag (IFA_F_TENTATIVE) of an IPv6 address
// it is still checking for a duplicate, and has not yet announced.
const addressTentative = 0x40

// AwaitHostNetwork returns once the host's end of the container's network has
// its address, about 2 s after a start. A browser that is running when the
// address arrives sees the machine's network change, and Chromium then fails
// every request that is waiting for a connection (net::ERR_NETWORK_CHANGED), so
// a page loads only some of its scripts.
func (provider *Provider) AwaitHostNetwork(t *testing.T) {
	t.Helper()
	out, err := exec.Command("docker", "exec", provider.name, "cat", "/sys/class/net/eth0/iflink").Output()
	if err != nil {
		t.Fatalf("which host interface PocketID's container has: %v", err)
	}
	index, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("which host interface PocketID's container has: %v", err)
	}
	// With Docker in a VM or a user's own network namespace, or without IPv6 on
	// the interface, no address arrives where the browser runs.
	host, err := net.InterfaceByIndex(index)
	if err != nil {
		return
	}
	disabled, err := os.ReadFile("/proc/sys/net/ipv6/conf/" + host.Name + "/disable_ipv6")
	if err != nil || strings.TrimSpace(string(disabled)) == "1" {
		return
	}
	deadline := time.Now().Add(30 * time.Second) // Only ends a hang.
	for !addressSettled(t, index) {
		if time.Now().After(deadline) {
			t.Fatalf("the host interface %s of PocketID's container got no address within 30s", host.Name)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// addressSettled reports whether the interface has an IPv6 address, and none
// that is still tentative.
func addressSettled(t *testing.T, index int) bool {
	t.Helper()
	table, err := os.ReadFile("/proc/net/if_inet6")
	if err != nil {
		t.Fatal(err)
	}
	var flags []uint64
	// Each line is: address, interface index, prefix length, scope, flags, name; numbers in hex.
	for line := range strings.Lines(string(table)) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		at, atErr := strconv.ParseUint(fields[1], 16, 32)
		value, valueErr := strconv.ParseUint(fields[4], 16, 32)
		if atErr == nil && valueErr == nil && at == uint64(index) {
			flags = append(flags, value)
		}
	}
	return len(flags) > 0 && !slices.ContainsFunc(flags, func(value uint64) bool { return value&addressTentative != 0 })
}
