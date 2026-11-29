package config

import (
	"net"
	"strconv"
)

func listenKeys() []key {
	return []key{{
		name:     "listen",
		required: true,
		rule:     "a host and port",
		valid:    validListen,
	}}
}

func validListen(value string) bool {
	_, port, err := net.SplitHostPort(value)
	if err != nil {
		return false
	}
	number, err := strconv.Atoi(port)
	return err == nil && number >= 0 && number <= 65535
}
