package store_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"

	"jellyscale/internal/store"
)

// zeros is a file of zeros that can only read and seek, as the segment a worker
// uploads can. It holds none of its bytes, and counts those read from it.
type zeros struct {
	size, position int64
	read           atomic.Int64
}

func (file *zeros) Read(into []byte) (int, error) {
	if file.position >= file.size {
		return 0, io.EOF
	}
	count := int(min(int64(len(into)), file.size-file.position))
	clear(into[:count])
	file.position += int64(count)
	file.read.Add(int64(count))
	return count, nil
}

func (file *zeros) Seek(offset int64, whence int) (int64, error) {
	from := map[int]int64{io.SeekStart: 0, io.SeekCurrent: file.position, io.SeekEnd: file.size}[whence]
	file.position = from + offset
	return file.position, nil
}

// A body that can seek is read while it is sent, so that a slow upload is seen
// to progress, and is never held in memory first.
func TestAPutReadsASeekingBodyWhileItSendsIt(test *testing.T) {
	// Far more than a loopback connection holds, so the store's first byte
	// arrives long before the last one can have been read to be sent.
	const size = 64 << 20
	body := &zeros{size: size}
	var readAtArrival, received atomic.Int64
	endpoint, _ := fakeS3(test, func(writer http.ResponseWriter, request *http.Request) {
		var first [1]byte
		if _, err := io.ReadFull(request.Body, first[:]); err != nil {
			test.Error(err)
		}
		readAtArrival.Store(body.read.Load())
		rest, err := io.Copy(io.Discard, request.Body)
		if err != nil {
			test.Error(err)
		}
		received.Store(rest + 1)
		writer.Header().Set("ETag", `"stored"`)
	})
	objects := s3At(test, endpoint, "")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := objects.Put(context.Background(), "segments/spec/0.mp4", body); err != nil {
		test.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// The store may be sent the bytes in signed chunks, which add to their number.
	if received.Load() < size {
		test.Fatalf("the store received %d bytes of %d", received.Load(), size)
	}
	if after := body.read.Load(); after <= readAtArrival.Load() {
		test.Errorf("all %d bytes read of the body had been read when its first byte reached the store: none was read while sending", after)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/2 {
		test.Errorf("putting a %d MB body allocated %d MB", size>>20, allocated>>20)
	}
}

var errDiskBroke = errors.New("the disk under the body broke")

// brokenFile seeks, and fails when it is read.
type brokenFile struct{ zeros }

func (*brokenFile) Read([]byte) (int, error) { return 0, errDiskBroke }

// A body that can't be read fails the Put with its own error, which is not the
// store's fault.
func TestAPutOfABodyThatCantBeReadFailsWithTheBodysError(test *testing.T) {
	endpoint, _ := fakeS3(test, func(writer http.ResponseWriter, request *http.Request) {
		io.Copy(io.Discard, request.Body) //nolint:errcheck
	})
	err := s3At(test, endpoint, "").Put(context.Background(), "segments/spec/0.mp4", &brokenFile{zeros{size: 1000}})
	if !errors.Is(err, errDiskBroke) {
		test.Fatalf("Put of a body that can't be read: %v; want the body's own error", err)
	}
	for _, fault := range []error{store.ErrUnreachable, store.ErrFailed, store.ErrTimeout} {
		if errors.Is(err, fault) {
			test.Errorf("the body's error is blamed on the store: %v", err)
		}
	}
}
