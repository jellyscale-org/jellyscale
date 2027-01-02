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
	"time"

	"jellyscale/internal/spec"
)

// DefaultScanInterval is how often scheduled scans run across the cluster when
// scan.interval is not set in the configuration file.
const DefaultScanInterval = 15 * time.Minute

// DefaultMetadataLanguage is the BCP 47 language tag sent to TMDB when
// metadata.language is not set in the configuration file.
const DefaultMetadataLanguage = "en-US"

// Config is what the file sets. Values have passed their shape checks.
type Config struct {
	Listen string
	// MetricsListen is where /metrics is served, on a listener of its own;
	// off (nothing is served) where the file does not set it.
	MetricsListen string
	PublicAddress string // Where apps and browsers reach the server.
	Database      Database
	Identity      Identity
	// Locations are in the order the file first names them. Made is the name of
	// the one for what the server makes; the others are for films.
	Locations []Location
	Made      string
	// MadeBudget is the made location's storage budget in bytes, from
	// made.budget (whole MiB); 0 where not set. Required when any films
	// location sets prepare.
	MadeBudget int64
	// WorkerMemory and WorkerScratch are a worker's memory and scratch space in bytes, from worker.memory and
	// worker.scratch (whole MiB); 0 where not set.
	WorkerMemory, WorkerScratch int64
	// WorkerCores is what a worker holds, in reference cores, from worker.cores; 0 where not set, and the worker then
	// counts its CPUs at the speed it probes them.
	WorkerCores float64
	// PlaybackAccountLimit is the most live playbacks one account may hold at
	// once, from playback.accountLimit; 0 where not set, and then there is no
	// account limit.
	PlaybackAccountLimit int
	// PlaybackMaxPicture is the largest picture any Play may deliver, from
	// playback.maxPicture; zero where not set, and then there is no limit.
	PlaybackMaxPicture spec.Box
	// PeopleProfileLimit is the most people (profiles) one account may hold, from
	// people.profileLimit; 0 where not set, and then the people domain's default
	// applies.
	PeopleProfileLimit int
	// PeopleNewAccountsSeeNothing starts newly created accounts unapproved so
	// they see nothing until an operator approves them, from
	// people.newAccountsSeeNothing.
	PeopleNewAccountsSeeNothing bool
	// ScanInterval is how often scheduled scans run across the cluster, from
	// scan.interval; 0 with ScanIntervalOff false means use DefaultScanInterval.
	ScanInterval time.Duration
	// ScanIntervalOff is true when scan.interval is set to off.
	ScanIntervalOff bool
	// MetadataLanguage is the preferred BCP 47 language tag for TMDB metadata
	// and titles, from metadata.language; empty uses DefaultMetadataLanguage.
	MetadataLanguage string
}

// EffectiveMetadataLanguage returns the configured metadata language tag, or
// DefaultMetadataLanguage when unset.
func (cfg Config) EffectiveMetadataLanguage() string {
	if cfg.MetadataLanguage != "" {
		return cfg.MetadataLanguage
	}
	return DefaultMetadataLanguage
}

// EffectiveScanInterval returns the scheduled scan interval and whether
// scheduled scans are enabled.
func (cfg Config) EffectiveScanInterval() (time.Duration, bool) {
	if cfg.ScanIntervalOff {
		return 0, false
	}
	if cfg.ScanInterval > 0 {
		return cfg.ScanInterval, true
	}
	return DefaultScanInterval, true
}

// key is one setting the release knows.
type key struct {
	name     string
	required bool
	rule     string // The words a bad value is told it must have.
	valid    func(string) bool
}

func allKeys() []key {
	return slices.Concat(listenKeys(), databaseKeys(), identityKeys(), []key{{name: madeKey}, mebibytes(madeBudgetKey), mebibytes("worker.memory"), mebibytes("worker.scratch"), coresKey, accountLimitKey, maxPictureKey, profileLimitKey, newAccountsSeeNothingKey, scanIntervalKey, metadataLanguageKey})
}

var metadataLanguageKey = key{name: "metadata.language", rule: "an ISO 639-1 language tag such as en-US or pt-BR", valid: validMetadataLanguage}

func validMetadataLanguage(raw string) bool {
	if len(raw) == 2 {
		return isASCIIAlpha(raw[0]) && isASCIIAlpha(raw[1])
	}
	if len(raw) == 5 && raw[2] == '-' {
		return isASCIIAlpha(raw[0]) && isASCIIAlpha(raw[1]) && isASCIIAlpha(raw[3]) && isASCIIAlpha(raw[4])
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func canonicalMetadataLanguage(raw string) string {
	if len(raw) == 2 {
		return strings.ToLower(raw)
	}
	if len(raw) == 5 && raw[2] == '-' {
		return strings.ToLower(raw[:2]) + "-" + strings.ToUpper(raw[3:])
	}
	return ""
}

const (
	minScanInterval = time.Second
	maxScanInterval = 7 * 24 * time.Hour
)

// scanIntervalKey is scan.interval: off, or a Go duration between 1s and 168h.
var scanIntervalKey = key{name: "scan.interval", rule: "off or a duration between 1s and 168h, such as 15m or 1h", valid: func(v string) bool {
	if v == "off" {
		return true
	}
	d, err := time.ParseDuration(v)
	return err == nil && d >= minScanInterval && d <= maxScanInterval
}}

func scanIntervalOf(value string) (interval time.Duration, off bool) {
	if value == "off" {
		return 0, true
	}
	if value == "" {
		return 0, false
	}
	d, _ := time.ParseDuration(value)
	return d, false
}

// profileLimitKey is people.profileLimit, a whole number of people above 0, bounded to 32 bits as accountLimitKey is.
var profileLimitKey = key{name: "people.profileLimit", rule: "a whole number of people above 0", valid: func(v string) bool {
	n, err := strconv.ParseInt(v, 10, 32)
	return err == nil && n > 0
}}

// newAccountsSeeNothingKey is people.newAccountsSeeNothing, true or false.
var newAccountsSeeNothingKey = key{name: "people.newAccountsSeeNothing", rule: "true or false", valid: func(v string) bool {
	return v == "true" || v == "false"
}}

// accountLimitKey is playback.accountLimit, a whole number of playbacks above 0. The 32-bit bound keeps the value an int on
// every platform.
var accountLimitKey = key{name: "playback.accountLimit", rule: "a whole number of playbacks above 0", valid: func(v string) bool {
	n, err := strconv.ParseInt(v, 10, 32)
	return err == nil && n > 0
}}

// maxPictureKey is playback.maxPicture, the largest picture as WIDTHxHEIGHT.
var maxPictureKey = key{name: "playback.maxPicture", rule: "a width and a height above 0 as WIDTHxHEIGHT, for example 1920x1080", valid: func(v string) bool {
	box := boxOf(v)
	return box.Width > 0 && box.Height > 0
}}

// boxOf is a WIDTHxHEIGHT value, zero where it is none.
func boxOf(value string) spec.Box {
	width, height, _ := strings.Cut(value, "x")
	w, widthErr := strconv.ParseInt(width, 10, 32)
	h, heightErr := strconv.ParseInt(height, 10, 32)
	if widthErr != nil || heightErr != nil {
		return spec.Box{}
	}
	return spec.Box{Width: int(w), Height: int(h)}
}

// mebibytes is a key set as a whole number of MiB above 0.
func mebibytes(name string) key {
	return key{name: name, rule: "a whole number of MiB above 0", valid: func(v string) bool {
		n, err := strconv.ParseInt(v, 10, 64)
		return err == nil && n > 0 && n < 1<<40
	}}
}

// coresKey is worker.cores, a number of reference cores above 0.
var coresKey = key{name: "worker.cores", rule: "a number of reference cores above 0, such as 2.5", valid: func(v string) bool {
	n, err := strconv.ParseFloat(v, 64)
	return err == nil && n > 0 && n < 1<<20 // ParseFloat reads NaN and Inf, which no comparison here passes.
}}

// coresOf is worker.cores's value, or 0 where it is not set.
func coresOf(value string) float64 {
	n, _ := strconv.ParseFloat(value, 64)
	return n
}

// bytesOf is a mebibytes key's value in bytes, or 0 where it is not set.
func bytesOf(value string) int64 {
	n, _ := strconv.ParseInt(value, 10, 64)
	return n << 20
}

// secretVariables are the settings that may not be written in the file, and the
// environment variable each is read from.
var secretVariables = map[string]string{
	"database.password":     "JELLYSCALE_DATABASE_PASSWORD",
	"identity.clientSecret": "JELLYSCALE_IDENTITY_CLIENT_SECRET",
	"identity.sealKey":      "JELLYSCALE_IDENTITY_SEAL_KEY",
	"metadata.tmdbKey":      "JELLYSCALE_TMDB_API_KEY",
	"discovery.hintToken":   "JELLYSCALE_DISCOVERY_HINT_TOKEN",
}

// MinDiscoveryHintTokenLen is the minimum length required when
// JELLYSCALE_DISCOVERY_HINT_TOKEN is configured.
const MinDiscoveryHintTokenLen = 32

// TMDBKey is the operator's TMDB credential, taken only from the environment.
// Empty leaves metadata enrichment off.
func TMDBKey() string {
	return strings.TrimSpace(os.Getenv("JELLYSCALE_TMDB_API_KEY"))
}

// DiscoveryHintToken returns the operator's dedicated remote watcher hint
// credential from JELLYSCALE_DISCOVERY_HINT_TOKEN. Unset or empty leaves the
// remote discovery endpoint disabled.
func DiscoveryHintToken() (string, error) {
	raw, ok := os.LookupEnv("JELLYSCALE_DISCOVERY_HINT_TOKEN")
	if !ok || raw == "" {
		return "", nil
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", errors.New("Not started: environment variable JELLYSCALE_DISCOVERY_HINT_TOKEN must contain only visible ASCII characters without whitespace. Its value is not shown.")
	}
	if len(raw) < MinDiscoveryHintTokenLen {
		return "", fmt.Errorf("Not started: environment variable JELLYSCALE_DISCOVERY_HINT_TOKEN must be at least %d characters. Its value is not shown.", MinDiscoveryHintTokenLen)
	}
	return raw, nil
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
	var locationNames, problems []string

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
		location, isLocation := "", false
		if !ok {
			entry, location, isLocation = locationSetting(name)
			ok = isLocation
		}
		if isLocation && !locationName.MatchString(location) {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s names a location with other than 1 to 16 lowercase letters and digits, starting with a letter.", line, path))
			continue
		}
		if !ok {
			problems = append(problems, fmt.Sprintf("Not started: line %d of %s sets a key this release doesn't know.", line, path))
			continue
		}
		if first, repeated := seen[name]; repeated {
			problems = append(problems, fmt.Sprintf("Not started: setting %s is set again at line %d; it was first set at line %d.", name, line, first))
			continue
		}
		seen[name] = line
		if isLocation && !slices.Contains(locationNames, location) {
			locationNames = append(locationNames, location)
		}
		if entry.rule != "" && !entry.valid(value) {
			problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s must be %s.", name, line, path, entry.rule))
			continue
		}
		values[name] = value
	}

	for _, entry := range allKeys() {
		if entry.required {
			if _, ok := seen[entry.name]; !ok {
				problems = append(problems, missing(entry.name, path))
			}
		}
	}
	problems = append(problems, identityProblems(seen)...)
	problems = append(problems, listenProblems(path, seen, values)...)
	locations, locationProblems := readLocations(path, locationNames, seen, values)
	problems = append(problems, locationProblems...)
	if len(problems) > 0 {
		return Config{}, errors.New(strings.Join(problems, "\n"))
	}

	port, _ := strconv.ParseUint(values["database.port"], 10, 16)
	accountLimit, _ := strconv.ParseInt(values[accountLimitKey.name], 10, 32)
	profileLimit, _ := strconv.ParseInt(values[profileLimitKey.name], 10, 32)
	scanInterval, scanIntervalOff := scanIntervalOf(values[scanIntervalKey.name])
	tls := values["database.tls"]
	if tls == "" {
		tls = "verify-full"
	}
	return Config{
		Listen:        values["listen"],
		MetricsListen: values["metricsListen"],
		PublicAddress: values["publicAddress"],
		Identity:      identityFrom(values),
		Locations:     locations,
		Made:          values[madeKey],
		MadeBudget:    bytesOf(values[madeBudgetKey]),
		WorkerMemory:  bytesOf(values["worker.memory"]),
		WorkerScratch: bytesOf(values["worker.scratch"]),
		WorkerCores:   coresOf(values["worker.cores"]),
		Database: Database{
			Host:   values["database.host"],
			Port:   uint16(port),
			Name:   values["database.name"],
			User:   values["database.user"],
			TLS:    tls,
			CAFile: values["database.caFile"],
		},
		PlaybackAccountLimit:        int(accountLimit),
		PlaybackMaxPicture:          boxOf(values[maxPictureKey.name]),
		PeopleProfileLimit:          int(profileLimit),
		PeopleNewAccountsSeeNothing: values[newAccountsSeeNothingKey.name] == "true",
		ScanInterval:                scanInterval,
		ScanIntervalOff:             scanIntervalOff,
		MetadataLanguage:            canonicalMetadataLanguage(values[metadataLanguageKey.name]),
	}, nil
}
