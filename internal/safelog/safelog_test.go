package safelog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func TestDetailReplacesOAuthRetrieveErrors(tester *testing.T) {
	const (
		secret = "CLIENT_SECRET_VAL_123"
		code   = "AUTH_CODE_VAL_456"
	)

	direct := &oauth2.RetrieveError{
		Response:         &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request"},
		ErrorCode:        "invalid_client",
		ErrorDescription: "bad secret " + secret + " for code " + code,
		Body:             []byte(`{"error":"invalid_client","secret":"` + secret + `"}`),
	}
	if got := Detail(direct); got != "oauth2: HTTP 400 invalid_client" {
		tester.Fatalf("Detail(direct) = %q, want %q", got, "oauth2: HTTP 400 invalid_client")
	}

	wrapped := fmt.Errorf("token exchange failed: %w", direct)
	if got := Detail(wrapped); got != "token exchange failed: oauth2: HTTP 400 invalid_client" {
		tester.Fatalf("Detail(wrapped) = %q, want scrubbed text", got)
	}

	badCode := &oauth2.RetrieveError{
		Response:  &http.Response{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error"},
		ErrorCode: "BAD_CODE_" + secret,
		Body:      []byte("body with " + secret),
	}
	if got := Detail(badCode); got != "oauth2: HTTP 500" {
		tester.Fatalf("Detail(badCode) = %q, want %q", got, "oauth2: HTTP 500")
	}

	nilResp := &oauth2.RetrieveError{ErrorCode: "invalid_grant", ErrorDescription: secret}
	if got := Detail(nilResp); got != "oauth2: HTTP 0 invalid_grant" {
		tester.Fatalf("Detail(nilResp) = %q, want %q", got, "oauth2: HTTP 0 invalid_grant")
	}

	nilRespNoCode := &oauth2.RetrieveError{Body: []byte(secret)}
	if got := Detail(nilRespNoCode); got != "oauth2: HTTP 0" {
		tester.Fatalf("Detail(nilRespNoCode) = %q, want %q", got, "oauth2: HTTP 0")
	}

	joined := errors.Join(direct, badCode)
	gotJoined := Detail(joined)
	if strings.Contains(gotJoined, secret) || strings.Contains(gotJoined, code) {
		tester.Fatalf("Detail(joined) leaked secret or code: %q", gotJoined)
	}
	if !strings.Contains(gotJoined, "oauth2: HTTP 400 invalid_client") || !strings.Contains(gotJoined, "oauth2: HTTP 500") {
		tester.Fatalf("Detail(joined) = %q, want both scrubbed errors", gotJoined)
	}
}

func TestHandlerRedactsSecretsAndGuardsAttributes(tester *testing.T) {
	const (
		dbPassword   = "DB_PASS_SECRET_999"
		clientSecret = "IDP_CLIENT_SECRET_888"
		s3Secret     = "S3_SECRET_KEY_777"
		filmPath     = "/media/Sample Secret Film (2024)/film.mkv"
	)

	type freeForm struct{ Secret string }

	// Detail off: strips detail, replaces error and free-form with type name, redacts secrets in msg and string attrs.
	var offBuf bytes.Buffer
	offLogger := slog.New(Handler(&offBuf, false, dbPassword, "", clientSecret, s3Secret))
	offLogger.Error("connect failed with "+dbPassword,
		"detail", "dial failed for "+filmPath+" using "+s3Secret,
		"error", fmt.Errorf("open %s with %s", filmPath, clientSecret),
		"extra", freeForm{Secret: s3Secret},
		"note", "key="+s3Secret,
	)

	var offRecord map[string]any
	if err := json.Unmarshal(offBuf.Bytes(), &offRecord); err != nil {
		tester.Fatalf("unmarshal off log: %v\n%s", err, offBuf.String())
	}
	for _, forbidden := range []string{dbPassword, clientSecret, s3Secret, filmPath} {
		if strings.Contains(offBuf.String(), forbidden) {
			tester.Errorf("detail-off log leaked %q:\n%s", forbidden, offBuf.String())
		}
	}
	if _, hasDetail := offRecord["detail"]; hasDetail {
		tester.Errorf("detail-off log should omit detail: %v", offRecord)
	}
	if got, _ := offRecord["msg"].(string); got != "connect failed with [secret]" {
		tester.Errorf("msg = %q, want redacted message", got)
	}
	if got, _ := offRecord["note"].(string); got != "key=[secret]" {
		tester.Errorf("note = %q, want redacted string attr", got)
	}
	if got, _ := offRecord["error"].(string); got != "*errors.errorString" {
		tester.Errorf("error = %q, want *errors.errorString", got)
	}
	if got, _ := offRecord["extra"].(string); got != "safelog.freeForm" {
		tester.Errorf("extra = %q, want safelog.freeForm", got)
	}

	// Detail on: keeps detail and error/free-form text, but still redacts every secret and scrubs oauth2.RetrieveError.
	var onBuf bytes.Buffer
	onLogger := slog.New(Handler(&onBuf, true, dbPassword, clientSecret, s3Secret))
	onLogger.Error("connect failed with "+dbPassword,
		"detail", "open "+filmPath+" using "+s3Secret,
		"error", &oauth2.RetrieveError{
			Response:         &http.Response{StatusCode: http.StatusUnauthorized},
			ErrorCode:        "invalid_client",
			ErrorDescription: "rejected " + clientSecret,
		},
		"extra", freeForm{Secret: s3Secret},
	)

	var onRecord map[string]any
	if err := json.Unmarshal(onBuf.Bytes(), &onRecord); err != nil {
		tester.Fatalf("unmarshal on log: %v\n%s", err, onBuf.String())
	}
	for _, forbidden := range []string{dbPassword, clientSecret, s3Secret} {
		if strings.Contains(onBuf.String(), forbidden) {
			tester.Errorf("detail-on log leaked credential %q:\n%s", forbidden, onBuf.String())
		}
	}
	if got, _ := onRecord["detail"].(string); !strings.Contains(got, filmPath) || !strings.Contains(got, "[secret]") {
		tester.Errorf("detail = %q, want film path and redacted secret", got)
	}
	if got, _ := onRecord["error"].(string); got != "oauth2: HTTP 401 invalid_client" {
		tester.Errorf("error = %q, want scrubbed oauth2 error", got)
	}
	if got, _ := onRecord["extra"].(string); got != "{[secret]}" {
		tester.Errorf("extra = %q, want redacted fmt.Sprint", got)
	}
}

func TestPanicCauseAndCrashFrames(tester *testing.T) {
	if got := PanicCause("secret panic text"); got != "string" {
		tester.Errorf("PanicCause(string) = %q, want string", got)
	}
	if got := PanicCause(errors.New("secret error text")); got != "*errors.errorString" {
		tester.Errorf("PanicCause(error) = %q, want *errors.errorString", got)
	}

	var runtimeCause string
	var frames string
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				runtimeCause = PanicCause(recovered)
				frames = CrashFrames()
			}
		}()
		var pointer *int
		_ = *pointer
	}()

	if !strings.Contains(runtimeCause, "nil pointer dereference") {
		tester.Errorf("runtimeCause = %q, want runtime.Error message", runtimeCause)
	}
	if frames == "" {
		tester.Fatal("CrashFrames() returned empty string")
	}
	parts := strings.Split(frames, "; ")
	if len(parts) > maxStackFrames {
		tester.Errorf("got %d frames, want at most %d: %s", len(parts), maxStackFrames, frames)
	}
	for _, frame := range parts {
		filePart, _, _ := strings.Cut(frame, " ")
		if strings.Contains(filePart, "/") {
			tester.Errorf("frame contains path separator: %q", frame)
		}
	}
}

func TestDetailListCapsAtFiveAndCountsRest(tester *testing.T) {
	var list DetailList
	for _, item := range []string{"", "one", "two", "one", "three", "four", "five", "six", "seven", "six"} {
		list.Add(item)
	}
	want := "one; two; three; four; five; and 2 more"
	if got := list.Format(); got != want {
		tester.Errorf("Format() = %q, want %q", got, want)
	}
}
