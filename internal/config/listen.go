package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

func listenKeys() []key {
	return []key{
		{
			name:     "listen",
			required: true,
			rule:     "a host and port",
			valid:    validListen,
		},
		{name: "metricsListen", rule: "a host and port", valid: validListen},
	}
}

func validListen(value string) bool {
	_, port, err := net.SplitHostPort(value)
	if err != nil {
		return false
	}
	number, err := strconv.Atoi(port)
	return err == nil && number >= 0 && number <= 65535
}

// listenProblems is what no single line can say: the metrics address must not
// be the client address, or /metrics would ride the client-facing port. seen
// has each setting's line, values those that passed their shape checks.
func listenProblems(path string, seen map[string]int, values map[string]string) []string {
	metrics, ok := values["metricsListen"]
	if !ok || !sameAddress(values["listen"], metrics) {
		return nil
	}
	return []string{fmt.Sprintf("Not started: setting metricsListen at line %d of %s must differ from listen: /metrics never shares the client address.", seen["metricsListen"], path)}
}

// sameAddress says whether two host:port addresses would bind the same socket:
// the same port (0 excepted, it takes a free one each) on an address the other
// covers. An empty or unspecified host covers every address, and a hostname
// covers every address it resolves to, so aliases of one address (localhost
// is 127.0.0.1 and ::1, 127.1 is 127.0.0.1) count as the same address. A host
// that does not resolve is compared as written, and only the same host counts
// then.
func sameAddress(first, second string) bool {
	firstHost, firstPort, firstErr := net.SplitHostPort(first)
	secondHost, secondPort, secondErr := net.SplitHostPort(second)
	if firstErr != nil || secondErr != nil {
		return first == second
	}
	firstNumber, secondNumber := 0, 0
	firstNumber, firstErr = strconv.Atoi(firstPort)
	secondNumber, secondErr = strconv.Atoi(secondPort)
	if firstErr != nil || secondErr != nil || firstNumber != secondNumber || firstNumber == 0 {
		return false
	}
	if firstHost == "" || secondHost == "" {
		return true
	}
	firstIPs, firstKnown := resolvedIPs(firstHost)
	secondIPs, secondKnown := resolvedIPs(secondHost)
	if !firstKnown || !secondKnown {
		return strings.EqualFold(firstHost, secondHost)
	}
	for _, firstIP := range firstIPs {
		for _, secondIP := range secondIPs {
			if firstIP.IsUnspecified() || secondIP.IsUnspecified() || firstIP.Equal(secondIP) {
				return true
			}
		}
	}
	return false
}

// resolvedIPs is every address host names: itself where host is an IP, or
// every address it resolves to where it is a name. The second result is false
// where host resolves to no address the resolver can name.
func resolvedIPs(host string) ([]net.IP, bool) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, true
	}
	names, err := net.LookupHost(host)
	if err != nil {
		return nil, false
	}
	ips := make([]net.IP, 0, len(names))
	for _, name := range names {
		// A result may carry its zone (fe80::1%eth0); the address is compared.
		address, _, _ := strings.Cut(name, "%")
		if ip := net.ParseIP(address); ip != nil {
			ips = append(ips, ip)
		}
	}
	return ips, len(ips) > 0
}
