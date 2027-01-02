//go:build integration

package playback_test

import (
	"encoding/json"
	"fmt"
	"strings"
)

// wantLogged is the operator's log line that says msg with every value of
// want: it fails the check unless there is one, with a time, the device it ran
// on and that device's app, and nothing naming the viewer or a link.
func (deploy *rig) wantLogged(msg string, want map[string]any) map[string]any {
	deploy.t.Helper()
	logs := deploy.logs()
	for _, text := range strings.Split(logs, "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(text)), &line) != nil || line["msg"] != msg {
			continue
		}
		matches := true
		for key, value := range want {
			matches = matches && fmt.Sprint(line[key]) == fmt.Sprint(value)
		}
		if !matches {
			continue
		}
		if _, ok := line["time"]; !ok {
			deploy.t.Errorf("%q has no time: %v", msg, line)
		}
		if line["cause"] == "" || line["cause"] == nil {
			deploy.t.Errorf("%q names no cause: %v", msg, line)
		}
		if line["device"] == nil || line["device"] == "" || line["app"] == nil {
			deploy.t.Errorf("%q does not name its device and app: %v", msg, line)
		}
		for _, key := range []string{"profile", "link", "secret", "credential"} {
			if _, ok := line[key]; ok {
				deploy.t.Errorf("%q names the %s: %v", msg, key, line)
			}
		}
		return line
	}
	deploy.t.Errorf("no operator's line %q with %v in:\n%s", msg, want, logs)
	return nil
}

// wantFix fails the check unless the line names a change for the operator.
func (deploy *rig) wantFix(line map[string]any) {
	deploy.t.Helper()
	if line != nil && (line["fix"] == nil || line["fix"] == "") {
		deploy.t.Errorf("the line names no change for the operator: %v", line)
	}
}
