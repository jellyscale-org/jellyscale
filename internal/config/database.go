package config

import (
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
)

// Database is the connection the file sets. The password is not from the file.
type Database struct {
	Host   string
	Port   uint16
	Name   string
	User   string
	TLS    string
	CAFile string
}

func databaseKeys() []key {
	return []key{
		{
			name:     "database.host",
			required: true,
			rule:     "a host name with no :, @, / or spaces, or any value that parses as an IP address, IPv4 or IPv6",
			valid:    validHost,
		},
		{
			name:     "database.port",
			required: true,
			rule:     "a whole number from 1 to 65535",
			valid:    validPort,
		},
		{
			name:     "database.name",
			required: true,
			rule:     "a plain name with no spaces, :, @ or /",
			valid:    validName,
		},
		{
			name:     "database.user",
			required: true,
			rule:     "a plain name with no spaces, :, @ or /",
			valid:    validName,
		},
		{name: "database.tls", rule: "verify-full or disable", valid: validTLS},
		{name: "database.caFile", rule: "a path", valid: validPath},
	}
}

// validHost accepts a plain host name or any IP address, IPv6 included: the
// colons in a literal address are not part of a connection URL here.
func validHost(value string) bool {
	if net.ParseIP(value) != nil {
		return true
	}
	return !strings.ContainsAny(value, ":@/ ")
}

func validPort(value string) bool {
	number, err := strconv.Atoi(value)
	return err == nil && number >= 1 && number <= 65535
}

func validName(value string) bool {
	return value != "" && !strings.ContainsAny(value, " :@/")
}

func validTLS(value string) bool {
	return value == "verify-full" || value == "disable"
}

func validPath(value string) bool {
	return value != ""
}

// Password is the one secret, taken only from the environment.
func Password() (string, error) {
	password := os.Getenv("JELLYSCALE_DATABASE_PASSWORD")
	if password == "" {
		return "", errors.New("Not started: environment variable JELLYSCALE_DATABASE_PASSWORD is not set.")
	}
	return password, nil
}
