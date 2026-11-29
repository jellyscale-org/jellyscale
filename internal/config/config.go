// Package config reads and checks the one configuration file an operator gives
// a role. It holds no secret: every secret comes from the environment.
package config

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Config is what the file sets. Values have passed their shape checks.
type Config struct {
	Listen        string
	PublicAddress string // Where apps and browsers reach the server.
	Database      Database
	Identity      Identity
}

// key is one setting the release knows.
type key struct {
	name     string
	required bool
	rule     string // The words a bad value is told it must have.
	valid    func(string) bool
}

func allKeys() []key {
	return slices.Concat(listenKeys(), databaseKeys(), identityKeys())
}

// secretVariables are the settings that may not be written in the file, and the
// environment variable each is read from.
var secretVariables = map[string]string{
	"database.password":     "JELLYSCALE_DATABASE_PASSWORD",
	"identity.clientSecret": "JELLYSCALE_IDENTITY_CLIENT_SECRET",
	"identity.sealKey":      "JELLYSCALE_IDENTITY_SEAL_KEY",
}

// Read reads path and checks every line. All problems are reported in one run.
func Read(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("Not started: cannot read %s: %s.", path, PlainReason(err))
	}

	known := map[string]key{}
	for _, entry := range allKeys() {
		known[entry.name] = entry
	}
	seen := map[string]int{}
	values := map[string]string{}
	var problems []string

	for index, raw := range strings.Split(string(data), "\n") {
		line := index + 1
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.Contains(trimmed, "=") {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s is not a key = value line.", line, path))
			continue
		}
		parts := strings.SplitN(trimmed, "=", 2)
		name, value := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
		if name == "" || value == "" {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s is not a key = value line.", line, path))
			continue
		}
		if variable, secret := secretVariables[name]; secret {
			problems = append(problems, fmt.Sprintf("Not started: setting %s is at line %d of %s. Remove that line and set %s in the environment instead. Its value is not shown.", name, line, path, variable))
			continue
		}
		entry, ok := known[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s sets a key this release doesn't know.", line, path))
			continue
		}
		if first, repeated := seen[name]; repeated {
			problems = append(problems, fmt.Sprintf("Not started: setting %s is set again at line %d; it was first set at line %d.", name, line, first))
			continue
		}
		seen[name] = line
		if entry.rule != "" && !entry.valid(value) {
			problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s must be %s.", name, line, path, entry.rule))
			continue
		}
		values[name] = value
	}

	for _, entry := range allKeys() {
		if entry.required {
			if _, ok := seen[entry.name]; !ok {
				problems = append(problems, fmt.Sprintf("Not started: setting %s is missing from %s.", entry.name, path))
			}
		}
	}
	_, operatorsByGroup := seen["identity.operatorGroup"]
	_, operatorsBySubject := seen["identity.operators"]
	if !operatorsByGroup && !operatorsBySubject {
		problems = append(problems, "Not started: set identity.operatorGroup or identity.operators; without one no one can be an operator.")
	}
	if len(problems) > 0 {
		return Config{}, errors.New(strings.Join(problems, "\n"))
	}

	port, _ := strconv.ParseUint(values["database.port"], 10, 16)
	tls := values["database.tls"]
	if tls == "" {
		tls = "verify-full"
	}
	return Config{
		Listen:        values["listen"],
		PublicAddress: values["publicAddress"],
		Identity:      identityFrom(values),
		Database: Database{
			Host:   values["database.host"],
			Port:   uint16(port),
			Name:   values["database.name"],
			User:   values["database.user"],
			TLS:    tls,
			CAFile: values["database.caFile"],
		},
	}, nil
}
