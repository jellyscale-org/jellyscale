package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

type panicStore struct {
	panicValue any
}

func (s panicStore) Check(context.Context) string { return "" }
func (s panicStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	panic(s.panicValue)
}
func (s panicStore) Stat(context.Context, string) (store.Object, error) {
	panic(s.panicValue)
}
func (s panicStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	panic(s.panicValue)
}
func (s panicStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	panic(s.panicValue)
}
func (s panicStore) Put(context.Context, string, io.Reader) error {
	panic(s.panicValue)
}
func (s panicStore) Delete(context.Context, string) error {
	panic(s.panicValue)
}

// A crash while reading or checking a film is still logged as a crash, never
// carries the raw panic value or local file paths, and keeps at most 8 base-name
// stack frames.
func TestCollectionCrashesLogSafeCauseAndBaseNameFrames(t *testing.T) {
	const secretTitle = "Sample Secret Film (2024)"
	const secretPath = "/media/private/" + secretTitle + "/film.mkv"

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	reader := &Reader{
		Locations: []Location{{Name: "films", Files: panicStore{panicValue: "boom on " + secretPath}}},
	}

	_, err := reader.readFilm(context.Background(), readingJob{
		copyJob:   copyJob{sourceID: "src-1", location: "films", key: "film.mkv", size: 64, etag: "v1"},
		readingID: "read-1",
	})
	if !errors.Is(err, errCrashed) {
		t.Fatalf("readFilm returned %v, want errCrashed", err)
	}

	_, err = reader.examine(context.Background(), checkJob{
		copyJob: copyJob{sourceID: "src-1", location: "films", key: "film.mkv", size: 64, etag: "v1"},
	})
	if !errors.Is(err, errCrashed) {
		t.Fatalf("examine returned %v, want errCrashed", err)
	}

	_, err = reader.readBesideFile(context.Background(), besideReadingJob{
		besideJob: besideJob{sourceID: "src-1", location: "films", key: "film.en.sup"},
		readingID: "read-2",
		video:     "film.mkv",
		checked:   "v1",
	})
	if !errors.Is(err, errCrashed) {
		t.Fatalf("readBesideFile returned %v, want errCrashed", err)
	}

	raw := buf.String()
	if strings.Contains(raw, secretTitle) || strings.Contains(raw, secretPath) {
		t.Fatalf("crash log leaked panic value:\n%s", raw)
	}
	if strings.Contains(raw, "/internal/collection/") || strings.Contains(raw, "goroutine ") {
		t.Fatalf("crash log leaked local paths or raw debug.Stack:\n%s", raw)
	}

	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d crash log lines, want 3:\n%s", len(lines), raw)
	}
	for _, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		if got, _ := record["crash"].(string); got != "string" {
			t.Errorf("crash = %q, want %q in %s", got, "string", line)
		}
		stack, _ := record["stack"].(string)
		if stack == "" {
			t.Errorf("empty stack in %s", line)
		}
		frames := strings.Split(stack, "; ")
		if len(frames) > 8 {
			t.Errorf("got %d stack frames, want at most 8: %s", len(frames), stack)
		}
		for _, frame := range frames {
			filePart, _, _ := strings.Cut(frame, " ")
			if strings.Contains(filePart, "/") {
				t.Errorf("stack frame file contains path separator: %q", frame)
			}
		}
	}
}
