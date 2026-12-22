package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func badHost() string {
	return "registry" + "." + "example.invalid"
}

func TestScanFindsPrivateContent(t *testing.T) {
	bad := badHost()
	trackerLink := "https://" + "linear" + ".app/" + "another-workspace/issue/1"
	cases := []struct {
		name    string
		file    string
		content string
		what    string
		line    int
	}{
		{"non-public URL host", "docs/a.md", "See https://" + bad + "/team/app.\n", "non-public host", 1},
		{"uppercase non-public host", "docs/a.md", "See https://" + strings.ToUpper(bad) + "/team/app.\n", "non-public host", 1},
		{"non-public image host", "Dockerfile", "FROM " + bad + "/team/app:1\n", "non-public image host", 1},
		{"non-public image owner", "Dockerfile", "FROM ghcr.io/" + "someone" + "/app:1\n", "non-public image owner", 1},
		{"tracker link in any workspace", "README.md", "See " + trackerLink + ".\n", "tracker link", 1},
		{"master node name", "docs/a.md", "Ran on cluster" + "-master.\n", "node name", 1},
		{"worker node name", "docs/a.md", "Ran on cluster" + "-worker1.\n", "node name", 1},
		{"JEL ID", "docs/a.md", "See JEL" + "-999 for details.\n", "internal tracker ID", 1},
		{"JS ID", "docs/a.md", "Measured in JS" + "-999.\n", "internal tracker ID", 1},
		{"BL ID", "docs/a.md", "BL" + "-20990101-example-slug\n", "internal tracker ID", 1},
		{"OCT ID", "docs/a.md", "OCT" + "-999 ordering\n", "internal tracker ID", 1},
		{"D short ID", "internal/a.go", "\n// D" + "-999: a decision.\n", "internal tracker ID", 2},
		{"D dated ID", "docs/a.md", "D" + "-20990101-example-slug\n", "internal tracker ID", 1},
		{"lowercase path in content", "docs/a.md", "See jel" + "-999/example/REPORT.md\n", "internal tracker path", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			findings := scan(tc.file, []byte(tc.content))
			if !hasFindingAt(findings, tc.what, tc.line) {
				t.Fatalf("%s at line %d not caught: findings %+v", tc.what, tc.line, findings)
			}
		})
	}
	pathCases := []struct {
		name string
		file string
		what string
	}{
		{"lowercase path in filename", "jel" + "-999/example/REPORT.md", "internal tracker path"},
		{"image reference in filename", "docs/" + bad + "/team/app:1/notes.md", "non-public image host"},
	}
	for _, tc := range pathCases {
		t.Run(tc.name, func(t *testing.T) {
			findings := scan(tc.file, nil)
			if !hasFindingAt(findings, tc.what, 0) {
				t.Fatalf("%s in path not caught: findings %+v", tc.what, findings)
			}
		})
	}
}

func TestScanReadsPastNULBytes(t *testing.T) {
	t.Run("tracker ID before a late NUL", func(t *testing.T) {
		content := "one\ntwo\nSee JEL" + "-999\n" + strings.Repeat("padding\n", 2000) + "\x00tail\n"
		findings := scan("docs/padded.txt", []byte(content))
		if !hasFindingAt(findings, "internal tracker ID", 3) {
			t.Fatalf("content around NUL was skipped: findings %+v", findings)
		}
	})
	t.Run("non-public host after a NUL", func(t *testing.T) {
		content := "first\x00line\nSee https://" + badHost() + "/team/app\n"
		findings := scan("docs/padded.txt", []byte(content))
		if !hasFindingAt(findings, "non-public host", 2) {
			t.Fatalf("URL around NUL was skipped: findings %+v", findings)
		}
	})
	t.Run("binary media with arbitrary bytes", func(t *testing.T) {
		data := append([]byte{0x00, 0x01, 0x02, 0xff, 0x00, 'x', 0x00}, []byte("https://"+badHost()+"/team/app")...)
		if findings := scan("fixtures/media.bin", data); len(findings) != 0 {
			t.Fatalf("binary media produced findings: %+v", findings)
		}
	})
}

func TestScanAllowsPublicContent(t *testing.T) {
	content := strings.Join([]string{
		"image: ghcr.io/jellyscale-org/jellyscale:1.2.3",
		"image: ghcr.io/example/jellyscale",
		"image: docker.io/library/debian:sid-slim",
		"registry: registry.example.org:5000/team/jelly_scale-v2.x",
		"module: github.com/aws/aws-sdk-go-v2",
		"url: https://github.com/jellyscale-org/jellyscale",
		"docs: https://docs.example.com/guide",
		"test: https://films.example.test",
		"local: http://localhost:8420 and http://127.0.0.1:1 and http://[::1]:1",
		"codecs: H.264, E-AC-3, UTF-8, SHA-256, GPL-3.0-or-later",
		"node terms: k3s, master, worker, transcode_worker",
		"date: D-2026-12-04 and D-720p",
		"negative IDs: XJEL-1, aJS-12, XBL-34, XOCT-56, BLOCK-2026, PR 631",
	}, "\n")
	if findings := scan("docs/public.md", []byte(content)); len(findings) != 0 {
		t.Fatalf("public content was rejected: %+v", findings)
	}
}

func TestCheckReportsTrackedLeaksAndSkipsUntracked(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, filepath.Join(dir, ".gitignore"), "ignored.md\n")
	writeFile(t, filepath.Join(dir, "docs", "leak.md"), "line one\nSee JEL"+"-999 here\n")
	writeFile(t, filepath.Join(dir, "docs", "clean.md"), "public content\n")
	writeFile(t, filepath.Join(dir, "missing.md"), "gone soon\n")
	git(t, dir, "add", "-A")
	if err := os.Remove(filepath.Join(dir, "missing.md")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "untracked.md"), "See JEL"+"-999\n")
	writeFile(t, filepath.Join(dir, "ignored.md"), "See JEL"+"-999\n")

	res, err := check(dir)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(res.Findings) != 1 {
		t.Fatalf("findings %+v, want only the tracked leak", res.Findings)
	}
	got := res.Findings[0]
	if got.File != "docs/leak.md" || got.Line != 2 || got.What != "internal tracker ID" {
		t.Errorf("finding %+v, want docs/leak.md:2 internal tracker ID", got)
	}
	if res.Scanned != 3 {
		t.Errorf("scanned %d files, want 3", res.Scanned)
	}
	if !hasSkipped(res.Skipped, "missing.md (missing from working tree)") {
		t.Errorf("skipped %v, want the missing tracked file named", res.Skipped)
	}
}

func TestCheckResolvesSubdirectoryToRepositoryRoot(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, filepath.Join(dir, "docs", "leak.md"), "See JEL"+"-999\n")
	git(t, dir, "add", "-A")
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := check(sub)
	if err != nil {
		t.Fatalf("check from subdirectory: %v", err)
	}
	if len(res.Findings) != 1 || res.Findings[0].File != "docs/leak.md" {
		t.Fatalf("findings %+v, want the leak outside the subdirectory", res.Findings)
	}
}

func TestCheckSkipsDirectorySymlink(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, filepath.Join(dir, "real", "file.md"), "clean\n")
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "real/file.md", "link")
	res, err := check(dir)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(res.Findings) != 0 {
		t.Errorf("findings %+v, want none", res.Findings)
	}
	if res.Scanned != 1 {
		t.Errorf("scanned %d files, want 1", res.Scanned)
	}
	if !hasSkipped(res.Skipped, "link (directory symlink)") {
		t.Errorf("skipped %v, want the directory symlink named", res.Skipped)
	}
}

func TestCheckSkipsGitlink(t *testing.T) {
	dir := initRepo(t)
	git(t, dir, "update-index", "--add", "--cacheinfo", "160000,1111111111111111111111111111111111111111,submodule")
	if err := os.Mkdir(filepath.Join(dir, "submodule"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := check(dir)
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if len(res.Findings) != 0 {
		t.Errorf("findings %+v, want none", res.Findings)
	}
	if res.Scanned != 0 {
		t.Errorf("scanned %d files, want 0", res.Scanned)
	}
	if !hasSkipped(res.Skipped, "submodule (gitlink)") {
		t.Errorf("skipped %v, want the gitlink named", res.Skipped)
	}
}

func TestRunExitStatusAndOutput(t *testing.T) {
	clean := initRepo(t)
	writeFile(t, filepath.Join(clean, "README.md"), "public content\n")
	git(t, clean, "add", "README.md")
	var out, errOut strings.Builder
	if code := run(clean, &out, &errOut); code != 0 {
		t.Fatalf("clean repo exit %d, want 0; stderr %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "public content: ok (scanned 1 tracked files)") {
		t.Errorf("stdout %q, want ok with scanned count", out.String())
	}

	leak := initRepo(t)
	writeFile(t, filepath.Join(leak, "docs", "leak.md"), "ok\nD"+"-999: note\n")
	git(t, leak, "add", "-A")
	out.Reset()
	errOut.Reset()
	if code := run(leak, &out, &errOut); code != 1 {
		t.Fatalf("leaky repo exit %d, want 1; stderr %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "docs/leak.md:2: internal tracker ID") {
		t.Errorf("stdout %q, want file and line finding", out.String())
	}
	if !strings.Contains(errOut.String(), "1 private-content finding(s) in 1 scanned file(s)") {
		t.Errorf("stderr %q, want finding count", errOut.String())
	}

	nonRepo := t.TempDir()
	out.Reset()
	errOut.Reset()
	if code := run(nonRepo, &out, &errOut); code != 2 {
		t.Fatalf("non-repo exit %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "not inside a git repository") {
		t.Errorf("stderr %q, want a clear non-repo error", errOut.String())
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasFindingAt(findings []finding, what string, line int) bool {
	for _, f := range findings {
		if f.What == what && f.Line == line {
			return true
		}
	}
	return false
}

func hasSkipped(skipped []string, want string) bool {
	for _, s := range skipped {
		if s == want {
			return true
		}
	}
	return false
}
