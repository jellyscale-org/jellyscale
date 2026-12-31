package library

import (
	"context"
	"encoding/json"
	"fmt"

	"jellyscale/internal/store"
)

// ReadDolbyVisionP7Layer reads only the first decoded frame's side data for
// container stream streamIndex, pinned to object.ETag, and classifies a Dolby
// Vision Profile 7 enhancement layer as "mel", "fel", or "unknown". It reuses
// the same confined, background-priority ffprobe path and NLQ classifier as
// full film inspection without reading chapters, indexes, or other tracks.
func ReadDolbyVisionP7Layer(ctx context.Context, films store.Store, object store.Object, streamIndex int) (string, error) {
	if streamIndex < 0 {
		return "", fmt.Errorf("invalid video stream index %d", streamIndex)
	}
	var frame json.RawMessage
	idx := streamIndex
	err := Open(films, object).withInput(ctx, func(input string, _ *servedStore, reading *readingInput) error {
		var err error
		frame, err = readFirstFrameLook(ctx, input, frameLook{streamIndex: &idx, ignoreChapters: true}, reading)
		return err
	})
	if err != nil {
		return "", err
	}
	return classifyDolbyVisionP7Layer(frame), nil
}
