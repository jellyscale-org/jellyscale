// Package safelog turns errors, panics and HTTP server log lines into safe
// cause strings built strictly from allow-listed phrases, codes, errnos and Go
// type names. It never prints an unknown error's text, a path, a title, a
// credential or a value taken from a request.
package safelog

import (
	"context"
	"crypto/aes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"syscall"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/oauth2"
	"golang.org/x/sys/unix"
)

const (
	maxWalkDepth  = 16
	maxWalkErrors = 32
	maxCodeLen    = 64
)

// plainErrorType is the concrete type returned by errors.New. Only leaf values
// of this exact type are checked against the small exact-string allow-list.
var plainErrorType = reflect.TypeOf(errors.New(""))

// Cause describes err using only allow-listed phrases, numeric codes, errno or
// signal names, fixed tokens and Go type names. It returns "" for a nil error.
func Cause(err error) string {
	if err == nil {
		return ""
	}
	w := walker{}
	return w.walk(err, 0)
}

// IsServerRefusedTLS reports whether err carries pgconn's exact leaf error
// saying Postgres refused TLS, without scanning host names or other text.
func IsServerRefusedTLS(err error) bool {
	return hasExactPlainError(err, "server refused TLS connection", 0, new(int))
}

// IsConnClosed reports whether err carries pgconn's exact leaf error saying a
// connection closed.
func IsConnClosed(err error) bool {
	return hasExactPlainError(err, "conn closed", 0, new(int))
}

func hasExactPlainError(err error, want string, depth int, visited *int) bool {
	if err == nil || depth >= maxWalkDepth || *visited >= maxWalkErrors {
		return false
	}
	*visited++
	if reflect.TypeOf(err) == plainErrorType && err.Error() == want {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, sub := range multi.Unwrap() {
			if hasExactPlainError(sub, want, depth+1, visited) {
				return true
			}
		}
		return false
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return hasExactPlainError(single.Unwrap(), want, depth+1, visited)
	}
	return false
}

type walker struct {
	visited int
}

func (w *walker) walk(err error, depth int) string {
	if err == nil || depth >= maxWalkDepth || w.visited >= maxWalkErrors {
		return ""
	}
	w.visited++

	if phrase, ok := sentinelPhrase(err); ok {
		return phrase
	}
	if phrase, ok := exactPlainPhrase(err); ok {
		return phrase
	}

	piece, known, child := inspectError(err)
	if known {
		if child != nil {
			return joinPieces(piece, w.walk(child, depth+1))
		}
		return piece
	}

	// An unnamed error that wraps another adds nothing and the walk goes inside.
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		branches := w.walkBranches(multi.Unwrap(), depth+1)
		if branches != "" {
			return branches
		}
		return TypeName(err)
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		if inner := single.Unwrap(); inner != nil {
			if deeper := w.walk(inner, depth+1); deeper != "" {
				return deeper
			}
		}
	}
	return TypeName(err)
}

func (w *walker) walkBranches(subs []error, depth int) string {
	var out []string
	for _, sub := range subs {
		if w.visited >= maxWalkErrors {
			break
		}
		part := w.walk(sub, depth)
		if part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	return strings.Join(out, "; ")
}

func joinPieces(head, tail string) string {
	switch {
	case head == "":
		return tail
	case tail == "" || tail == head:
		return head
	default:
		return head + ": " + tail
	}
}

func sentinelPhrase(err error) (string, bool) {
	switch err {
	case context.Canceled:
		return "context canceled", true
	case context.DeadlineExceeded:
		return "context deadline exceeded", true
	case io.EOF:
		return "EOF", true
	case io.ErrUnexpectedEOF:
		return "unexpected EOF", true
	case net.ErrClosed:
		return "closed network connection", true
	case http.ErrServerClosed:
		return "HTTP server closed", true
	case http.ErrBodyReadAfterClose:
		return "HTTP body read after close", true
	case http.ErrHandlerTimeout:
		return "HTTP handler timeout", true
	case http.ErrAbortHandler:
		return "HTTP handler aborted", true
	case http.ErrUseLastResponse:
		return "HTTP redirect refused", true
	case os.ErrNotExist:
		return "does not exist", true
	case os.ErrPermission:
		return "permission denied", true
	case os.ErrExist:
		return "already exists", true
	case os.ErrClosed:
		return "file already closed", true
	case os.ErrDeadlineExceeded:
		return "i/o timeout", true
	case exec.ErrNotFound:
		return "executable file not found", true
	case pgx.ErrNoRows:
		return "no rows in result set", true
	case pgx.ErrTxClosed:
		return "transaction is closed", true
	case pgx.ErrTxCommitRollback:
		return "transaction rolled back on commit", true
	}
	return "", false
}

// exactPlainPhrase matches only known leaf *errors.errorString values from
// pgconn, printing our own phrase and never echoing the error's text.
func exactPlainPhrase(err error) (string, bool) {
	if reflect.TypeOf(err) != plainErrorType {
		return "", false
	}
	switch err.Error() {
	case "server refused TLS connection":
		return "Postgres does not accept TLS connections", true
	case "conn closed":
		return "connection closed", true
	}
	return "", false
}

// inspectError checks err's own concrete type (never errors.As). When known is
// true, piece is safe to log and child (if non-nil) is walked next.
func inspectError(err error) (piece string, known bool, child error) {
	switch e := err.(type) {
	case syscall.Errno:
		if name := unix.ErrnoName(e); name != "" {
			return name, true, nil
		}
		return fmt.Sprintf("errno %d", int(e)), true, nil
	case *fs.PathError:
		return allowedToken(e.Op, fsOps), true, e.Err
	case *os.LinkError:
		return allowedToken(e.Op, linkOps), true, e.Err
	case *os.SyscallError:
		return allowedToken(e.Syscall, syscallNames), true, e.Err
	case *net.OpError:
		return netOpPiece(e.Op, e.Net), true, e.Err
	case *net.DNSError:
		return dnsPhrase(e), true, nil
	case *net.AddrError:
		return "invalid network address", true, nil
	case *url.Error:
		return allowedToken(e.Op, urlOps), true, e.Err
	case *tls.CertificateVerificationError:
		return "TLS certificate verification failed", true, e.Err
	case x509.UnknownAuthorityError:
		return "certificate signed by unknown authority", true, nil
	case *x509.UnknownAuthorityError:
		return "certificate signed by unknown authority", true, nil
	case x509.HostnameError:
		return "certificate is not valid for host", true, nil
	case *x509.HostnameError:
		return "certificate is not valid for host", true, nil
	case x509.CertificateInvalidError:
		return certInvalidPhrase(e.Reason), true, nil
	case *x509.CertificateInvalidError:
		return certInvalidPhrase(e.Reason), true, nil
	case x509.SystemRootsError:
		return "system root certificates unavailable", true, e.Err
	case *x509.SystemRootsError:
		return "system root certificates unavailable", true, e.Err
	case x509.ConstraintViolationError:
		return "certificate constraint violation", true, nil
	case x509.InsecureAlgorithmError:
		return "certificate uses an insecure signature algorithm", true, nil
	case x509.UnhandledCriticalExtension:
		return "certificate has an unhandled critical extension", true, nil
	case tls.RecordHeaderError:
		return "server did not speak TLS", true, nil
	case *tls.RecordHeaderError:
		return "server did not speak TLS", true, nil
	case tls.AlertError:
		return tlsAlertPhrase(uint8(e)), true, nil
	case aes.KeySizeError:
		return "invalid AES key size", true, nil
	case *json.SyntaxError:
		return fmt.Sprintf("JSON syntax error at byte %d", e.Offset), true, nil
	case *json.UnmarshalTypeError:
		return "JSON type mismatch", true, nil
	case *exec.Error:
		name := allowedToken(e.Name, toolNames)
		if name == "" {
			name = "executable"
		}
		return name, true, e.Err
	case *exec.ExitError:
		return exitPhrase(e), true, nil
	case *pgconn.PgError:
		if IsValidSQLState(e.Code) {
			return "SQLSTATE " + e.Code, true, nil
		}
		return "database error", true, nil
	case *pgconn.ConnectError:
		return "database", true, e.Unwrap()
	case *pgx.ScanArgError:
		return fmt.Sprintf("database scan column %d", e.ColumnIndex), true, e.Err
	case *oauth2.RetrieveError:
		return retrievePhrase(e), true, nil
	case *oidc.IssuerMismatchError:
		return "the identity provider's discovery document names another issuer", true, nil
	case *oidc.TokenExpiredError:
		return "ID token expired", true, nil
	case *smithy.OperationError:
		return s3OperationPiece(e.ServiceID, e.OperationName), true, e.Err
	case *smithyhttp.ResponseError:
		if code := e.HTTPStatusCode(); code > 0 {
			return fmt.Sprintf("HTTP %d", code), true, e.Err
		}
		return "", true, e.Err
	case *smithyhttp.RequestSendError:
		return "request send failed", true, e.Err
	case smithy.APIError:
		return S3CodeWords(e.ErrorCode()), true, nil
	}
	return "", false, nil
}

// IsValidSQLState reports whether code is a 5-character ASCII SQLSTATE.
func IsValidSQLState(code string) bool {
	if len(code) != 5 {
		return false
	}
	for i := range len(code) {
		ch := code[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z')) {
			return false
		}
	}
	return true
}

// IsSafeCode reports whether code is a short identifier token (letters, digits,
// '_', '-', '.') safe to print when a provider or S3 store returns an unknown
// error code.
func IsSafeCode(code string) bool {
	if len(code) == 0 || len(code) > maxCodeLen {
		return false
	}
	for i := range len(code) {
		ch := code[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || ch == '_' || ch == '-' || ch == '.'
		if !ok {
			return false
		}
	}
	return true
}

// OAuthCodeWords turns a known OAuth/OIDC error code into actionable operator
// words, and returns an unknown code as its raw token when safe.
func OAuthCodeWords(code string) string {
	if words, ok := oauthCodeDescriptions[code]; ok {
		return words
	}
	if IsSafeCode(code) {
		return code
	}
	if code != "" {
		return "unrecognized error code"
	}
	return ""
}

// S3CodeWords turns a known S3 error code into actionable operator words, and
// returns an unknown code as its raw token when safe.
func S3CodeWords(code string) string {
	if words, ok := s3CodeDescriptions[code]; ok {
		return words
	}
	if IsSafeCode(code) {
		return code
	}
	if code != "" {
		return "unrecognized error code"
	}
	return "store API error"
}

func retrievePhrase(e *oauth2.RetrieveError) string {
	var parts []string
	if e.Response != nil && e.Response.StatusCode > 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", e.Response.StatusCode))
	}
	if words := OAuthCodeWords(e.ErrorCode); words != "" {
		parts = append(parts, words)
	}
	if len(parts) == 0 {
		return "identity provider token request failed"
	}
	return strings.Join(parts, ": ")
}

func netOpPiece(op, network string) string {
	safeOp := allowedToken(op, netOps)
	safeNet := allowedToken(network, netKinds)
	switch {
	case safeOp != "" && safeNet != "":
		return safeOp + " " + safeNet
	case safeOp != "":
		return safeOp
	case safeNet != "":
		return safeNet
	default:
		return "network"
	}
}

func dnsPhrase(e *net.DNSError) string {
	switch {
	case e.IsTimeout:
		return "DNS timeout"
	case e.IsNotFound:
		return "the host name could not be resolved"
	case e.IsTemporary:
		return "temporary DNS failure"
	default:
		return "DNS lookup failed"
	}
}

func certInvalidPhrase(reason x509.InvalidReason) string {
	switch reason {
	case x509.Expired:
		return "certificate has expired or is not yet valid"
	case x509.NotAuthorizedToSign:
		return "certificate is not authorized to sign"
	case x509.CANotAuthorizedForThisName:
		return "CA is not authorized for this host name"
	case x509.TooManyIntermediates:
		return "too many intermediate certificates"
	case x509.IncompatibleUsage:
		return "incompatible certificate key usage"
	case x509.NameConstraintsWithoutSANs:
		return "certificate has name constraints without SANs"
	case x509.UnconstrainedName:
		return "certificate has an unconstrained name"
	case x509.TooManyConstraints:
		return "certificate has too many name constraints"
	case x509.CANotAuthorizedForExtKeyUsage:
		return "CA is not authorized for this extended key usage"
	case x509.NameMismatch:
		return "certificate name mismatch"
	default:
		return "certificate is invalid"
	}
}

func tlsAlertPhrase(code uint8) string {
	if name, ok := tlsAlertNames[code]; ok {
		return fmt.Sprintf("TLS alert %d (%s)", code, name)
	}
	return fmt.Sprintf("TLS alert %d", code)
}

func exitPhrase(e *exec.ExitError) string {
	if e.ProcessState != nil {
		if ws, ok := e.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			if name := unix.SignalName(ws.Signal()); name != "" {
				return "killed by signal " + name
			}
			return fmt.Sprintf("killed by signal %d", ws.Signal())
		}
	}
	return fmt.Sprintf("exit status %d", e.ExitCode())
}

func s3OperationPiece(service, operation string) string {
	svc := allowedToken(service, s3Services)
	op := allowedToken(operation, s3Operations)
	switch {
	case svc != "" && op != "":
		return svc + " " + op
	case svc != "":
		return svc
	case op != "":
		return op
	default:
		return "store"
	}
}

func allowedToken(value string, list []string) string {
	if slices.Contains(list, value) {
		return value
	}
	return ""
}

var (
	fsOps = []string{
		"open", "read", "write", "stat", "lstat", "mkdir", "remove", "rename",
		"close", "readdir", "evalsymlinks", "openat", "chmod", "chown", "link",
		"symlink", "readlink", "seek", "sync", "truncate", "chdir",
	}
	linkOps      = []string{"rename", "link", "symlink"}
	syscallNames = []string{
		"connect", "bind", "listen", "accept", "accept4", "read", "write",
		"open", "openat", "stat", "lstat", "fstat", "mkdir", "mkdirat",
		"unlink", "unlinkat", "rename", "renameat", "close", "socket",
		"setsockopt", "getsockopt", "sendmsg", "recvmsg", "getdents64", "prlimit64",
	}
	netOps = []string{
		"dial", "listen", "accept", "read", "write", "close",
		"setdeadline", "setreaddeadline", "setwritedeadline",
	}
	netKinds     = []string{"tcp", "tcp4", "tcp6", "udp", "udp4", "udp6", "unix", "ip", "ip4", "ip6"}
	urlOps       = []string{"Get", "Post", "Put", "Head", "Delete", "Patch", "Do", "parse"}
	toolNames    = []string{"ffmpeg", "ffprobe", "nice"}
	s3Services   = []string{"S3"}
	s3Operations = []string{
		"ListObjectsV2", "HeadObject", "GetObject", "PutObject", "DeleteObject",
	}
)

var tlsAlertNames = map[uint8]string{
	0:   "close notify",
	10:  "unexpected message",
	20:  "bad record MAC",
	40:  "handshake failure",
	42:  "bad certificate",
	43:  "unsupported certificate",
	44:  "certificate revoked",
	45:  "certificate expired",
	46:  "certificate unknown",
	47:  "illegal parameter",
	48:  "unknown CA",
	49:  "access denied",
	50:  "decode error",
	51:  "decrypt error",
	70:  "protocol version",
	71:  "insufficient security",
	80:  "internal error",
	112: "unrecognized name",
	116: "certificate required",
}

var oauthCodeDescriptions = map[string]string{
	"invalid_client":          "the identity provider rejected jellyscale's client id or client secret (invalid_client)",
	"unauthorized_client":     "the identity provider does not allow this client to perform this sign-in (unauthorized_client)",
	"invalid_grant":           "the identity provider rejected the sign-in code or refresh token (invalid_grant)",
	"access_denied":           "the identity provider denied access (access_denied)",
	"invalid_scope":           "the identity provider rejected a requested scope (invalid_scope)",
	"invalid_request":         "the identity provider rejected the request (invalid_request)",
	"unsupported_grant_type":  "the identity provider does not support this grant type (unsupported_grant_type)",
	"server_error":            "the identity provider had an internal error (server_error)",
	"temporarily_unavailable": "the identity provider is temporarily unavailable (temporarily_unavailable)",
	"login_required":          "the identity provider requires sign-in (login_required)",
	"consent_required":        "the identity provider requires consent (consent_required)",
	"interaction_required":    "the identity provider requires user interaction (interaction_required)",
}

var s3CodeDescriptions = map[string]string{
	"NoSuchBucket":          "bucket not found (NoSuchBucket)",
	"NoSuchKey":             "object not found (NoSuchKey)",
	"AccessDenied":          "access denied to bucket or prefix (AccessDenied)",
	"InvalidAccessKeyId":    "access key id rejected (InvalidAccessKeyId)",
	"SignatureDoesNotMatch": "secret access key rejected (SignatureDoesNotMatch)",
	"SlowDown":              "the store asked jellyscale to slow down (SlowDown)",
	"InternalError":         "the store had an internal error (InternalError)",
	"ServiceUnavailable":    "the store is unavailable (ServiceUnavailable)",
	"RequestTimeTooSkewed":  "clock skew between server and store (RequestTimeTooSkewed)",
	"PreconditionFailed":    "the object changed while being read (PreconditionFailed)",
	"InvalidRange":          "requested byte range is invalid (InvalidRange)",
	"EntityTooLarge":        "object is larger than the store allows (EntityTooLarge)",
}
