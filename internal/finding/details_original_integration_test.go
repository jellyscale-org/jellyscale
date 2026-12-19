//go:build integration

package finding_test

import "testing"

// threeSounds is a film of the container the extension names with three sound
// tracks, written with the options given.
func threeSounds(t *testing.T, extension string, options ...string) []byte {
	t.Helper()
	return made(t, extension, append([]string{
		"-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-f", "lavfi", "-i", "sine=frequency=660:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
	}, options...)...)
}

// whichSoundIsOriginal is what each track of a version says of its sound being
// the original, and who says so.
func whichSoundIsOriginal(t *testing.T, version map[string]any) []map[string]any {
	t.Helper()
	said := []map[string]any{}
	for _, track := range objects(t, version, "tracks") {
		each := map[string]any{}
		for _, name := range []string{"original", "originalSource"} {
			if value, present := track[name]; present {
				each[name] = value
			}
		}
		said = append(said, each)
	}
	return said
}

// A film's details say which of its sound tracks are the original only when its
// own Matroska file says so. A mark on a track marks that track alone, unless it
// is the original, which leaves the unmarked tracks not original. A film that is
// not Matroska says nothing, though its file names a dub.
func TestAFilmsDetailsSayWhichSoundIsOriginalFromItsMatroskaFileOnly(t *testing.T) {
	deploy := started(t)
	deploy.putContent("Marked Tide (2004).mkv", threeSounds(t, ".mkv", "-disposition:a:0", "original", "-disposition:a:1", "dub"))
	deploy.putContent("Dubbed Tide (2004).mkv", threeSounds(t, ".mkv", "-disposition:a:1", "dub"))
	deploy.putContent("Plain Tide (2004).mkv", threeSounds(t, ".mkv"))
	deploy.putContent("Named Tide (2004).mp4", threeSounds(t, ".mp4", "-disposition:a:0", "dub"))
	deploy.scan()
	deploy.awaitReading()

	original := `{"original":true,"originalSource":"file"}`
	notOriginal := `{"original":false,"originalSource":"file"}`
	for _, each := range []struct{ name, want string }{
		{"Marked Tide", "[" + original + "," + notOriginal + "," + notOriginal + "]"},
		{"Dubbed Tide", "[{}," + notOriginal + ",{}]"},
		{"Plain Tide", "[{},{},{}]"},
		{"Named Tide", "[{},{},{}]"},
	} {
		versions := objects(t, deploy.details(deploy.titleID("films", each.name, "")), "versions")
		if len(versions) != 1 {
			t.Fatalf("%s has %d versions, want one", each.name, len(versions))
		}
		same(t, each.name+"'s sound tracks", whichSoundIsOriginal(t, versions[0]), each.want)
	}
}
