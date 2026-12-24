package main

import (
	"slices"
	"strings"
	"testing"
)

// A device statement is one JSON object and nothing else: what the file held
// beyond it would be weighed as though the device never stated it.
func TestADeviceStatementIsOneObjectAndNothingElse(t *testing.T) {
	const object = `{"file":{"containers":["mp4"]}}`
	for name, statement := range map[string]string{
		"with text after it":       object + ` and more`,
		"with a stray brace":       object + `}`,
		"followed by another":      object + ` {"audios":[]}`,
		"that is null":             `null`,
		"with more than the bound": object + strings.Repeat(" ", 1<<20),
	} {
		if device, err := readDevice(strings.NewReader(statement)); err == nil {
			t.Errorf("a statement %s was read as %+v", name, device)
		}
	}
	device, err := readDevice(strings.NewReader(object + "\n"))
	if err != nil || !slices.Equal(device.File.Containers, []string{"mp4"}) {
		t.Errorf("one object ending in a newline is read as %+v (%v)", device, err)
	}
}
