package playback

import "testing"

// A track that is not the file's default is a transcode only for a profile whose IsSecondaryAudio condition applies to
// the track's codec: one that names other codecs, or has none, direct plays it.
func TestSecondaryAudioTranscodesOnlyWhereTheProfileSaysSo(t *testing.T) {
	source := copyable("mkv", "aac", "aac")
	condition := func(codec string) string {
		return `"CodecProfiles":[{"Type":"VideoAudio","Codec":"` + codec + `","Conditions":[{"Condition":"Equals","Property":"IsSecondaryAudio","Value":"false","IsRequired":false}]}]`
	}
	for name, test := range map[string]struct {
		profile string
		direct  bool
	}{
		"no condition":             {``, true},
		"a condition on any codec": {condition(""), false},
		"a condition on aac":       {condition("aac"), false},
		"a condition on ac3 only":  {condition("ac3"), true},
	} {
		body := `{"AudioStreamIndex": 2}`
		if test.profile != "" {
			body = `{"AudioStreamIndex": 2, "DeviceProfile": {"MaxStreamingBitrate": 120000000, "DirectPlayProfiles":[{"Container":"mkv","Type":"Video","VideoCodec":"h264","AudioCodec":"aac"}],
				"TranscodingProfiles":[{"Container":"mp4","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls"}],` + test.profile + `}}`
		} else {
			body = `{"AudioStreamIndex": 2, "DeviceProfile": {"MaxStreamingBitrate": 120000000, "DirectPlayProfiles":[{"Container":"mkv","Type":"Video","VideoCodec":"h264","AudioCodec":"aac"}],
				"TranscodingProfiles":[{"Container":"mp4","Type":"Video","VideoCodec":"h264","AudioCodec":"aac","Protocol":"hls"}]}}`
		}
		parsed, err := ParseRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if d := Decide(parsed, source, true); d.DirectPlay != test.direct || d.AudioIndex != 2 {
			t.Errorf("%s: DirectPlay %v (reasons %v) with audio %d, want %v with audio 2", name, d.DirectPlay, d.Reasons, d.AudioIndex, test.direct)
		}
	}
}
