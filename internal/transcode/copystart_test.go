package transcode

import (
	"testing"

	playback "jellyscale/internal/spec"
)

// A copy's restart opens its sound at the earlier of the keyframe before the
// segment and two seconds before the segment, so the sound is running when
// the picture opens however long that keyframe leads the segment (a keyframe
// every 3 s or 6 s included), and no later than before.
func TestCopyStartOpensTheSoundAtTheEarlierTime(t *testing.T) {
	for _, c := range []struct {
		name       string
		gopSeconds int64
		video      float64
		audio      float64
	}{
		{"keyframe every second", 1, 3, 2},
		{"keyframe every 2 s", 2, 2, 2},
		{"keyframe every 3 s", 3, 3, 3},
		{"keyframe every 6 s", 6, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			var keyframes []int64
			for at := int64(0); at <= 24; at += c.gopSeconds {
				keyframes = append(keyframes, at*10_000_000)
			}
			layout, ok := playback.CopyLayout(keyframes, keyframes[len(keyframes)-1]-keyframes[0])
			if !ok {
				t.Fatal("the layout does not cut")
			}
			// The second segment starts at the first keyframe at or after 4 s.
			video, audio := copyStart(keyframes, layout, 1)
			if video != c.video || audio != c.audio {
				t.Errorf("copyStart is video %v audio %v, want video %v audio %v", video, audio, c.video, c.audio)
			}
			if gotVideo, gotAudio := copyStart(keyframes, layout, 0); gotVideo != -1 || gotAudio != -1 {
				t.Errorf("copyStart of segment 0 is %v %v, want -1 -1 (the file's start)", gotVideo, gotAudio)
			}
		})
	}
}
