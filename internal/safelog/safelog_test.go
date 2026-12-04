package safelog_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/oauth2"

	"jellyscale/internal/safelog"
)

type customLeafError struct{ secret string }

func (e *customLeafError) Error() string { return "custom leaf carrying " + e.secret }

type customWrapError struct {
	secret string
	inner  error
}

func (e *customWrapError) Error() string {
	return "wrapper carrying " + e.secret + ": " + e.inner.Error()
}
func (e *customWrapError) Unwrap() error { return e.inner }

// The slog ReplaceAttr guard replaces any error attribute with safelog.Cause,
// replaces any free-form value with its Go type name, and strips detail when
// detailed logs are off.
func TestReplaceAttrGuardSanitizesErrorsAndFreeFormValues(t *testing.T) {
	const (
		secretPath   = "/media/Sample Secret Film (2024)/film.mkv"
		secretReqVal = "REQ_SECRET_TOKEN_999"
		secretCred   = "CLIENT_SECRET_XYZ"
	)

	pathErr := &fs.PathError{Op: "open", Path: secretPath, Err: syscall.EACCES}
	pgErr := &pgconn.PgError{
		Code:    "22P02",
		Message: `invalid input syntax for type uuid: "` + secretReqVal + `"`,
		Detail:  `Key (store_key)=(` + secretPath + `) already exists.`,
	}
	oauthErr := &oauth2.RetrieveError{
		Response:         &http.Response{StatusCode: 400, Status: "400 Bad Request " + secretCred},
		ErrorCode:        "invalid_client",
		ErrorDescription: "rejected " + secretCred,
		Body:             []byte("body with " + secretCred),
	}
	s3Err := &smithy.OperationError{
		ServiceID:     "S3",
		OperationName: "GetObject",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 403}},
			Err: &smithy.GenericAPIError{
				Code:    "SignatureDoesNotMatch",
				Message: "bad key for " + secretPath,
			},
		},
	}
	unforeseenLeaf := &customLeafError{secret: secretReqVal}
	unforeseenWrap := &customWrapError{secret: secretPath, inner: syscall.ECONNREFUSED}

	type panicPayload struct{ Secret string }

	for _, detailed := range []bool{false, true} {
		var buf bytes.Buffer
		logger := slog.New(safelog.Handler(&buf, detailed))

		logger.Warn("path failure", "error", pathErr, "detail", safelog.Cause(pathErr))
		logger.Warn("db failure", "error", pgErr, "detail", safelog.Cause(pgErr))
		logger.Warn("oauth failure", "error", oauthErr, "detail", safelog.Cause(oauthErr))
		logger.Warn("s3 failure", "error", s3Err, "detail", safelog.Cause(s3Err))
		logger.Warn("unforeseen leaf", "error", unforeseenLeaf, "detail", safelog.Cause(unforeseenLeaf))
		logger.Warn("unforeseen wrap", "error", unforeseenWrap, "detail", safelog.Cause(unforeseenWrap))
		logger.Error("free-form panic value", "crash", panicPayload{Secret: secretCred}, "detail", "some detail")

		out := buf.String()
		for _, forbidden := range []string{secretPath, secretReqVal, secretCred} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("detailed=%v: forbidden value %q leaked into log:\n%s", detailed, forbidden, out)
			}
		}

		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 7 {
			t.Fatalf("detailed=%v: got %d lines, want 7:\n%s", detailed, len(lines), out)
		}
		for _, line := range lines {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatalf("invalid JSON %q: %v", line, err)
			}
			_, hasDetail := rec["detail"]
			if detailed && !hasDetail {
				t.Errorf("detailed=true: missing detail field in %s", line)
			}
			if !detailed && hasDetail {
				t.Errorf("detailed=false: unexpected detail field in %s", line)
			}
			if lvl, _ := rec["level"].(string); lvl != "WARN" && lvl != "ERROR" {
				t.Errorf("unexpected level %q in %s", lvl, line)
			}
		}

		var last map[string]any
		_ = json.Unmarshal([]byte(lines[6]), &last)
		if got, _ := last["crash"].(string); got != "safelog_test.panicPayload" {
			t.Errorf("detailed=%v: free-form struct logged as %q, want type name", detailed, got)
		}
	}
}

func TestCauseWalkRulesCodesAndBounds(t *testing.T) {
	// Unknown OAuth/S3 codes with safe token shapes are shown raw; unsafe ones are hidden.
	unknownOAuth := &oauth2.RetrieveError{
		Response:  &http.Response{StatusCode: 400},
		ErrorCode: "custom_provider_code",
	}
	if got := safelog.Cause(unknownOAuth); got != "HTTP 400: custom_provider_code" {
		t.Errorf("unknown OAuth code: got %q", got)
	}
	unsafeOAuth := &oauth2.RetrieveError{
		Response:  &http.Response{StatusCode: 400},
		ErrorCode: "bad /secret/path value",
	}
	if got := safelog.Cause(unsafeOAuth); strings.Contains(got, "secret") || got != "HTTP 400: unrecognized error code" {
		t.Errorf("unsafe OAuth code: got %q", got)
	}

	unknownS3 := &smithy.OperationError{
		ServiceID:     "S3",
		OperationName: "ListObjectsV2",
		Err: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: 400}},
			Err:      &smithy.GenericAPIError{Code: "ExpiredToken", Message: "secret token expired"},
		},
	}
	if got := safelog.Cause(unknownS3); got != "S3 ListObjectsV2: HTTP 400: ExpiredToken" {
		t.Errorf("unknown S3 code: got %q", got)
	}

	// Joined errors deduplicate identical branches and separate distinct ones with "; ".
	joined := errors.Join(
		&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		&net.DNSError{Name: "secret.internal", IsNotFound: true},
	)
	if got := safelog.Cause(joined); got != "dial tcp: ECONNREFUSED; the host name could not be resolved" {
		t.Errorf("joined cause: got %q", got)
	}

	// URL errors drop the URL completely, and TLS errors emit fixed phrases.
	urlTLS := &url.Error{
		Op:  "Get",
		URL: "https://idp.example/token?code=SECRET_CODE",
		Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
	}
	gotURL := safelog.Cause(urlTLS)
	if strings.Contains(gotURL, "SECRET_CODE") || strings.Contains(gotURL, "idp.example") {
		t.Errorf("url error leaked URL: %q", gotURL)
	}
	if gotURL != "Get: TLS certificate verification failed: certificate signed by unknown authority" {
		t.Errorf("url TLS cause: got %q", gotURL)
	}

	// Exact plain pgconn strings map to our fixed phrases, never echoing arbitrary plain errors.
	if got := safelog.Cause(errors.New("server refused TLS connection")); got != "Postgres does not accept TLS connections" {
		t.Errorf("server refused TLS: got %q", got)
	}
	if got := safelog.Cause(errors.New("conn closed")); got != "connection closed" {
		t.Errorf("conn closed: got %q", got)
	}
	if got := safelog.Cause(errors.New("secret plain error")); got != "*errors.errorString" {
		t.Errorf("arbitrary plain error: got %q, want *errors.errorString", got)
	}

	// OIDC issuer mismatch drops both URLs.
	mismatch := &oidc.IssuerMismatchError{}
	if got := safelog.Cause(mismatch); got != "the identity provider's discovery document names another issuer" {
		t.Errorf("issuer mismatch: got %q", got)
	}

	// Depth bound (16 levels) and total error bound (32 errors) terminate cleanly.
	deep := error(context.DeadlineExceeded)
	for range 25 {
		deep = fmt.Errorf("wrap: %w", deep)
	}
	if got := safelog.Cause(deep); got == "" {
		t.Errorf("deep error chain returned empty cause")
	}

	var many []error
	for i := range 50 {
		many = append(many, &pgconn.PgError{Code: fmt.Sprintf("99%03d", i)})
	}
	if got := safelog.Cause(errors.Join(many...)); strings.Count(got, "; ") >= 32 {
		t.Errorf("wide joined error exceeded visit bound: %q", got)
	}
}

func TestDetailListCapsAtFivePlusMore(t *testing.T) {
	var list safelog.DetailList
	for _, item := range []string{"a", "b", "a", "c", "d", "e", "f", "g", "f"} {
		list.Add(item)
	}
	if got := list.Format(); got != "a; b; c; d; e; and 2 more" {
		t.Errorf("DetailList.Format() = %q, want %q", got, "a; b; c; d; e; and 2 more")
	}
}

func TestPanicCauseAndHTTPServerError(t *testing.T) {
	if got := safelog.PanicCause("secret panic string"); got != "string" {
		t.Errorf("string panic: got %q, want string", got)
	}
	if got := safelog.PanicCause(syscall.EPIPE); got != "EPIPE" {
		t.Errorf("error panic: got %q, want EPIPE", got)
	}

	// Real runtime error (nil pointer dereference) produces fixed phrase and <=8 base-name frames.
	var cause, frames string
	func() {
		defer func() {
			if r := recover(); r != nil {
				cause = safelog.PanicCause(r)
				frames = safelog.CrashFrames()
			}
		}()
		var p *int
		_ = *p
	}()
	if cause != "nil pointer dereference" {
		t.Errorf("runtime panic cause = %q, want nil pointer dereference", cause)
	}
	if frames == "" || strings.Contains(frames, "/") {
		t.Errorf("unexpected crash frames: %q", frames)
	}
	if count := len(strings.Split(frames, "; ")); count > 8 {
		t.Errorf("got %d crash frames, want at most 8: %q", count, frames)
	}

	httpLine := []byte("http: panic serving 10.0.0.5:12345: REQ_SECRET_VALUE\ngoroutine 1 [running]:")
	if got := safelog.HTTPServerError(httpLine); got != "handler panic" || strings.Contains(got, "REQ_SECRET_VALUE") {
		t.Errorf("HTTPServerError = %q", got)
	}
}
