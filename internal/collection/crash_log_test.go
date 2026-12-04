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

	"jellyscale/internal/safelog"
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

// A crash while reading or checking a film is logged as a crash with base-name
// stack frames: with detailed logs off it never carries the panic value or path;
// with detailed logs on it carries the panic value in detail with secrets redacted.
func TestCollectionCrashesLogSafeCauseAndBaseNameFrames(t *testing.T) {
	const (
		secretTitle = "Sample Secret Film (2024)"
		secretPath  = "/media/private/" + secretTitle + "/film.mkv"
		s3Secret    = "SECRET_CRASH_CRED_999"
	)

	runCrashes := func(detailed bool) string {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(safelog.Handler(&buf, detailed, s3Secret)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		reader := &Reader{
			Locations: []Location{{Name: "films", Files: panicStore{panicValue: "boom on " + secretPath + " with " + s3Secret}}},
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
		return buf.String()
	}

	offRaw := runCrashes(false)
	for _, forbidden := range []string{secretTitle, secretPath, s3Secret, "/internal/collection/", "goroutine "} {
		if strings.Contains(offRaw, forbidden) {
			t.Fatalf("detail-off crash log leaked %q:\n%s", forbidden, offRaw)
		}
	}
	offLines := strings.Split(strings.TrimSpace(offRaw), "\n")
	if len(offLines) != 3 {
		t.Fatalf("got %d crash log lines, want 3:\n%s", len(offLines), offRaw)
	}
	for _, line := range offLines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		if got, _ := record["crash"].(string); got != "string" {
			t.Errorf("crash = %q, want %q in %s", got, "string", line)
		}
		if _, hasDetail := record["detail"]; hasDetail {
			t.Errorf("detail-off crash log should omit detail: %s", line)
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

	onRaw := runCrashes(true)
	if strings.Contains(onRaw, s3Secret) {
		t.Fatalf("detail-on crash log leaked secret:\n%s", onRaw)
	}
	for _, line := range strings.Split(strings.TrimSpace(onRaw), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", line, err)
		}
		detail, _ := record["detail"].(string)
		if !strings.Contains(detail, secretPath) || !strings.Contains(detail, "[secret]") {
			t.Errorf("detail-on crash log detail = %q, want panic text with redacted secret", detail)
		}
	}
}
