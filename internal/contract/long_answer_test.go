package contract

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// An answer longer than what is held back is sent without a flush, so a panic
// after it breaks the connection. Its handler can set the write deadline.
func TestALongAnswerIsSentUnflushedAndKeepsItsWriteDeadline(t *testing.T) {
	captureLog(t, io.Discard)
	deadlines := make(chan error, 1)
	url := streamServer(t, "stream-long", func(writer http.ResponseWriter) {
		deadlines <- http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(time.Hour))
		_, _ = writer.Write([]byte(strings.Repeat("x", 16*holdLimit)))
		panic("js301 probe: a crash after a long write")
	})

	response, err := (&http.Client{Timeout: reachBound}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || err == nil {
		t.Errorf("status %d, read error %v; want a 200 that breaks off", response.StatusCode, err)
	}
	if strings.Contains(string(body), "reason") {
		t.Errorf("a refusal reached the client inside the success")
	}
	if err := <-deadlines; err != nil {
		t.Errorf("the handler could not set a write deadline: %v", err)
	}
}
