package contract

import (
	"bytes"
	"net/http"
)

// bufferedWriter holds an answer until its operation has ended. A panic after
// part of a write would otherwise leave a success on the wire with a refusal
// appended to it.
type bufferedWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
	final  http.ResponseWriter
}

func newBufferedWriter(final http.ResponseWriter) *bufferedWriter {
	return &bufferedWriter{header: final.Header().Clone(), final: final}
}

func (buffer *bufferedWriter) Header() http.Header { return buffer.header }

func (buffer *bufferedWriter) WriteHeader(status int) {
	if buffer.status == 0 {
		buffer.status = status
	}
}

func (buffer *bufferedWriter) Write(data []byte) (int, error) {
	if buffer.status == 0 {
		buffer.status = http.StatusOK
	}
	return buffer.body.Write(data)
}

func (buffer *bufferedWriter) flush() error {
	status := buffer.status
	if status == 0 {
		status = http.StatusOK
	}
	for name, values := range buffer.header {
		buffer.final.Header()[name] = values
	}
	buffer.final.WriteHeader(status)
	_, err := buffer.final.Write(buffer.body.Bytes())
	return err
}

// guard runs one operation. It turns a panic into a refusal from the one writer
// and names the crash in the log; it never writes a panic value.
func guard(operation string, final http.ResponseWriter, answer func(http.ResponseWriter)) {
	buffer := newBufferedWriter(final)
	defer func() {
		if recovered := recover(); recovered != nil {
			LogFailure(operation, "a crash at "+CrashLocation())
			writeRefusal(final, http.StatusInternalServerError, "failed", "retry")
			return
		}
		if err := buffer.flush(); err != nil {
			LogFailure(operation, "an unexpected error at "+Location())
		}
	}()
	answer(buffer)
}
