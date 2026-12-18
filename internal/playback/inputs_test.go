package playback

import (
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// A viewer's 4K HDR re-encode with a subtitle burnt in, whose Item, Source,
// ETag and subtitle file carry markers a record must never hold.
func markedSpec() spec.Spec {
	subtitle := 2
	return spec.Spec{
		Item: "item-marker", Source: "source-marker", ETag: "etag-marker", SubtitleFingerprint: "fingerprint-marker",
		Copied: "copied-marker", AudioIndex: 1, Subtitle: &subtitle,
		Width: 1920, Height: 1080, SourceCodec: "hevc", SourceHeight: 2160, ToneMap: "PQ",
		AudioEncode: "aac", AudioEncodeChannels: 6,
	}
}

// What a machines-too-slow refusal keeps is the workers counted with the cores
// each held and started with, the cost, and a summary of the spec; the same
// admission refused for another reason keeps nothing.
func TestAMachinesTooSlowRefusalKeepsWhatWasCounted(t *testing.T) {
	made := markedSpec()
	admission := transcode.Admission{
		Reason: spec.NoWorkerHoldsIt, Text: "cores are short at /media/text-marker", Cost: 3.62, Memory: 1 << 30, Scratch: 1 << 20, Most: 3,
		Machines: []transcode.Machine{{Start: 3, Held: 3}, {Start: 4, Held: 1.2}},
	}
	for _, refusal := range []Refusal{MachinesBusy, CannotConvertNow, DeviceCannotPlay} {
		if got := inputsOf(refusal, admission, made); got != nil {
			t.Errorf("a %s refusal keeps %+v, want nothing", refusal, got)
		}
	}
	text, err := json.Marshal(inputsOf(MachinesTooSlow, admission, made))
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{"marker", "/media", made.Item, made.Source, made.ETag, made.SubtitleFingerprint, made.Copied} {
		if strings.Contains(string(text), marker) {
			t.Errorf("the record names %q: %s", marker, text)
		}
	}
	var got struct {
		Cost    float64
		Workers []struct{ Cores, StartedWith float64 }
		Spec    map[string]any
	}
	if err := json.Unmarshal(text, &got); err != nil {
		t.Fatal(err)
	}
	if got.Cost != 3.62 {
		t.Errorf("the record's cost is %v, want the admission's 3.62", got.Cost)
	}
	if want := []struct{ Cores, StartedWith float64 }{{3, 3}, {1.2, 4}}; !reflect.DeepEqual(got.Workers, want) {
		t.Errorf("the record's workers are %+v, want %+v", got.Workers, want)
	}
	want := map[string]any{
		"hash": made.Hash(), "audioIndex": 1.0, "subtitleBurnt": true, "width": 1920.0, "height": 1080.0,
		"sourceCodec": "hevc", "sourceHeight": 2160.0, "toneMap": "PQ", "audioEncode": "aac", "audioEncodeChannels": 6.0,
	}
	if !maps.Equal(got.Spec, want) {
		t.Errorf("the record's spec is %v, want %v", got.Spec, want)
	}
	if strings.Contains(string(text), "slowPair") {
		t.Errorf("a refusal for the cores counted says it is the slow pair's: %s", text)
	}
}

// A refusal that is the spec's record of a slow pair says so, so the workers
// it lists are not read as too few cores.
func TestASlowPairRefusalSaysSo(t *testing.T) {
	admission := transcode.Admission{Reason: spec.NoWorkerHoldsIt, Cost: 3.2, SlowPair: true, Machines: []transcode.Machine{{Start: 3, Held: 3}, {Start: 3, Held: 3}}}
	text, err := json.Marshal(inputsOf(MachinesTooSlow, admission, markedSpec()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text), `"slowPair":true`) {
		t.Errorf("the record does not say the refusal is the slow pair's: %s", text)
	}
}
