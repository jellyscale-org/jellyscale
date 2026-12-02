package browsertest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The screen sizes of a pass: a computer, and a phone's size with touch.
var Forms = []string{"desktop", "phone"}

// Pass is one browser at one screen size.
type Pass struct {
	Browser string
	Form    string
	logDir  string
}

// Step is what a scenario can ask the test to do between two browser steps.
// It runs on the test's own goroutine, so it may fail the check. What it returns
// is sent back to the scenario as JSON.
type Step func(t *testing.T, args json.RawMessage) any

// Each runs a check once for every browser the run names (JELLYSCALE_BROWSERS,
// set by test/browser.sh) at every screen size. A run that names none, or one
// the tier does not drive, fails: a check never passes by running nothing.
func Each(t *testing.T, check func(t *testing.T, pass Pass)) {
	t.Helper()
	names := strings.Fields(strings.ReplaceAll(os.Getenv("JELLYSCALE_BROWSERS"), ",", " "))
	logDir := os.Getenv("JELLYSCALE_BROWSER_LOG_DIR")
	if len(names) == 0 || logDir == "" {
		t.Fatal("the browser checks need JELLYSCALE_BROWSERS (chromium, firefox or both) and JELLYSCALE_BROWSER_LOG_DIR: run test/browser.sh")
	}
	for _, name := range names {
		if !slices.Contains([]string{"chromium", "firefox"}, name) {
			t.Fatalf("JELLYSCALE_BROWSERS names %q, and the tier drives chromium and firefox", name)
		}
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			for _, form := range Forms {
				t.Run(form, func(t *testing.T) {
					record(t, logDir, "plan", name, form)
					check(t, Pass{Browser: name, Form: form, logDir: logDir})
				})
			}
		})
	}
}

var recording sync.Mutex

// record notes that a check is planned for a browser and screen size, and that a
// scenario ran to its end there, which test/browser.sh checks against each other:
// a check that never runs a scenario has planned a pass it did not make.
func record(t *testing.T, logDir, what, browser, form string) {
	t.Helper()
	if t.Failed() {
		return
	}
	recording.Lock()
	defer recording.Unlock()
	check, _, _ := strings.Cut(t.Name(), "/")
	file, err := os.OpenFile(filepath.Join(logDir, "ran.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := fmt.Fprintf(file, "%s %s %s %s\n", what, check, browser, form); err != nil {
		t.Fatal(err)
	}
}

// Artifacts is where a failed pass leaves its screenshots, console and network
// record, and the logs of the server and the provider.
func (pass Pass) Artifacts(t *testing.T) string {
	return filepath.Join(pass.logDir, strings.ReplaceAll(t.Name(), "/", "-"))
}

// Run runs test/browser/scenarios/<scenario>.mjs in this pass. values reaches
// the scenario as config.values. The test answers each of steps the scenario
// asks for. A scenario that fails fails the check, and leaves its record in
// Artifacts.
func (pass Pass) Run(t *testing.T, scenario string, stack *Stack, values map[string]any, steps map[string]Step) {
	t.Helper()
	artifacts := pass.Artifacts(t)
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			keepLogs(t, artifacts, stack)
		}
	})
	control := startControl(t)
	config, err := json.Marshal(map[string]any{
		"browser": pass.Browser, "form": pass.Form, "artifacts": artifacts, "control": control.address,
		"https": stack.Front.HTTPS, "http": stack.Front.HTTP, "values": values,
	})
	if err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(t.TempDir(), "pass.json")
	if err := os.WriteFile(configFile, config, 0o600); err != nil {
		t.Fatal(err)
	}
	// A new container changes the machine's network, which a running browser must not see.
	stack.Provider.AwaitHostNetwork(t)
	cmd := exec.Command("node", "run.mjs", scenario)
	cmd.Dir = filepath.Join(repositoryRoot(t), "test", "browser")
	cmd.Env = append(os.Environ(), "JELLYSCALE_BROWSER_PASS="+configFile)
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("the browser checks need node (test/browser.sh checks for it): %v", err)
	}
	var waitErr error
	ended := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(ended)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-ended
		writeFile(t, filepath.Join(artifacts, "scenario.log"), output.String())
	})
	control.serve(t, steps, ended)
	if waitErr != nil {
		t.Fatalf("scenario %s in %s at %s size: %v\n%s\nscreenshots, console and network record: %s", scenario, pass.Browser, pass.Form, waitErr, output.String(), artifacts)
	}
	record(t, pass.logDir, "ran", pass.Browser, pass.Form)
}

// keepLogs leaves the logs of the server and the provider beside the browser's record.
func keepLogs(t *testing.T, artifacts string, stack *Stack) {
	t.Helper()
	writeFile(t, filepath.Join(artifacts, "server.log"), stack.ServerLog())
	writeFile(t, filepath.Join(artifacts, "pocketid.log"), stack.Provider.Log())
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Errorf("keeping %s: %v", path, err)
	}
}
