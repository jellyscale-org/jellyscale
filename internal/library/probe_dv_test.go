package library

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/media"
)

func dvMetadataFrameJSON(header string, comps ...string) json.RawMessage {
	return json.RawMessage(`{"side_data_list":[` +
		`{"side_data_type":"Dolby Vision RPU Data"},` +
		`{"side_data_type":"Dolby Vision Metadata",` + header + `,"components":[` + strings.Join(comps, ",") + `]}]}`)
}

func melComp(vdrInMax string) string {
	return `{"nlq_offset":0,"vdr_in_max":` + vdrInMax + `,"linear_deadzone_slope":0,"linear_deadzone_threshold":0}`
}

func felComp(offset, vdrInMax, slope, threshold string) string {
	return `{"nlq_offset":` + offset + `,"vdr_in_max":` + vdrInMax + `,"linear_deadzone_slope":` + slope + `,"linear_deadzone_threshold":` + threshold + `}`
}

func TestClassifyDolbyVisionP7Layer(t *testing.T) {
	melHdr14 := `"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"el_spatial_resampling_filter_flag":0,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"linear_dz"`
	melHdr23 := `"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":23,"el_spatial_resampling_filter_flag":0,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"linear_dz"`
	melHdrFloat := `"vdr_rpu_profile":1,"coef_data_type":1,"coef_log2_denom":32,"el_spatial_resampling_filter_flag":0,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"linear_dz"`
	melHdrSpatial := `"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"el_spatial_resampling_filter_flag":1,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"linear_dz"`

	cases := []struct {
		name  string
		frame json.RawMessage
		want  string
	}{
		{
			name:  "mel fixed denom 14",
			frame: dvMetadataFrameJSON(melHdr14, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionMEL,
		},
		{
			name:  "mel fixed denom 23",
			frame: dvMetadataFrameJSON(melHdr23, melComp("8388608"), melComp("8388608"), melComp("8388608")),
			want:  media.DolbyVisionMEL,
		},
		{
			name:  "mel float normalized denom 32",
			frame: dvMetadataFrameJSON(melHdrFloat, melComp("4294967296"), melComp("4294967296"), melComp("4294967296")),
			want:  media.DolbyVisionMEL,
		},
		{
			name:  "mel with spatial resampling flag still follows nlq",
			frame: dvMetadataFrameJSON(melHdrSpatial, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionMEL,
		},
		{
			name: "mel with hdr10 plus sibling side data",
			frame: json.RawMessage(`{"side_data_list":[` +
				`{"side_data_type":"SMPTE 2094-40 HDR10+ Dynamic Metadata"},` +
				`{"side_data_type":"Dolby Vision Metadata",` + melHdr14 + `,"components":[` +
				strings.Join([]string{melComp("16384"), melComp("16384"), melComp("16384")}, ",") + `]}]}`),
			want: media.DolbyVisionMEL,
		},
		{
			name:  "fel standard nlq",
			frame: dvMetadataFrameJSON(melHdrSpatial, felComp("512", "16384", "1024", "64"), felComp("512", "16384", "1024", "64"), felComp("512", "16384", "1024", "64")),
			want:  media.DolbyVisionFEL,
		},
		{
			name:  "fel offset only on component 2",
			frame: dvMetadataFrameJSON(melHdr14, melComp("16384"), melComp("16384"), felComp("512", "16384", "0", "0")),
			want:  media.DolbyVisionFEL,
		},
		{
			name:  "fel vdr_in_max deviates",
			frame: dvMetadataFrameJSON(melHdr23, felComp("0", "16777216", "0", "0"), melComp("8388608"), melComp("8388608")),
			want:  media.DolbyVisionFEL,
		},
		{
			name:  "fel deadzone slope only",
			frame: dvMetadataFrameJSON(melHdr14, felComp("0", "16384", "1", "0"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionFEL,
		},
		{
			name:  "fel deadzone threshold only",
			frame: dvMetadataFrameJSON(melHdrFloat, felComp("0", "4294967296", "0", "42949672"), melComp("4294967296"), melComp("4294967296")),
			want:  media.DolbyVisionFEL,
		},
		{
			name:  "unknown empty frame",
			frame: nil,
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown invalid json",
			frame: json.RawMessage(`{not json`),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown missing side data list",
			frame: json.RawMessage(`{}`),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown missing dolby vision metadata",
			frame: json.RawMessage(`{"side_data_list":[{"side_data_type":"Dolby Vision RPU Data"}]}`),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown disable_residual_flag set",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"disable_residual_flag":1,"nlq_method_idc":-1,"nlq_method_idc_name":"none"`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown missing disable_residual_flag",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"nlq_method_idc":0`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown wrong vdr_rpu_profile",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":0,"coef_data_type":0,"coef_log2_denom":14,"disable_residual_flag":0,"nlq_method_idc":0`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown unsupported nlq method idc",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"disable_residual_flag":0,"nlq_method_idc":1,"nlq_method_idc_name":"mu_law"`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown mismatched nlq method name",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"mu_law"`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown invalid coef_data_type",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":2,"coef_log2_denom":14,"disable_residual_flag":0,"nlq_method_idc":0`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown coef_log2_denom missing",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"disable_residual_flag":0,"nlq_method_idc":0`, melComp("16384"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown coef_log2_denom too small",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":12,"disable_residual_flag":0,"nlq_method_idc":0`, melComp("4096"), melComp("4096"), melComp("4096")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown coef_log2_denom too large",
			frame: dvMetadataFrameJSON(`"vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":33,"disable_residual_flag":0,"nlq_method_idc":0`, melComp("8589934592"), melComp("8589934592"), melComp("8589934592")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown two components only",
			frame: dvMetadataFrameJSON(melHdr14, melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown missing field on later component after fel",
			frame: dvMetadataFrameJSON(melHdr14, felComp("512", "16384", "1024", "64"), `{"vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0}`, melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown null nlq field",
			frame: dvMetadataFrameJSON(melHdr14, melComp("16384"), `{"nlq_offset":null,"vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0}`, melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown negative nlq value",
			frame: dvMetadataFrameJSON(melHdr14, felComp("-1", "16384", "0", "0"), melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown string nlq value",
			frame: dvMetadataFrameJSON(melHdr14, `{"nlq_offset":"0","vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0}`, melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name:  "unknown float nlq value",
			frame: dvMetadataFrameJSON(melHdr14, `{"nlq_offset":0.5,"vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0}`, melComp("16384"), melComp("16384")),
			want:  media.DolbyVisionUnknown,
		},
		{
			name: "unknown disagreeing metadata entries",
			frame: json.RawMessage(`{"side_data_list":[` +
				`{"side_data_type":"Dolby Vision Metadata",` + melHdr14 + `,"components":[` + strings.Join([]string{melComp("16384"), melComp("16384"), melComp("16384")}, ",") + `]},` +
				`{"side_data_type":"Dolby Vision Metadata",` + melHdrSpatial + `,"components":[` + strings.Join([]string{felComp("512", "16384", "1024", "64"), felComp("512", "16384", "1024", "64"), felComp("512", "16384", "1024", "64")}, ",") + `]}]}`),
			want: media.DolbyVisionUnknown,
		},
		{
			name: "agreeing duplicate metadata entries",
			frame: json.RawMessage(`{"side_data_list":[` +
				`{"side_data_type":"Dolby Vision Metadata",` + melHdr14 + `,"components":[` + strings.Join([]string{melComp("16384"), melComp("16384"), melComp("16384")}, ",") + `]},` +
				`{"side_data_type":"Dolby Vision Metadata",` + melHdr14 + `,"components":[` + strings.Join([]string{melComp("16384"), melComp("16384"), melComp("16384")}, ",") + `]}]}`),
			want: media.DolbyVisionMEL,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyDolbyVisionP7Layer(tc.frame); got != tc.want {
				t.Errorf("classifyDolbyVisionP7Layer() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProbeInputClassifiesProfile7WithoutExtraFFprobeCalls(t *testing.T) {
	melFrame := `{"frames":[{"side_data_list":[{"side_data_type":"SMPTE 2094-40 HDR10+ Dynamic Metadata"},{"side_data_type":"Dolby Vision Metadata","vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"linear_dz","components":[{"nlq_offset":0,"vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0},{"nlq_offset":0,"vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0},{"nlq_offset":0,"vdr_in_max":16384,"linear_deadzone_slope":0,"linear_deadzone_threshold":0}]}]}]}`
	felFrame := `{"frames":[{"side_data_list":[{"side_data_type":"Dolby Vision Metadata","vdr_rpu_profile":1,"coef_data_type":0,"coef_log2_denom":14,"el_spatial_resampling_filter_flag":1,"disable_residual_flag":0,"nlq_method_idc":0,"nlq_method_idc_name":"linear_dz","components":[{"nlq_offset":512,"vdr_in_max":16384,"linear_deadzone_slope":1024,"linear_deadzone_threshold":64},{"nlq_offset":512,"vdr_in_max":16384,"linear_deadzone_slope":1024,"linear_deadzone_threshold":64},{"nlq_offset":512,"vdr_in_max":16384,"linear_deadzone_slope":1024,"linear_deadzone_threshold":64}]}]}]}`
	emptyFrame := `{"frames":[{"side_data_list":[]}]}`

	cases := []struct {
		name      string
		profile   int
		compat    int
		transfer  string
		frameJSON string
		wantLayer string
		wantPlus  bool
		wantCalls int
	}{
		{"p7 mel with hdr10+", 7, 6, "smpte2084", melFrame, media.DolbyVisionMEL, true, 3},
		{"p7 fel", 7, 6, "smpte2084", felFrame, media.DolbyVisionFEL, false, 3},
		{"p7 missing rpu", 7, 6, "smpte2084", emptyFrame, media.DolbyVisionUnknown, false, 3},
		{"p7 non-pq skips frame read", 7, 6, "bt709", melFrame, media.DolbyVisionUnknown, false, 2},
		{"p5 omitted", 5, 0, "smpte2084", melFrame, "", true, 3},
		{"p8 omitted", 8, 1, "smpte2084", melFrame, "", true, 3},
		{"p10 omitted", 10, 1, "smpte2084", melFrame, "", true, 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "calls")
			streamJSON := `{"format":{"format_name":"matroska,webm","duration":"10.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"hevc","color_transfer":"` + tc.transfer + `","width":3840,"height":2160,"side_data_list":[{"side_data_type":"DOVI configuration record","dv_profile":` + itoa(tc.profile) + `,"dv_level":6,"dv_bl_signal_compatibility_id":` + itoa(tc.compat) + `}]}]}`
			writeFakeFFprobe(t, `echo "$*" >> "`+log+`"
case "$*" in
*-show_format*)
	printf '%s\n' '`+streamJSON+`'
	;;
*-show_frames*)
	printf '%s\n' '`+tc.frameJSON+`'
	;;
*%+#1*)
	echo '{"packets":[{"pts_time":"0.000000","flags":"K__"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

			probe, err := ProbeInput(context.Background(), "/media/sample.mkv")
			if err != nil {
				t.Fatal(err)
			}
			if probe.Picture == nil || probe.Picture.DolbyVision == nil {
				t.Fatalf("missing dolbyVision: %+v", probe.Picture)
			}
			if probe.Picture.DolbyVision.EnhancementLayer != tc.wantLayer {
				t.Errorf("EnhancementLayer = %q, want %q", probe.Picture.DolbyVision.EnhancementLayer, tc.wantLayer)
			}
			if probe.Picture.HDR10Plus != tc.wantPlus {
				t.Errorf("HDR10Plus = %v, want %v", probe.Picture.HDR10Plus, tc.wantPlus)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			calls := len(strings.Split(strings.TrimSpace(string(data)), "\n"))
			if calls != tc.wantCalls {
				t.Errorf("ffprobe called %d times, want %d:\n%s", calls, tc.wantCalls, data)
			}
		})
	}
}

func itoa(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}
