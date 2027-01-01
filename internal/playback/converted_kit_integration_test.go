//go:build integration

package playback_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

var (
	// hlsLink is the link of a playback sent as an HLS stream.
	hlsLink = regexp.MustCompile(`^/api/stream/v1/playbacks/[A-Za-z0-9_-]{43}/main\.m3u8$`)
	mp4Link = regexp.MustCompile(`^/api/stream/v1/playbacks/[A-Za-z0-9_-]{43}/film\.mp4$`)
)

// mp4Browser is a browser's statement: it plays H.264 and stereo AAC, from an
// MP4 file or over HLS, and only a file's default sound.
func mp4Browser() map[string]any {
	return map[string]any{
		"delivery":  []string{"file", "hls"},
		"file":      map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
		"subtitles": map[string]any{"externalText": []string{"webvtt"}},
		"video":     phone()["video"],
		"audio":     []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
}

// surround is an H.264 film of seconds, a keyframe every 2 s, with one 5.1 AC-3
// sound track, in a container of the extension.
func surround(t *testing.T, extension, color string, seconds int) []byte {
	t.Helper()
	return made(t, extension, "-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=320x180:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds), "-ac", "6", "-c:a", "ac3",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
}

// stereo is surround with one stereo AAC track.
func stereo(t *testing.T, extension, color string, seconds int) []byte {
	t.Helper()
	return made(t, extension, "-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=320x180:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds), "-ac", "2", "-c:a", "aac",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
}

// converted is what an app keeps of a Play answer sent as an HLS stream.
type converted struct {
	ID            string `json:"id"`
	VersionID     string `json:"versionId"`
	Delivery      string `json:"delivery"`
	Link          string `json:"link"`
	StartMs       int64  `json:"startMs"`
	StreamStartMs *int64 `json:"streamStartMs"`
}

// playedConverted asks to play and fails the check unless it plays as an HLS stream.
// pickedCopy asks for the plain copy by name. A picked rendition is never moved to another stream, so a failed job
// ends its playback.
func (deploy *rig) pickedCopy(titleID string) map[string]any {
	deploy.t.Helper()
	return map[string]any{"titleId": titleID, "versionId": deploy.onlyVersion(titleID).ID,
		"renditionId": "original", "device": mp4Browser()}
}

func (deploy *rig) playedConverted(request map[string]any) converted {
	deploy.t.Helper()
	var got converted
	deploy.decode(deploy.play(deploy.credential, request), http.StatusCreated, &got)
	if got.Delivery != "hls" || !hlsLink.MatchString(got.Link) || got.StreamStartMs == nil {
		deploy.t.Fatalf("played %+v, want an HLS stream with its start", got)
	}
	return got
}

// in is a name in the playback's folder.
func (playing converted) in(name string) string {
	return path.Dir(playing.Link) + "/" + name
}

// mediaPlaylist is the lines of the stream's media playlist, and the folder it lists its names in.
func (deploy *rig) mediaPlaylist(playing converted) (folder string, lines []string) {
	deploy.t.Helper()
	master := fetch(deploy.t, deploy.base, playing.Link, nil)
	if master.status != http.StatusOK || master.header.Get("Content-Type") != "application/vnd.apple.mpegurl" {
		deploy.t.Fatalf("the playlist: %d %s %s", master.status, master.header.Get("Content-Type"), master.body)
	}
	variant := ""
	for _, line := range strings.Split(string(master.body), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			variant = line
		}
	}
	media := fetch(deploy.t, deploy.base, playing.in(variant), nil)
	if media.status != http.StatusOK {
		deploy.t.Fatalf("the stream's playlist %s: %d %s", variant, media.status, media.body)
	}
	return path.Dir(variant), strings.Split(string(media.body), "\n")
}

// segmentNames are the names the picture's playlist lists, its init segment first.
func (deploy *rig) segmentNames(playing converted) []string {
	deploy.t.Helper()
	return namesListed(deploy.mediaPlaylist(playing))
}

// namesListed are the names a media playlist in folder lists, its init segment first.
func namesListed(folder string, lines []string) []string {
	var names []string
	for _, line := range lines {
		if uri, ok := strings.CutPrefix(line, `#EXT-X-MAP:URI="`); ok {
			names = append(names, folder+"/"+strings.TrimSuffix(uri, `"`))
			continue
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			names = append(names, folder+"/"+line)
		}
	}
	return names
}

// defaultSound is the names of the sound stream a player plays beside the picture, or none where
// the picture's stream holds the sound.
func (deploy *rig) defaultSound(playing converted) []string {
	deploy.t.Helper()
	master := fetch(deploy.t, deploy.base, playing.Link, nil)
	for _, line := range strings.Split(string(master.body), "\n") {
		_, uri, named := strings.Cut(line, `URI="`)
		if !named || !strings.HasPrefix(line, "#EXT-X-MEDIA:TYPE=AUDIO,") || !strings.Contains(line, ",DEFAULT=YES") {
			continue
		}
		uri, _, _ = strings.Cut(uri, `"`)
		media := fetch(deploy.t, deploy.base, playing.in(uri), nil)
		if media.status != http.StatusOK {
			deploy.t.Fatalf("the sound's playlist %s: %d %s", uri, media.status, media.body)
		}
		return namesListed(path.Dir(uri), strings.Split(string(media.body), "\n"))
	}
	return nil
}

// segmentSeconds are the lengths the stream's playlist gives its segments, in the order it lists them.
func (deploy *rig) segmentSeconds(playing converted) []float64 {
	deploy.t.Helper()
	_, lines := deploy.mediaPlaylist(playing)
	var lengths []float64
	for _, line := range lines {
		if listed, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			seconds, _, _ := strings.Cut(listed, ",")
			length, err := strconv.ParseFloat(seconds, 64)
			if err != nil {
				deploy.t.Fatalf("the playlist's length %q: %v", line, err)
			}
			lengths = append(lengths, length)
		}
	}
	return lengths
}

// segment asks for one name of the playback's folder until it is answered with
// something other than unavailable, as a player retries a passing wait.
func (deploy *rig) segment(playing converted, name string) answer {
	deploy.t.Helper()
	deadline := time.Now().Add(hangBound)
	for {
		got := fetch(deploy.t, deploy.base, playing.in(name), nil)
		if got.status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			return got
		}
		time.Sleep(time.Duration(max(1, retryAfter(got))) * time.Second)
	}
}

// segmentAfterMoves asks for a segment of the picture as a player does: a failed job moves the playback to another
// stream before it ends, so each stream is asked in turn.
func (deploy *rig) segmentAfterMoves(playing converted, name string) answer {
	deploy.t.Helper()
	folder, _ := deploy.mediaPlaylist(playing)
	got := deploy.segment(playing, folder+"/"+name)
	for move := 1; got.status == http.StatusConflict && move < 10; move++ {
		got = deploy.segment(playing, fmt.Sprintf("p%d/%s", move, name))
	}
	return got
}

func retryAfter(got answer) int {
	seconds, _ := strconv.Atoi(got.header.Get("Retry-After"))
	return seconds
}

// whole is the film as a player gets it: the init segment and every segment of its stream and,
// where the sound comes as its own stream, that one's put beside the picture.
func (deploy *rig) whole(playing converted) []byte {
	deploy.t.Helper()
	picture := deploy.joined(playing, deploy.segmentNames(playing))
	names := deploy.defaultSound(playing)
	if names == nil {
		return picture
	}
	return deploy.together(picture, deploy.joined(playing, names))
}

// together puts a picture's bytes and its sound's into one stream.
func (deploy *rig) together(picture, heard []byte) []byte {
	deploy.t.Helper()
	dir := deploy.t.TempDir()
	video, sound, both := filepath.Join(dir, "v.mp4"), filepath.Join(dir, "a.mp4"), filepath.Join(dir, "both.mp4")
	writeText(deploy.t, video, string(picture))
	writeText(deploy.t, sound, string(heard))
	// The two streams share one clock, which is kept.
	if out, err := testenv.Command(deploy.t, "ffmpeg", "-v", "error", "-copyts", "-i", video, "-i", sound,
		"-map", "0:v", "-map", "1:a", "-c", "copy", "-fflags", "+bitexact", both).CombinedOutput(); err != nil {
		deploy.t.Fatalf("putting the picture and the sound together: %v: %s", err, out)
	}
	content, err := os.ReadFile(both)
	if err != nil {
		deploy.t.Fatal(err)
	}
	return content
}

// joined is the segments of names, asked and put one after the other.
func (deploy *rig) joined(playing converted, names []string) []byte {
	deploy.t.Helper()
	var joined []byte
	for _, name := range names {
		got := deploy.segment(playing, name)
		if got.status != http.StatusOK || got.header.Get("Content-Type") != "video/mp4" {
			deploy.t.Fatalf("%s: %d %s", name, got.status, got.body)
		}
		joined = append(joined, got.body...)
	}
	return joined
}

// probed is ffprobe's answer for one stream of a file: entries are
// show_entries' list, and the answer one line per packet or stream. Fields are
// read by name because ffprobe orders them itself, and differently between
// versions (ffmpeg 6.1: codec_name,width,height,level).
func probed(t *testing.T, content []byte, selected, entries string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "probed")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", selected, "-show_entries", entries, "-of", "json", file).Output()
	if err != nil {
		t.Fatalf("ffprobe %s %s: %v", selected, entries, err)
	}
	var answer map[string][]map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(out)))
	decoder.UseNumber()
	if err := decoder.Decode(&answer); err != nil {
		t.Fatalf("reading ffprobe's answer: %v", err)
	}
	_, asked, _ := strings.Cut(entries, "=")
	names := strings.Split(asked, ",")
	var lines []string
	for _, section := range []string{"streams", "packets"} {
		for _, item := range answer[section] {
			values := make([]string, len(names))
			for at, name := range names {
				values[at] = fmt.Sprint(item[name])
			}
			lines = append(lines, strings.Join(values, ","))
		}
	}
	return strings.Join(lines, "\n")
}

// sql runs a statement on the installation's database, as an operator could.
func (deploy *rig) sql(statement string, args ...any) {
	deploy.t.Helper()
	servertest.RunSQL(deploy.t, deploy.db.Name, statement, args...)
}

// madePath is where the installation keeps what it makes, on disk.
func (deploy *rig) madePath() string {
	deploy.t.Helper()
	for _, line := range deploy.lines {
		if made, ok := strings.CutPrefix(line, "location.made.path = "); ok {
			return made
		}
	}
	deploy.t.Fatal("the installation keeps what it makes nowhere on disk")
	return ""
}

// anotherWorker starts one more worker in-process with the Go options given.
func (deploy *rig) anotherWorker(options ...workerOptions) workerHandle {
	deploy.t.Helper()
	var opts workerOptions
	if len(options) > 0 {
		opts = options[0]
	}
	return deploy.startWorkerInProcess(opts, false)
}

// waitForNoWorker waits until no worker is recorded as running.
func (deploy *rig) waitForNoWorker() {
	deploy.t.Helper()
	servertest.WaitUntil(deploy.t, "no worker to be running", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_nodes WHERE roles = 'worker'`) == 0
	})
}

// ffmpegStates are the states (R, S, T and so on) of the ffmpeg processes the
// worker runs, from the kernel's own record.
func ffmpegStates(t *testing.T, worker workerHandle) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for _, entry := range entries {
		stat, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...
		open, closing := strings.IndexByte(string(stat), '('), strings.LastIndexByte(string(stat), ')')
		if open < 0 || closing < open {
			continue
		}
		fields := strings.Fields(string(stat)[closing+1:])
		if string(stat)[open+1:closing] != "ffmpeg" || len(fields) < 2 || fields[1] != strconv.Itoa(worker.PID()) {
			continue
		}
		states = append(states, fields[0])
	}
	return states
}
