package spec

import (
	"slices"
	"testing"
)

func TestCapacityClassNamesTheKindOfReencodeThatTeachesARating(t *testing.T) {
	cases := []struct {
		name string
		spec Spec
		want string
	}{
		{"live SDR HD", Spec{SourceCodec: "h264", SourceHeight: 1080, Height: 1080}, "live-sdr-hd"},
		{"live SDR 4K output", Spec{SourceCodec: "hevc", SourceHeight: 1080, Height: 2160}, "live-sdr-4k"},
		{"live tone mapped 4K source", Spec{SourceCodec: "hevc", SourceHeight: 2160, Height: 1080, ToneMap: PQ}, "live-tonemap-4k"},
		{"live tone mapped HD", Spec{SourceCodec: "h264", SourceHeight: 1080, Height: 1080, ToneMap: HLG}, "live-tonemap-hd"},
		{"prepared SDR HD", Spec{SourceCodec: "h264", SourceHeight: 1080, Height: 1080, Prepared: true}, "prepared-sdr-hd"},
		{"prepared tone mapped 4K", Spec{SourceCodec: "hevc", SourceHeight: 2160, Height: 1080, ToneMap: PQ, Prepared: true}, "prepared-tonemap-4k"},
		{"copy", Spec{Copy: true, SourceHeight: 2160}, ""},
		{"fallback recode", Spec{Recode: "hevc", SourceHeight: 2160}, ""},
		{"provisional source", Spec{SourceCodec: "vp9", SourceHeight: 1080, Height: 1080}, ""},
		{"provisional HDR re-encode", Spec{VideoCodec: "hevc", HDR: PQ, SourceHeight: 2160, Height: 2160}, ""},
	}
	for _, c := range cases {
		if got := c.spec.CapacityClass(); got != c.want {
			t.Errorf("%s: class %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCapacityClassesListsEveryClassOnceAndContainsEachClassAJobCanHave(t *testing.T) {
	classes := CapacityClasses()
	if len(classes) != 8 {
		t.Fatalf("%d classes, want 8: %v", len(classes), classes)
	}
	seen := map[string]bool{}
	for _, class := range classes {
		if seen[class] {
			t.Errorf("duplicate class %q", class)
		}
		seen[class] = true
	}
	specs := []Spec{
		{SourceHeight: 1080, Height: 1080},
		{SourceHeight: 2160, Height: 1080},
		{SourceHeight: 1080, Height: 1080, ToneMap: PQ},
		{SourceHeight: 2160, Height: 1080, ToneMap: PQ},
		{SourceHeight: 1080, Height: 1080, Prepared: true},
		{SourceHeight: 2160, Height: 1080, Prepared: true},
		{SourceHeight: 1080, Height: 1080, ToneMap: PQ, Prepared: true},
		{SourceHeight: 2160, Height: 1080, ToneMap: PQ, Prepared: true},
	}
	for _, spec := range specs {
		if class := spec.CapacityClass(); !slices.Contains(classes, class) {
			t.Errorf("class %q is not listed in %v", class, classes)
		}
	}
}
