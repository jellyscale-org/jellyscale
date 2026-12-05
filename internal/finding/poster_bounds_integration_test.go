//go:build integration

package finding_test

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bigPosterBytes is the largest picture a scan chooses, and so the largest
// poster: larger than what the kernel buffers between stream and a client that
// stops reading, so its send is still in progress while a check acts.
const bigPosterBytes = 10 << 20

// postersBound only ends a wait that never comes: a right build answers in
// well under a tenth of it.
const postersBound = 2 * time.Minute

// postersRig is a deployment with a large and a small poster, scanned, and the
// links its list gives them.
type postersRig struct {
	*deployment
	big, small         []byte
	bigLink, smallLink string
}

func newPostersRig(t *testing.T) postersRig {
	t.Helper()
	wantBuffersSmallerThan(t, bigPosterBytes)
	deploy := started(t)
	rig := postersRig{deployment: deploy, big: noise(t, bigPosterBytes), small: picture(t, 90)}
	deploy.put("Wide Sea (2010).mkv", "Small Isle (2011).mkv")
	deploy.putContent("Wide Sea (2010).jpg", rig.big)
	deploy.putContent("Small Isle (2011).png", rig.small)
	deploy.scan()
	rig.bigLink = deploy.posterOf("films", deploy.titleID("films", "Wide Sea", ""))
	rig.smallLink = deploy.posterOf("films", deploy.titleID("films", "Small Isle", ""))
	if rig.bigLink == "" || rig.smallLink == "" {
		t.Fatalf("the posters were not chosen: %q, %q", rig.bigLink, rig.smallLink)
	}
	return rig
}

// wantBuffersSmallerThan fails unless the most the kernel buffers for a sending
// socket is under half of size, so that a send of size bytes to a client that
// stops reading cannot finish.
func wantBuffersSmallerThan(t *testing.T, size int) {
	t.Helper()
	raw, err := os.ReadFile("/proc/sys/net/ipv4/tcp_wmem")
	if err != nil {
		t.Fatalf("the check needs the machine's socket buffer sizes: %v", err)
	}
	fields := strings.Fields(string(raw))
	largest, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil || largest*2 > size {
		t.Fatalf("a socket may buffer %s bytes; the checks need a poster over twice that, and theirs is %d", fields[len(fields)-1], size)
	}
}

// A request for a poster holds a store read only until the store answers: forty
// clients that stop reading a large poster leave every read slot free, and the
// next client gets its poster whole. At production timings.
func TestPostersSentToClientsThatStopReadingHoldNoReadSlot(t *testing.T) {
	rig := newPostersRig(t)
	stream := rig.startStream()
	for client := range 40 {
		stuck := openSlow(t, stream, rig.bigLink)
		if stuck.status != http.StatusOK {
			t.Fatalf("stuck client %d: status %d, want 200", client, stuck.status)
		}
	}
	wantPoster(t, "the poster of a client after forty stuck ones", getAt(t, stream, "", rig.bigLink), rig.big, "image/jpeg")
}

// Sends are bounded, and a client that stops reading is cut when it takes no
// byte for the progress deadline, so the next request gets the send. The
// deadline is 1 s here, not 30 s: what is checked is that it applies.
func TestAPosterSendIsCutWhenItsClientStopsReadingAndSendsAreBounded(t *testing.T) {
	rig := newPostersRig(t)

	t.Run("bounded", func(t *testing.T) {
		stream := rig.startStream("JELLYSCALE_TEST_POSTER_SENDS=1", "JELLYSCALE_TEST_POSTER_WAIT=1s")
		stuck := openSlow(t, stream, rig.bigLink)
		if stuck.status != http.StatusOK {
			t.Fatalf("the stuck client: status %d, want 200", stuck.status)
		}
		wantRefused(t, "a poster while the one send is held", getAt(t, stream, "", rig.smallLink), http.StatusTooManyRequests, "too-busy", "retry")
	})

	t.Run("cut", func(t *testing.T) {
		stream := rig.startStream("JELLYSCALE_TEST_POSTER_SENDS=1", "JELLYSCALE_TEST_SEND_PROGRESS=1s")
		stuck := openSlow(t, stream, rig.bigLink)
		if stuck.status != http.StatusOK {
			t.Fatalf("the stuck client: status %d, want 200", stuck.status)
		}
		wantPoster(t, "a poster waiting for the one send", getAt(t, stream, "", rig.smallLink), rig.small, "image/png")
		if _, whole := stuck.readAll(); whole {
			t.Error("the client that stopped reading got its whole poster; its send was not cut")
		}
	})
}

// A slow client gets its whole poster: a send has a deadline on progress, never
// on its total time, and the server's read timeout (15 s) ends only the reading
// of a request. The server's total write timeout is 1 s here and the progress
// deadline 2 s; the client takes longer than the read timeout in all, never
// longer than the progress deadline between two reads.
func TestASlowClientGetsItsWholePoster(t *testing.T) {
	rig := newPostersRig(t)
	stream := rig.startStream("JELLYSCALE_TEST_STREAM_WRITE_TIMEOUT=1s", "JELLYSCALE_TEST_SEND_PROGRESS=2s")
	slow := openSlow(t, stream, rig.bigLink)
	if slow.status != http.StatusOK {
		t.Fatalf("status %d, want 200", slow.status)
	}
	read, sum := slow.readAtPace(t, 1<<20, 1600*time.Millisecond)
	if read != int64(len(rig.big)) || sum != digest(rig.big) {
		t.Errorf("the slow client got %d of %d bytes, or other bytes; want the whole poster", read, len(rig.big))
	}
}

// A request that declares a body and never sends it holds its send only until
// the server's read timeout ends the wait for that body: then it is answered or
// its connection closed, and the one send is free again. At production timings
// but for the number of sends.
func TestARequestThatNeverSendsItsDeclaredBodyGivesBackItsSend(t *testing.T) {
	rig := newPostersRig(t)
	stream := rig.startStream("JELLYSCALE_TEST_POSTER_SENDS=1")
	conn, err := net.Dial("tcp", strings.TrimPrefix(stream, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: poster\r\nContent-Length: 1000\r\n\r\n", rig.smallLink); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(postersBound)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the request that never sent its body was neither answered nor closed within %v; it holds the one send", postersBound)
	}
	wantPoster(t, "a poster after the stuck request", getAt(t, stream, "", rig.smallLink), rig.small, "image/png")
}

// At most 32 store reads run at once. A request that finds none free waits, up
// to 1 s here, then is too-busy; with production's 10 s wait it gets its poster
// once a read is free. Every read waits until 34 requests have taken a read or
// found none free: until then 32 requests hold the reads and the rest wait.
func TestPosterReadsAreBoundedAndARequestWaitsForOne(t *testing.T) {
	rig := newPostersRig(t)

	t.Run("refused after its wait", func(t *testing.T) {
		stream := rig.startStream("JELLYSCALE_TEST_POSTER_GATE=34", "JELLYSCALE_TEST_POSTER_WAIT=1s")
		answers := askAtOnce(t, stream, rig.smallLink, 33)
		select {
		case first := <-answers:
			wantRefused(t, "the request beyond the 32 reads", first, http.StatusTooManyRequests, "too-busy", "retry")
		case <-time.After(postersBound):
			t.Fatalf("no answer within %v while 33 requests wait for a gate that holds 32 reads", postersBound)
		}
		getAt(t, stream, "", rig.smallLink) // The 34th, which opens the gate whatever it is answered.
		for held := range 32 {
			wantPoster(t, "a request that held a read "+strconv.Itoa(held), awaitAnswer(t, answers), rig.small, "image/png")
		}
	})

	t.Run("served after its wait", func(t *testing.T) {
		stream := rig.startStream("JELLYSCALE_TEST_POSTER_GATE=34")
		answers := askAtOnce(t, stream, rig.smallLink, 34)
		for request := range 34 {
			wantPoster(t, "request "+strconv.Itoa(request), awaitAnswer(t, answers), rig.small, "image/png")
		}
	})
}

// askAtOnce sends count requests for a link at once, each on its own connection,
// and gives each answer as it comes.
func askAtOnce(t *testing.T, base, link string, count int) <-chan answer {
	t.Helper()
	answers := make(chan answer, count)
	client := &http.Client{Timeout: postersBound, Transport: &http.Transport{DisableKeepAlives: true}}
	for range count {
		go func() {
			response, err := client.Get(base + link)
			if err != nil {
				answers <- answer{body: []byte(err.Error())}
				return
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				body = []byte(err.Error())
			}
			answers <- answer{status: response.StatusCode, header: response.Header, body: body}
		}()
	}
	return answers
}

func awaitAnswer(t *testing.T, answers <-chan answer) answer {
	t.Helper()
	select {
	case got := <-answers:
		return got
	case <-time.After(postersBound):
		t.Fatalf("no answer within %v", postersBound)
		return answer{}
	}
}

// slowClient reads one answer at a pace the check sets, through a socket whose
// receive buffer is small, so that what it has not read stays on the server's
// side of the connection.
type slowClient struct {
	status int
	body   io.ReadCloser
	length int64
}

// openSlow sends a GET of link to base and returns once the answer's headers
// are in, without reading its body.
func openSlow(t *testing.T, base, link string) *slowClient {
	t.Helper()
	dialer := &net.Dialer{Control: func(_, _ string, raw syscall.RawConn) error {
		var setErr error
		err := raw.Control(func(fd uintptr) { setErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
		return cmp.Or(err, setErr)
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	response, err := (&http.Client{Transport: transport}).Get(base + link)
	if err != nil {
		t.Fatalf("GET %s: %v", link, err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return &slowClient{status: response.StatusCode, body: response.Body, length: response.ContentLength}
}

// readAll reads the rest of the answer as fast as it comes, and says whether
// the answer was whole.
func (client *slowClient) readAll() ([]byte, bool) {
	content, err := io.ReadAll(client.body)
	return content, err == nil && int64(len(content)) == client.length
}

// readAtPace reads chunk bytes, waits pause, and repeats until the answer ends
// or is cut. It returns how much it read and the SHA-256 of it.
func (client *slowClient) readAtPace(t *testing.T, chunk int, pause time.Duration) (int64, string) {
	t.Helper()
	var read int64
	hash := sha256.New()
	buffer := make([]byte, chunk)
	for {
		count, err := io.ReadFull(client.body, buffer)
		read += int64(count)
		hash.Write(buffer[:count])
		if err != nil {
			return read, hex.EncodeToString(hash.Sum(nil))
		}
		time.Sleep(pause)
	}
}
