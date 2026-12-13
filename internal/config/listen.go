package config

import (
	"fmt"
	"net"
	"strconv"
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
// the same port (0 excepted, it takes a free one each) on the same host, where
// an empty or unspecified host binds every interface. Hostnames are not
// resolved.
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
	if firstHost == secondHost || firstHost == "" || secondHost == "" {
		return true
	}
	firstIP, secondIP := net.ParseIP(firstHost), net.ParseIP(secondHost)
	if firstIP == nil || secondIP == nil {
		return false
	}
	return firstIP.Equal(secondIP) || firstIP.IsUnspecified() || secondIP.IsUnspecified()
}
