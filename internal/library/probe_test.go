package library

import (
	"encoding/json"
	"testing"

	"jellyscale/internal/media"
)

// A Dolby Vision file records its profile, level and base-layer compatibility
// from the side data ffprobe writes, and leaves DolbyVision nil for any other.
func TestDolbyVisionRangeFacts(t *testing.T) {
	var parsed ffprobeOutput
	raw := `{"streams":[{"side_data_list":[{"side_data_type":"Mastering display metadata"},` +
		`{"side_data_type":"DOVI configuration record","dv_profile":5,"dv_level":6,"dv_bl_signal_compatibility_id":0}]}]}`
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatal(err)
	}
	side := parsed.Streams[0].SideData
	dv, plus := rangeFacts(side)
	if dv == nil || dv.Profile != 5 || dv.Level != 6 || dv.Compatibility != 0 || plus {
		t.Fatalf("profile 5: dv=%+v plus=%v", dv, plus)
	}
	pic := media.Picture{Transfer: "smpte2084", DolbyVision: dv}
	if pic.HDR() != "dolby-vision" || pic.Stream().VideoRangeType != "DOVI" {
		t.Errorf("HDR=%q VideoRangeType=%q", pic.HDR(), pic.Stream().VideoRangeType)
	}
	if dv, _ := rangeFacts(side[:1]); dv != nil {
		t.Errorf("a file without Dolby Vision side data gave %+v", dv)
	}
}

// Chapters keep the file's order, whole milliseconds, a nil name when untitled,
// and an empty list when the file has none.
func TestStoredChaptersKeepFileOrderAndNullableNames(t *testing.T) {
	var parsed ffprobeOutput
	raw := `{"chapters":[
		{"start_time":"20.000000","tags":{"title":"Middle"}},
		{"start_time":"0.000000","tags":{"title":"Opening"}},
		{"start_time":"45.500000","tags":{"title":""}},
		{"start_time":"N/A","tags":{"title":"Broken"}},
		{"start_time":"50.000000"}]}`
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatal(err)
	}
	got, cut, err := storedChaptersOf(parsed)
	if err != nil || cut {
		t.Fatalf("storedChaptersOf: err=%v cut=%v", err, cut)
	}
	want := []media.Chapter{
		{StartMs: 20_000, Name: media.Ptr("Middle")},
		{StartMs: 0, Name: media.Ptr("Opening")},
		{StartMs: 45_500, Name: nil},
		{StartMs: 50_000, Name: nil},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i, w := range want {
		if got[i].StartMs != w.StartMs || (got[i].Name == nil) != (w.Name == nil) || (w.Name != nil && *got[i].Name != *w.Name) {
			t.Errorf("chapter %d: got %+v, want %+v", i, got[i], w)
		}
	}
	none, _, err := storedChaptersOf(ffprobeOutput{})
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("no chapters: %#v (err=%v)", none, err)
	}
}
