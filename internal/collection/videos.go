package collection

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"jellyscale/internal/store"
)

var videoExtensions = []string{".mkv", ".mp4", ".m4v", ".mov", ".avi", ".wmv", ".webm", ".mpg", ".mpeg", ".ts", ".m2ts", ".vob", ".iso"}

var imageExtensions = []string{".jpg", ".jpeg", ".png", ".webp"} // In the order a picture is chosen by.

func isVideo(key string) bool {
	return slices.Contains(videoExtensions, strings.ToLower(path.Ext(key)))
}

func isImage(key string) bool {
	return slices.Contains(imageExtensions, strings.ToLower(path.Ext(key)))
}

// hasDotPart says whether a file, or a folder it is in, has a name that starts
// with a dot.
func hasDotPart(key string) bool {
	return strings.HasPrefix(key, ".") || strings.Contains(key, "/.")
}

// video is one thing a location holds that may be a film or an episode.
type video struct {
	Key     string // A disc folder's is the folder that holds BDMV or VIDEO_TS.
	Token   string // The version: it changes when the content does.
	Size    int64
	Disc    bool
	Streams []store.Object // A disc folder's stream files, in key order.
}

type discFolder struct {
	Key     string
	part    string // The BDMV or VIDEO_TS folder.
	Streams []store.Object
}

// discPart finds the folder of a disc that a key is inside.
func discPart(key string) (disc, part string, ok bool) {
	parts := strings.Split(key, "/")
	for index, name := range parts[:len(parts)-1] {
		if strings.EqualFold(name, "BDMV") || strings.EqualFold(name, "VIDEO_TS") {
			return path.Join(parts[:index]...), path.Join(parts[:index+1]...), true
		}
	}
	return "", "", false
}

// isStream says whether a file under part holds a disc's picture.
func isStream(key, part string) bool {
	rest := strings.ToLower(strings.TrimPrefix(key, part+"/"))
	if strings.EqualFold(path.Base(part), "BDMV") {
		return strings.HasPrefix(rest, "stream/") && strings.Count(rest, "/") == 1 && path.Ext(rest) == ".m2ts"
	}
	return !strings.Contains(rest, "/") && path.Ext(rest) == ".vob"
}

// splitDiscs separates the videos that are files from the disc folders, whose
// files are never videos of their own.
func splitDiscs(objects []store.Object) (videos []video, discs []discFolder) {
	byKey := map[string]discFolder{}
	for _, object := range objects {
		disc, part, inDisc := discPart(object.Key)
		if !inDisc {
			if isVideo(object.Key) {
				videos = append(videos, video{Key: object.Key, Token: object.ETag, Size: object.Size})
			}
			continue
		}
		folder := byKey[disc]
		folder.Key, folder.part = disc, part
		if isStream(object.Key, part) && !strings.HasPrefix(path.Base(object.Key), ".") {
			folder.Streams = append(folder.Streams, object)
		}
		byKey[disc] = folder
	}
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		discs = append(discs, byKey[key])
	}
	return videos, discs
}

// unreadableKind says whether a video is a disc folder or a disc image, which
// can't be read yet. An image is otherwise a video file like any other: its name,
// its place and its content identify it as they do any file.
func (found video) unreadableKind() bool {
	return found.Disc || strings.EqualFold(path.Ext(found.Key), ".iso")
}

// asVideo is the disc folder as one video, whose version is that of all its
// stream files.
func (folder discFolder) asVideo() video {
	disc := video{Key: folder.Key, Disc: true, Streams: folder.Streams}
	versions := sha256.New()
	for _, stream := range folder.Streams { // Listed in key order.
		fmt.Fprintf(versions, "%s\n%d\n%s\n", stream.Key, stream.Size, stream.ETag)
		disc.Size += stream.Size
	}
	disc.Token = hex.EncodeToString(versions.Sum(nil))
	return disc
}
