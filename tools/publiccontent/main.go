// Command publiccontent checks that the repository carries nothing private:
// no tracker link, non-public host or image reference, node name, internal
// tracker ID or internal tracker path.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	trackerLinkRe = regexp.MustCompile(`(?i)\blinear[.]app\b`)
	trackerIDRe   = regexp.MustCompile(`\b(?:JEL|JS|BL|OCT)-[0-9]+\b|\bD-[0-9]{3,}(?:-[a-z]|[^A-Za-z0-9-]|$)`)
	trackerPathRe = regexp.MustCompile(`\bjel-[0-9]+\b`)
	nodeNameRe    = regexp.MustCompile(`\b[a-z0-9]+-(?:master|worker[0-9]+)\b`)
	urlRe         = regexp.MustCompile("(?i)\\b[a-z][a-z0-9+.-]*://(?:[^\\s/?#@\"'`<>]*@)?(\\[[0-9a-f:.]+\\]|[a-z0-9.-]+)(?::[0-9]+)?")
	imageRe       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_.@/:-])((?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,})(?::[0-9]+)?/([a-z0-9_.-]+)/([a-z0-9_.-]+)(?::[a-z0-9_.-]+)?`)
	pathImageRe   = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_.@:-])((?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,})(?::[0-9]+)?/([a-z0-9_.-]+)/([a-z0-9_.-]+)(?::[a-z0-9_.-]+)?`)
)

var textRules = []struct {
	what string
	re   *regexp.Regexp
}{
	{"tracker link", trackerLinkRe},
	{"node name", nodeNameRe},
	{"internal tracker ID", trackerIDRe},
	{"internal tracker path", trackerPathRe},
}

// allowedHosts is the short allowlist of public hosts the repository may name.
var allowedHosts = map[string]bool{
	"github.com":                   true,
	"raw.githubusercontent.com":    true,
	"golang.org":                   true,
	"go.dev":                       true,
	"go.yaml.in":                   true,
	"ghcr.io":                      true,
	"mirror.gcr.io":                true,
	"docker.io":                    true,
	"docs.docker.com":              true,
	"registry.npmjs.org":           true,
	"kubernetes.io":                true,
	"keda.sh":                      true,
	"cloudnative-pg.io":            true,
	"pocket-id.org":                true,
	"mise.jdx.dev":                 true,
	"fsf.org":                      true,
	"www.gnu.org":                  true,
	"www.apache.org":               true,
	"www.contributor-covenant.org": true,
	"api.themoviedb.org":           true,
	"image.tmdb.org":               true,
	"s3.amazonaws.com":             true,
	"media.xiph.org":               true,
	"download.blender.org":         true,
	"durian.blender.org":           true,
	"mango.blender.org":            true,
	"peach.blender.org":            true,
	"schemas.android.com":          true,
	"assets.invalid":               true,
	"media.invalid":                true,
	"localhost":                    true,
	"127.0.0.1":                    true,
	"[::1]":                        true,
	"10.0.2.2":                     true,
	"10.1.2.3":                     true,
	"192.168.1.2":                  true,
	"8.8.8.8":                      true,
}

var allowedHostSuffixes = []string{".example.com", ".example.org", ".example.svc", ".example.test", ".test"}

// allowedRegistryOwners limits the owners allowed under container registries,
// so a personal account path cannot return without naming it here.
var allowedRegistryOwners = map[string]map[string]bool{
	"ghcr.io":              {"example": true, "owner": true, "jellyscale-org": true, "pocket-id": true, "cloudnative-pg": true},
	"docker.io":            {"library": true},
	"registry.example.org": {"team": true},
}

type finding struct {
	File string
	Line int
	What string
}

type result struct {
	Findings []finding
	Scanned  int
	Skipped  []string
}

func main() {
	os.Exit(run(".", os.Stdout, os.Stderr))
}

func run(root string, stdout, stderr io.Writer) int {
	res, err := check(root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	for _, skipped := range res.Skipped {
		fmt.Fprintf(stderr, "public content: skipped %s\n", skipped)
	}
	if len(res.Findings) > 0 {
		for _, f := range res.Findings {
			if f.Line == 0 {
				fmt.Fprintf(stdout, "%s: %s in the path\n", f.File, f.What)
				continue
			}
			fmt.Fprintf(stdout, "%s:%d: %s\n", f.File, f.Line, f.What)
		}
		fmt.Fprintf(stderr, "%d private-content finding(s) in %d scanned file(s); remove them\n", len(res.Findings), res.Scanned)
		return 1
	}
	fmt.Fprintf(stdout, "public content: ok (scanned %d tracked files)\n", res.Scanned)
	return 0
}

func scan(name string, data []byte) []finding {
	findings := scanLine(name, 0, name, true)
	if bytes.IndexByte(data, 0) >= 0 && looksBinary(data) {
		return findings
	}
	for i, line := range strings.Split(string(data), "\n") {
		findings = append(findings, scanLine(name, i+1, line, false)...)
	}
	return findings
}

// looksBinary separates media and archives from text with an isolated NUL
// byte: text is scanned, while dense control bytes are skipped.
func looksBinary(data []byte) bool {
	controls := 0
	for _, b := range data {
		if (b < 0x20 && b != '\t' && b != '\n' && b != '\r') || b == 0x7f {
			controls++
		}
	}
	return controls > 2 && controls*50 > len(data)
}

func scanLine(file string, line int, text string, path bool) []finding {
	var findings []finding
	for _, rule := range textRules {
		if rule.re.MatchString(text) {
			findings = append(findings, finding{File: file, Line: line, What: rule.what})
		}
	}
	for _, what := range hostProblems(text, path) {
		findings = append(findings, finding{File: file, Line: line, What: what})
	}
	return findings
}

func hostProblems(text string, path bool) []string {
	var problems []string
	for _, match := range urlRe.FindAllStringSubmatchIndex(text, -1) {
		host := strings.ToLower(strings.TrimSuffix(text[match[2]:match[3]], "."))
		if match[1] < len(text) && strings.ContainsRune(`\%${}`, rune(text[match[1]])) {
			continue
		}
		if !isNetworkHost(host) {
			continue
		}
		if !hostAllowed(host) {
			problems = append(problems, "non-public host")
		}
	}
	re := imageRe
	if path {
		re = pathImageRe
	}
	for _, match := range re.FindAllStringSubmatch(text, -1) {
		host := strings.ToLower(strings.TrimSuffix(match[1], "."))
		owner := strings.ToLower(match[2])
		if !hostAllowed(host) {
			problems = append(problems, "non-public image host")
			continue
		}
		if owners, restricted := allowedRegistryOwners[host]; restricted && !owners[owner] {
			problems = append(problems, "non-public image owner")
		}
	}
	return problems
}

func isNetworkHost(host string) bool {
	return strings.Contains(host, ".") || host == "localhost" || strings.HasPrefix(host, "[")
}

func hostAllowed(host string) bool {
	if allowedHosts[host] {
		return true
	}
	for _, suffix := range allowedHostSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func check(root string) (result, error) {
	top, err := resolveRoot(root)
	if err != nil {
		return result{}, err
	}
	names, err := trackedFiles(top)
	if err != nil {
		return result{}, err
	}
	var res result
	for _, name := range names {
		full := filepath.Join(top, filepath.FromSlash(name))
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			res.Skipped = append(res.Skipped, name+" (missing from working tree)")
			continue
		}
		if err != nil {
			return result{}, fmt.Errorf("inspect %s: %w", name, err)
		}
		if info.IsDir() {
			res.Skipped = append(res.Skipped, name+" (gitlink)")
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Stat(full)
			if errors.Is(err, fs.ErrNotExist) {
				res.Skipped = append(res.Skipped, name+" (broken symlink)")
				continue
			}
			if err != nil {
				return result{}, fmt.Errorf("inspect symlink %s: %w", name, err)
			}
			if target.IsDir() {
				res.Skipped = append(res.Skipped, name+" (directory symlink)")
				continue
			}
		}
		data, err := os.ReadFile(full)
		if errors.Is(err, fs.ErrNotExist) {
			res.Skipped = append(res.Skipped, name+" (missing from working tree)")
			continue
		}
		if err != nil {
			return result{}, fmt.Errorf("read %s: %w", name, err)
		}
		res.Findings = append(res.Findings, scan(name, data)...)
		res.Scanned++
	}
	return res, nil
}

func resolveRoot(dir string) (string, error) {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s is not inside a git repository", dir)
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return "", fmt.Errorf("%s is not inside a git repository", dir)
	}
	return root, nil
}

func trackedFiles(root string) ([]string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list tracked files: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	out = bytes.TrimSuffix(out, []byte{0})
	if len(out) == 0 {
		return nil, nil
	}
	return strings.Split(string(out), "\x00"), nil
}
