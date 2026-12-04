package contract

import (
	"fmt"
	"maps"
	"net/http"

	"jellyscale/internal/safelog"
)

// holdLimit is the most of an answer that waits, unsent, for its operation to
// end or flush. Until some of it is sent, a crash is still answered as a
// refusal, never as a success cut short.
const holdLimit = 4 << 10

// answerWriter writes an operation's answer through to the client, less that
// first holdLimit. Unwrap gives http.ResponseController the connection's
// deadlines.
type answerWriter struct {
	final  http.ResponseWriter
	status int
	held   []byte
	sent   bool
}

func (answer *answerWriter) Header() http.Header { return answer.final.Header() }

func (answer *answerWriter) WriteHeader(status int) {
	if answer.status == 0 {
		answer.status = status
	}
}

func (answer *answerWriter) Write(data []byte) (int, error) {
	if !answer.sent && len(answer.held)+len(data) <= holdLimit {
		answer.held = append(answer.held, data...)
		return len(data), nil
	}
	if err := answer.send(); err != nil {
		return 0, err
	}
	return answer.final.Write(data)
}

func (answer *answerWriter) FlushError() error {
	if err := answer.send(); err != nil {
		return err
	}
	return http.NewResponseController(answer.final).Flush()
}

func (answer *answerWriter) Unwrap() http.ResponseWriter { return answer.final }

// send passes on the status and what is held. It does so once.
func (answer *answerWriter) send() error {
	if answer.sent {
		return nil
	}
	answer.sent = true
	if answer.status == 0 {
		answer.status = http.StatusOK
	}
	answer.final.WriteHeader(answer.status)
	_, err := answer.final.Write(answer.held)
	answer.held = nil
	return err
}

// guard runs one operation. A panic is named in the log and its value never
// written. Before anything is sent it becomes a refusal from the one writer;
// afterwards only a broken connection can tell the client the answer failed.
func guard(operation string, final http.ResponseWriter, run func(http.ResponseWriter)) {
	headers := final.Header().Clone()
	answer := &answerWriter{final: final}
	defer func() {
		if recovered := recover(); recovered == nil {
			return
		} else {
			LogFailureDetail(operation, "a crash at "+CrashLocation(), panicDetail(recovered))
		}
		if answer.sent {
			panic(http.ErrAbortHandler)
		}
		clear(final.Header())
		maps.Copy(final.Header(), headers)
		writeRefusal(final, http.StatusInternalServerError, "failed", "retry")
	}()
	run(answer)
	if err := answer.send(); err != nil {
		LogFailureDetail(operation, "an unexpected error at "+Location(), safelog.Detail(err))
	}
}

func panicDetail(recovered any) string {
	if err, ok := recovered.(error); ok {
		return safelog.Detail(err)
	}
	return fmt.Sprint(recovered)
}
