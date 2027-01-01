package config

import (
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Location is a place films are kept, or the place for what the server makes: a
// folder, or a bucket of object storage. It holds no secret.
type Location struct {
	Name     string
	Kind     string // disk or s3
	Path     string // disk
	Endpoint string // s3, as are the three below.
	Bucket   string
	Region   string
	Prefix   string
	// Prepare is a comma-separated list of prepared rendition targets for a films location ("1080p",
	// "4k-hdr", or both) and "" (the default) for one that prepares none.
	Prepare string
	// Watch controls local filesystem watching for a films location ("auto", "on", or "off");
	// "" defaults to "auto".
	Watch string
	// PrepareSubtitles controls proactive background subtitle preparation for a
	// films location ("auto", "on", or "off"); "" defaults to "auto".
	PrepareSubtitles string
	// ChapterPictures controls the pictures of chapters for a films location
	// ("auto", "on", or "off"); "" defaults to "auto".
	ChapterPictures string
	// BackgroundReadLimit is how fast background work may read whole films from
	// a films location: a number of MB/s, "off", or empty for the default.
	BackgroundReadLimit string
}

// Credentials are the key pair of one object-storage location, which is sent
// only to that location's endpoint.
type Credentials struct{ AccessKeyID, SecretAccessKey string }

const (
	locationPrefix = "location."
	madeKey        = "made.location"
	madeBudgetKey  = "made.budget"
)

// locationAttributes are the settings a location has, in the order they are reported.
var locationAttributes = []struct {
	name     string
	kind     string // The kind that takes it; "" for both.
	optional bool
	rule     string
	valid    func(string) bool
}{
	{name: "kind", rule: "disk or s3", valid: func(value string) bool { return value == "disk" || value == "s3" }},
	{name: "path", kind: "disk", rule: "an absolute path with no empty, . or .. part and no trailing /", valid: validFolder},
	{name: "endpoint", kind: "s3", rule: "https:// or http://, a host and an optional port, and nothing else. Credentials go in the environment; the value is not shown", valid: validEndpoint},
	{name: "bucket", kind: "s3", rule: "3 to 63 lowercase letters, digits, - or ., starting and ending with a letter or digit", valid: bucketName.MatchString},
	{name: "region", kind: "s3", rule: "1 to 32 lowercase letters, digits or -", valid: regionName.MatchString},
	{name: "prefix", kind: "s3", optional: true, rule: "parts joined by /, none empty, . or ..; no leading or trailing /", valid: validPrefix},
	{name: "prepare", optional: true, rule: "1080p, 4k-hdr, or both separated by a comma with no spaces", valid: validPrepare},
	{name: "prepareSubtitles", optional: true, rule: "auto, on or off", valid: validWatch},
	{name: "chapterPictures", optional: true, rule: "auto, on or off", valid: validWatch},
	{name: "watch", optional: true, rule: "auto, on or off", valid: validWatch},
	{name: "backgroundReadLimit", optional: true, rule: "off, or a whole number of MB/s from 1 to 100000", valid: validReadLimit},
}

var (
	locationName = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)
	bucketName   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionName   = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
)

func validFolder(value string) bool {
	return filepath.IsAbs(value) && filepath.Clean(value) == value && value != "/"
}

func validPrefix(value string) bool { return value != "." && fs.ValidPath(value) }

// validPrepare accepts "1080p", "4k-hdr", or both separated by a comma with no
// spaces and no duplicates.
func validPrepare(value string) bool {
	parts := strings.Split(value, ",")
	if len(parts) > 2 {
		return false
	}
	seen := map[string]bool{}
	for _, part := range parts {
		if (part != "1080p" && part != "4k-hdr") || seen[part] {
			return false
		}
		seen[part] = true
	}
	return true
}

func validWatch(value string) bool {
	return value == "auto" || value == "on" || value == "off"
}

func validReadLimit(value string) bool {
	megabytes, err := strconv.Atoi(value)
	return value == "off" || err == nil && strconv.Itoa(megabytes) == value && megabytes >= 1 && megabytes <= 100_000
}

// EffectiveWatch returns the location's configured watch mode ("auto", "on", or "off").
func (location Location) EffectiveWatch() string {
	if location.Watch == "" {
		return "auto"
	}
	return location.Watch
}

// EffectivePrepareSubtitles returns the location's configured proactive subtitle
// preparation mode ("auto", "on", or "off").
func (location Location) EffectivePrepareSubtitles() string {
	if location.PrepareSubtitles == "" {
		return "auto"
	}
	return location.PrepareSubtitles
}

// MakesChapterPictures reports whether the location's chapters get pictures.
// Unset or "auto", those on disk or a share do and those in object storage do
// not, where every read is paid for.
func (location Location) MakesChapterPictures() bool {
	return location.ChapterPictures == "on" || location.ChapterPictures != "off" && location.Kind == "disk"
}

// PreparesTarget reports whether location opts in to preparing target ("1080p" or "4k-hdr").
func (location Location) PreparesTarget(target string) bool {
	if location.Prepare == "" {
		return false
	}
	return slices.Contains(strings.Split(location.Prepare, ","), target)
}

func validEndpoint(value string) bool {
	rest, secure := strings.CutPrefix(value, "https://")
	if !secure {
		var plain bool
		if rest, plain = strings.CutPrefix(value, "http://"); !plain {
			return false
		}
	}
	if strings.ContainsAny(rest, "/?#@") {
		return false
	}
	if bracketed, found := strings.CutPrefix(rest, "["); found {
		address, port, closed := strings.Cut(bracketed, "]")
		return closed && strings.Contains(address, ":") && net.ParseIP(address) != nil &&
			(port == "" || strings.HasPrefix(port, ":") && validPort(port[1:]))
	}
	host, port, hasPort := strings.Cut(rest, ":")
	return host != "" && validHost(host) && (!hasPort || validPort(port))
}

// splitLocationKey splits a location.<name>.<attribute> key.
func splitLocationKey(setting string) (name, attribute string, ok bool) {
	rest, ok := strings.CutPrefix(setting, locationPrefix)
	dot := strings.LastIndex(rest, ".")
	if !ok || dot < 0 {
		return "", "", false
	}
	return rest[:dot], rest[dot+1:], true
}

// locationSetting is the key for a setting of a location, if it is one.
func locationSetting(setting string) (entry key, name string, ok bool) {
	name, attribute, isLocation := splitLocationKey(setting)
	if !isLocation {
		return key{}, "", false
	}
	for _, known := range locationAttributes {
		if known.name == attribute {
			return key{name: setting, rule: known.rule, valid: known.valid}, name, true
		}
	}
	return key{}, "", false
}

// readLocations puts together the locations the file declares and checks what
// no single line can. A file that declares none passes: a role that uses
// locations refuses it. seen has each setting's line, and values those that
// passed their shape checks.
func readLocations(path string, names []string, seen map[string]int, values map[string]string) (locations []Location, problems []string) {
	for _, name := range names {
		prefix := locationPrefix + name + "."
		if _, ok := seen[prefix+"kind"]; !ok {
			problems = append(problems, missing(prefix+"kind", path))
		}
		kind := values[prefix+"kind"]
		for _, attribute := range locationAttributes {
			setting := prefix + attribute.name
			line, set := seen[setting]
			applies := attribute.kind == "" || attribute.kind == kind
			switch {
			case kind == "" || attribute.name == "kind":
			case set && !applies:
				problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s does not apply to a %s location.", setting, line, path, kind))
			case !set && applies && !attribute.optional:
				problems = append(problems, missing(setting, path))
			}
		}
		locations = append(locations, Location{
			Name: name, Kind: kind, Path: values[prefix+"path"], Endpoint: values[prefix+"endpoint"],
			Bucket: values[prefix+"bucket"], Region: values[prefix+"region"], Prefix: values[prefix+"prefix"],
			Prepare: values[prefix+"prepare"], Watch: values[prefix+"watch"], PrepareSubtitles: values[prefix+"prepareSubtitles"],
			BackgroundReadLimit: values[prefix+"backgroundReadLimit"], ChapterPictures: values[prefix+"chapterPictures"],
		})
		if kind == "s3" && values[prefix+"watch"] == "on" {
			problems = append(problems, fmt.Sprintf("Not started: setting %swatch at line %d of %s cannot be on for an s3 location.", prefix, seen[prefix+"watch"], path))
		}
	}
	line, set := seen[madeKey]
	if len(names) == 0 && !set {
		return nil, problems
	}
	made := values[madeKey]
	switch {
	case !set:
		problems = append(problems, missing(madeKey, path))
	case !slices.Contains(names, made):
		problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s must name a declared location.", madeKey, line, path))
	}
	if line, set := seen[locationPrefix+made+".prepare"]; set && made != "" {
		problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s applies only to a location for films, and %s is the made location.",
			locationPrefix+made+".prepare", line, path, made))
	}
	if line, set := seen[locationPrefix+made+".watch"]; set && made != "" {
		problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s applies only to a location for films, and %s is the made location.",
			locationPrefix+made+".watch", line, path, made))
	}
	if line, set := seen[locationPrefix+made+".prepareSubtitles"]; set && made != "" {
		problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s applies only to a location for films, and %s is the made location.",
			locationPrefix+made+".prepareSubtitles", line, path, made))
	}
	if line, set := seen[locationPrefix+made+".chapterPictures"]; set && made != "" {
		problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s applies only to a location for films, and %s is the made location.",
			locationPrefix+made+".chapterPictures", line, path, made))
	}
	if line, set := seen[locationPrefix+made+".backgroundReadLimit"]; set && made != "" {
		problems = append(problems, fmt.Sprintf("Not started: setting %s at line %d of %s applies only to a location for films, and %s is the made location.",
			locationPrefix+made+".backgroundReadLimit", line, path, made))
	}
	if slices.ContainsFunc(locations, func(loc Location) bool { return loc.Name != made && loc.Prepare != "" }) {
		if _, hasBudget := seen[madeBudgetKey]; !hasBudget {
			problems = append(problems, fmt.Sprintf("Not started: setting %s is missing from %s (required when a films location sets prepare; set a whole number of MiB above 0).",
				madeBudgetKey, path))
		}
	}
	if !slices.ContainsFunc(names, func(name string) bool { return name != made }) {
		problems = append(problems, noFilmsLocation)
	}
	return locations, problems
}

const noFilmsLocation = "Not started: declare a location for films, other than the one made.location names."

// NoLocations is why a role that uses locations refuses a file that declares none.
func NoLocations(path string) []string {
	return []string{missing(madeKey, path), noFilmsLocation}
}

func missing(setting, path string) string {
	return fmt.Sprintf("Not started: setting %s is missing from %s.", setting, path)
}

// LocationCredentials reads each object-storage location's pair from the
// environment, the only place one comes from.
func LocationCredentials(locations []Location) (found map[string]Credentials, problems []string) {
	found = map[string]Credentials{}
	for _, location := range locations {
		if location.Kind != "s3" {
			continue
		}
		read := func(suffix string) string {
			variable := "JELLYSCALE_LOCATION_" + strings.ToUpper(location.Name) + "_" + suffix
			value := os.Getenv(variable)
			if value == "" {
				problems = append(problems, fmt.Sprintf("Not started: environment variable %s is not set; location %s needs it.", variable, location.Name))
			}
			return value
		}
		found[location.Name] = Credentials{AccessKeyID: read("ACCESS_KEY_ID"), SecretAccessKey: read("SECRET_ACCESS_KEY")}
	}
	return found, problems
}

// overlapBound is how long the disk has to say what the folders are.
const overlapBound = 10 * time.Second

// Overlaps refuses two locations that would reach each other's files.
func Overlaps(locations []Location) (problems []string) {
	folders := identify(locations)
	for position, first := range locations {
		for _, second := range locations[position+1:] {
			if overlap(first, second, folders) {
				problems = append(problems, fmt.Sprintf("Not started: location %s and location %s overlap. Give each its own folder or bucket.", first.Name, second.Name))
			}
		}
	}
	return problems
}

func overlap(first, second Location, folders map[string]folder) bool {
	if first.Kind != second.Kind {
		return false
	}
	if first.Kind == "disk" {
		return folders[first.Path].within(second.Path, folders[second.Path]) ||
			folders[second.Path].within(first.Path, folders[first.Path])
	}
	inside := func(inner, outer string) bool {
		return outer == "" || inner == outer || strings.HasPrefix(inner, outer+"/")
	}
	return hostAndPort(first.Endpoint) == hostAndPort(second.Endpoint) && first.Bucket == second.Bucket &&
		(inside(first.Prefix, second.Prefix) || inside(second.Prefix, first.Prefix))
}

func hostAndPort(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	port := parsed.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[parsed.Scheme]
	}
	return net.JoinHostPort(strings.ToLower(parsed.Hostname()), port)
}

// folder is what is known of a disk location's folder. By its path alone, only
// chain is set.
type folder struct {
	chain []string      // The paths of the folder and of every folder above it, through links too.
	self  os.FileInfo   // nil for a folder that is not there.
	files []os.FileInfo // Those of chain that are there.
}

// within says whether inner is the folder at path or inside it, by path or by
// the identity of the files, so that a link can't hide it.
func (inner folder) within(path string, outer folder) bool {
	return slices.Contains(inner.chain, path) || outer.self != nil &&
		slices.ContainsFunc(inner.files, func(file os.FileInfo) bool { return os.SameFile(file, outer.self) })
}

func chainOf(path string) []string {
	chain := []string{path}
	for path != filepath.Dir(path) {
		path = filepath.Dir(path)
		chain = append(chain, path)
	}
	return chain
}

func lookAt(path string) folder {
	found := folder{chain: chainOf(path)}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		found.chain = append(found.chain, chainOf(resolved)...)
	}
	for _, above := range found.chain {
		if file, err := os.Stat(above); err == nil {
			found.files = append(found.files, file)
		}
	}
	found.self, _ = os.Stat(path) // One that is not there is compared by its path.
	return found
}

// identify asks the disk about every disk location's folder at once. One that
// does not answer within overlapBound, such as a hung mount, is known by its
// path alone, so that it can't hold a start; the answer check then reports it.
func identify(locations []Location) map[string]folder {
	type answer struct {
		path  string
		found folder
	}
	folders := map[string]folder{}
	answers := make(chan answer, len(locations))
	asked := 0
	for _, location := range locations {
		if location.Kind != "disk" {
			continue
		}
		folders[location.Path] = folder{chain: chainOf(location.Path)}
		asked++
		go func() { answers <- answer{location.Path, lookAt(location.Path)} }()
	}
	bound := time.After(overlapBound)
	for range asked {
		select {
		case answered := <-answers:
			folders[answered.path] = answered.found
		case <-bound:
			return folders
		}
	}
	return folders
}
