package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"syscall"
	"time"

	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"jellyscale/internal/safelog"
)

var (
	errBound    = errors.New("the request's bound passed")
	errStalled  = errors.New("the attempt made no progress")
	errNoBucket = errors.New("the bucket does not exist")
)

// pauses are the waits before the second and third attempts of a request whose
// fault may pass.
var pauses = []time.Duration{200 * time.Millisecond, 800 * time.Millisecond}

// droppedError is a connection that ended before a body's first byte.
type droppedError struct{ err error }

func (dropped *droppedError) Error() string { return dropped.err.Error() }

func (remote *S3) bounded(ctx context.Context, bound time.Duration) (context.Context, context.CancelCauseFunc) {
	bounded, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(bound, func() { cancel(errBound) })
	return bounded, func(cause error) {
		timer.Stop()
		cancel(cause)
	}
}

// request makes an idempotent request, retries included, within requestBound.
func (remote *S3) request(ctx context.Context, send func(context.Context) error) error {
	bounded, cancel := remote.bounded(ctx, remote.requestBound)
	defer cancel(nil)
	return remote.retry(ctx, bounded, func() error { return send(bounded) })
}

// retry sends up to three times while the fault may pass, until bounded ends.
// What it returns is the caller's own cancellation, or the location's fault.
func (remote *S3) retry(caller, bounded context.Context, send func() error) error {
	for attempt := 0; ; attempt++ {
		err := send()
		if err == nil {
			return nil
		}
		failed, mayPass := remote.classify(err)
		switch {
		case caller.Err() != nil:
			return caller.Err()
		case errors.Is(context.Cause(bounded), errBound):
			return report(remote.timedOut())
		case !mayPass || attempt == len(pauses):
			return report(failed)
		}
		select {
		case <-time.After(pauses[attempt]):
		case <-bounded.Done():
			if caller.Err() != nil {
				return caller.Err()
			}
			return report(remote.timedOut())
		}
	}
}

func (remote *S3) timedOut() *fault {
	return &fault{kind: ErrTimeout, location: remote.name, cause: "no answer in time"}
}

// classify turns an error of the SDK into the location's fault, and says
// whether sending again may answer otherwise.
func (remote *S3) classify(err error) (failed *fault, mayPass bool) {
	var dropped *droppedError
	var response *smithyhttp.ResponseError
	var unsent *smithyhttp.RequestSendError
	var timed net.Error
	detail := safelog.Cause(err)
	switch {
	case errors.Is(err, errStalled):
		return remote.timedOut(), true
	case errors.As(err, &dropped):
		return &fault{kind: ErrUnreachable, location: remote.name, cause: "no HTTP answer", detail: safelog.Cause(dropped.err)}, true
	case errors.As(err, &response) && response.HTTPStatusCode() >= http.StatusMultipleChoices:
		failed, mayPass = remote.classifyStatus(response.HTTPStatusCode(), errorCode(err))
		failed.detail = detail
		return failed, mayPass
	case errors.As(err, &unsent):
		if errors.As(err, &timed) && timed.Timeout() {
			return remote.timedOut(), false
		}
		return &fault{kind: ErrUnreachable, location: remote.name, cause: "no HTTP answer", detail: detail}, true
	}
	cut := errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
	return &fault{kind: ErrFailed, location: remote.name, cause: "an answer that could not be read", detail: detail}, cut
}

func errorCode(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

// loggedCodes are the well-known error codes of a store. Unknown codes with a
// safe token shape are also preserved so operators are not blinded to them.
var loggedCodes = []string{"NoSuchBucket", "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch", "SlowDown", "InternalError"}

func (remote *S3) classifyStatus(status int, code string) (failed *fault, mayPass bool) {
	failed = &fault{kind: ErrFailed, location: remote.name, cause: fmt.Sprintf("HTTP %d", status)}
	if slices.Contains(loggedCodes, code) || safelog.IsSafeCode(code) {
		failed.cause += " " + code
		failed.s3Code = code
	}
	switch {
	case code == "NoSuchBucket":
		failed.kind, failed.also = ErrUnreachable, errNoBucket
	case status == http.StatusNotFound:
		failed.kind = ErrNotFound
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		failed.kind = ErrRefused
	case status == http.StatusPreconditionFailed:
		failed.kind = ErrChanged
	case status == http.StatusRequestedRangeNotSatisfiable:
		failed.kind = ErrInterrupted // The file is shorter than what was asked for.
	case code == "SlowDown" || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError:
		return failed, true
	}
	return failed, false
}
