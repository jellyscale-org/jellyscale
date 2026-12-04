package main

import (
	"encoding/base64"
	"fmt"
	"log"
	"log/slog"
	"os"

	"jellyscale/internal/config"
	"jellyscale/internal/safelog"
)

// main only dispatches to a role or an operator command. Each one lives in its
// own file and owns its own start-up checks.
func main() {
	setDefaultLogger(false)
	switch {
	case len(os.Args) >= 2 && os.Args[1] == "api":
		runAPI(os.Args[2:])
	case len(os.Args) >= 2 && os.Args[1] == "worker":
		runWorker(os.Args[2:])
	case len(os.Args) >= 3 && os.Args[1] == "scan" && os.Args[2] == "request":
		runScanRequest(os.Args[3:])
	case len(os.Args) >= 3 && os.Args[1] == "scan" && os.Args[2] == "report":
		runScanReport(os.Args[3:])
	case len(os.Args) >= 2 && os.Args[1] == "account":
		runAccount(os.Args[2:])
	case len(os.Args) >= 3 && os.Args[1] == "location" && os.Args[2] == "check":
		runLocationCheck(os.Args[3:])
	default:
		fmt.Println("Not started: name the role as the first word: api or worker.")
		os.Exit(1)
	}
}

// setDefaultLogger installs jellyscale's JSON slog handler and routes the
// standard log package (and any http.Server using it) through serverErrors.
func setDefaultLogger(detailed bool, secrets ...string) {
	slog.SetDefault(slog.New(safelog.Handler(os.Stdout, detailed, secrets...)))
	log.SetOutput(serverErrors{})
	log.SetFlags(0)
}

// configureLogs turns detailed logs on or off from the configuration file and
// registers the configured secrets to redact from every log line.
func configureLogs(cfg config.Config, secrets ...string) {
	setDefaultLogger(cfg.Logs.Detailed, secrets...)
}

func sealKeySecrets(sealKey []byte) []string {
	if len(sealKey) == 0 {
		return nil
	}
	return []string{base64.RawURLEncoding.EncodeToString(sealKey), string(sealKey)}
}

func locationSecrets(credentials map[string]config.Credentials) []string {
	secrets := make([]string, 0, len(credentials)*2)
	for _, cred := range credentials {
		secrets = append(secrets, cred.AccessKeyID, cred.SecretAccessKey)
	}
	return secrets
}
