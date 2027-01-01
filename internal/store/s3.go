package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const connectBound = 5 * time.Second

// S3Location is one object-storage location, with the credentials of its own.
type S3Location struct {
	Name            string // The location's name, which the store's errors carry.
	Endpoint        string
	Bucket          string
	Region          string
	Prefix          string // Empty for the bucket's root.
	AccessKeyID     string
	SecretAccessKey string
}

// S3 is a location in a bucket, optionally beneath a prefix.
type S3 struct {
	name   string
	client *s3.Client
	bucket string
	prefix string

	requestBound   time.Duration // A Stat, Delete, one-key list or list page, retries included.
	firstByteBound time.Duration // A read's first byte, retries included.
	waitBound      time.Duration // A read waiting for bytes.
	stallBound     time.Duration // A Put attempt with no progress.
}

// NewS3 returns the Store of a location. It reads no environment, follows no
// redirect, and its client holds only this location's credentials.
func NewS3(location S3Location) (*S3, error) {
	if location.Endpoint == "" || location.Bucket == "" || location.Region == "" || location.AccessKeyID == "" || location.SecretAccessKey == "" {
		return nil, fmt.Errorf("location %s needs an endpoint, a bucket, a region and both credentials", location.Name)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: connectBound, KeepAlive: 30 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = connectBound
	transport.IdleConnTimeout = 90 * time.Second
	transport.MaxIdleConnsPerHost = 100
	return &S3{
		name: location.Name,
		client: s3.New(s3.Options{
			Region:       location.Region,
			BaseEndpoint: &location.Endpoint,
			UsePathStyle: true,
			Credentials:  credentials.NewStaticCredentialsProvider(location.AccessKeyID, location.SecretAccessKey, ""),
			Retryer:      aws.NopRetryer{}, // This package retries, within its own bounds.
			HTTPClient: &http.Client{
				Transport:     transport,
				CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			},
		}),
		bucket:         location.Bucket,
		prefix:         location.Prefix,
		requestBound:   10 * time.Second,
		firstByteBound: 10 * time.Second,
		waitBound:      30 * time.Second,
		stallBound:     30 * time.Second,
	}, nil
}

func (remote *S3) objectKey(key string) string {
	if remote.prefix == "" {
		return key
	}
	return remote.prefix + "/" + key
}

func (remote *S3) badKey() error {
	return report(&fault{kind: ErrBadKey, location: remote.name, cause: "a key that breaks the key rules"})
}

// Check says in plain words why the location does not answer, or "" when it does.
func (remote *S3) Check(ctx context.Context) string {
	err := remote.request(ctx, func(ctx context.Context) error { return remote.listOne(ctx, remote.objectKey("")) })
	var failed *fault
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errNoBucket):
		return "the bucket does not exist"
	case errors.Is(err, ErrRefused):
		return "the store refused the credentials or access"
	case errors.Is(err, ErrTimeout):
		return "the store did not answer within 10 seconds"
	case errors.Is(err, ErrUnreachable):
		return "the store could not be reached"
	case errors.As(err, &failed):
		return "the store answered with an error"
	}
	return err.Error() // The caller gave up.
}

// Holds says whether the location has any object.
func (remote *S3) Holds(ctx context.Context) (holds bool, err error) {
	defer func() { countRequest(remote.name, "list", err) }()
	prefix := remote.objectKey("")
	err = remote.request(ctx, func(ctx context.Context) error {
		page, err := remote.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: &remote.bucket, Prefix: &prefix, MaxKeys: aws.Int32(1), EncodingType: types.EncodingTypeUrl,
		})
		holds = err == nil && len(page.Contents) > 0
		return err
	})
	return holds, err
}

// listOne asks for one key under prefix: unlike a HEAD, its answer names a
// bucket that does not exist.
func (remote *S3) listOne(ctx context.Context, prefix string) error {
	_, err := remote.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: &remote.bucket, Prefix: &prefix, MaxKeys: aws.Int32(1), EncodingType: types.EncodingTypeUrl,
	})
	return err
}

// List pages through the bucket. Each listing page already carries size and
// ETag, so a scan costs one request per thousand objects, with no HEADs.
func (remote *S3) List(ctx context.Context, folder string) (objects []Object, skipped []Skipped, err error) {
	defer func() { countRequest(remote.name, "list", err) }()
	folder = strings.TrimSuffix(folder, "/")
	if folder != "" && !validKey(folder) {
		return nil, nil, remote.badKey()
	}
	root := remote.objectKey(folder)
	if folder != "" {
		root += "/"
	}
	input := &s3.ListObjectsV2Input{Bucket: &remote.bucket, Prefix: &root, EncodingType: types.EncodingTypeUrl}
	for {
		var page *s3.ListObjectsV2Output
		err = remote.request(ctx, func(ctx context.Context) (err error) {
			page, err = remote.client.ListObjectsV2(ctx, input)
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		for _, item := range page.Contents {
			listed, err := listedKey(item.Key, page.EncodingType)
			if err != nil {
				return nil, nil, report(&fault{kind: ErrFailed, location: remote.name, cause: "a listed key that could not be decoded"})
			}
			key := strings.TrimPrefix(listed, remote.objectKey(""))
			switch {
			case InSystemFolder(key):
			case strings.HasSuffix(key, "/"):
				skipped = append(skipped, Skipped{Key: key, Kind: "folder-marker"})
			case !validKey(key):
				skipped = append(skipped, Skipped{Key: key, Kind: "bad-key"})
			default:
				objects = append(objects, Object{Key: key, Size: aws.ToInt64(item.Size), ETag: unquoted(item.ETag)})
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		input.ContinuationToken = page.NextContinuationToken
	}
	reportSkipped(remote.name, skipped)
	return objects, skipped, nil
}

// listedKey is a key of a listing page, decoded if the store says it encoded it.
func listedKey(key *string, encoding types.EncodingType) (string, error) {
	if encoding != types.EncodingTypeUrl {
		return aws.ToString(key), nil
	}
	return url.QueryUnescape(aws.ToString(key))
}

func unquoted(etag *string) string { return strings.Trim(aws.ToString(etag), `"`) }

// Stat asks with one HEAD, and for a key that is not there, with a one-key list
// that tells a missing bucket from a missing key.
func (remote *S3) Stat(ctx context.Context, key string) (object Object, err error) {
	defer func() { countRequest(remote.name, "stat", err) }()
	if !validKey(key) {
		return Object{}, remote.badKey()
	}
	bounded, cancel := remote.bounded(ctx, remote.requestBound)
	defer cancel(nil)
	objectKey := remote.objectKey(key)
	var head *s3.HeadObjectOutput
	err = remote.retry(ctx, bounded, func() (err error) {
		head, err = remote.client.HeadObject(bounded, &s3.HeadObjectInput{Bucket: &remote.bucket, Key: &objectKey})
		return err
	})
	if errors.Is(err, ErrNotFound) {
		if listErr := remote.retry(ctx, bounded, func() error { return remote.listOne(bounded, objectKey+"/") }); listErr != nil {
			return Object{}, listErr
		}
	}
	if err != nil {
		return Object{}, err
	}
	return Object{Key: key, Size: aws.ToInt64(head.ContentLength), ETag: unquoted(head.ETag)}, nil
}

// Open reads from an offset to the end of the object in one GET.
func (remote *S3) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, Object, error) {
	byteRange := ""
	if from > 0 {
		byteRange = fmt.Sprintf("bytes=%d-", from)
	}
	return remote.get(ctx, key, from, byteRange, version)
}

// get makes one GET of byteRange, which starts at from; "" is the whole object.
func (remote *S3) get(ctx context.Context, key string, from int64, byteRange, version string) (reader io.ReadCloser, object Object, err error) {
	defer func() { countRequest(remote.name, "get", err) }()
	if !validKey(key) {
		return nil, Object{}, remote.badKey()
	}
	objectKey := remote.objectKey(key)
	input := &s3.GetObjectInput{Bucket: &remote.bucket, Key: &objectKey}
	if byteRange != "" {
		input.Range = &byteRange
	}
	if version != "" {
		input.IfMatch = aws.String(`"` + version + `"`)
	}
	// reading lasts as long as the body; the bound on the first byte is taken
	// off it once that has come.
	reading, cancel := context.WithCancelCause(ctx)
	firstByte := time.AfterFunc(remote.firstByteBound, func() { cancel(errBound) })
	defer firstByte.Stop()
	var output *s3.GetObjectOutput
	var buffered *bufio.Reader
	err = remote.retry(ctx, reading, func() (err error) {
		output, err = remote.client.GetObject(reading, input)
		if err != nil {
			return err
		}
		buffered = bufio.NewReader(output.Body)
		if _, err := buffered.Peek(1); err != nil && err != io.EOF {
			output.Body.Close()
			return &droppedError{err}
		}
		return nil
	})
	if err != nil {
		cancel(nil)
		return nil, Object{}, err
	}
	body := &s3Body{store: remote, caller: ctx, reading: reading, cancel: cancel, buffered: buffered, closer: output.Body}
	if input.Range != nil && output.ContentRange == nil { // Not the range asked for: SeaweedFS's empty success.
		body.Close()
		return &whole{ReadCloser: http.NoBody, left: 1, location: remote.name}, Object{Key: key, ETag: version}, nil
	}
	object = Object{Key: key, Size: from + aws.ToInt64(output.ContentLength), ETag: unquoted(output.ETag)}
	if version != "" && object.ETag != version { // A store that ignored If-Match.
		body.Close()
		return nil, Object{}, report(&fault{kind: ErrChanged, location: remote.name, cause: "another version was answered"})
	}
	return &whole{ReadCloser: body, left: aws.ToInt64(output.ContentLength), location: remote.name}, object, nil
}

// s3Body is the body of a GET, each wait for bytes bounded. Time the caller
// spends not reading is not counted.
type s3Body struct {
	store    *S3
	caller   context.Context
	reading  context.Context
	cancel   context.CancelCauseFunc
	buffered *bufio.Reader
	closer   io.Closer
}

func (body *s3Body) Read(into []byte) (int, error) {
	wait := time.AfterFunc(body.store.waitBound, func() { body.cancel(errBound) })
	count, err := body.buffered.Read(into)
	wait.Stop()
	countBytes(body.store.name, "get", int64(count))
	switch {
	case err == nil || err == io.EOF:
		return count, err
	case body.caller.Err() != nil:
		return count, body.caller.Err()
	case errors.Is(context.Cause(body.reading), errBound):
		return count, report(&fault{kind: ErrTimeout, location: body.store.name, cause: "no byte in time"})
	case errors.Is(err, io.ErrUnexpectedEOF):
		return count, cut(body.store.name, io.ErrUnexpectedEOF)
	case errors.Is(err, syscall.ECONNRESET):
		return count, cut(body.store.name, syscall.ECONNRESET)
	}
	return count, report(&fault{kind: ErrFailed, location: body.store.name, cause: "the body could not be read"})
}

func (body *s3Body) Close() error {
	err := body.closer.Close()
	body.cancel(nil)
	return err
}

// Put sends the body in one request. There is no bound on the whole of it: an
// attempt that stops making progress is ended and sent again.
func (remote *S3) Put(ctx context.Context, key string, body io.Reader) (err error) {
	defer func() { countRequest(remote.name, "put", err) }()
	if !validKey(key) {
		return remote.badKey()
	}
	data, start, size, err := rewindable(body)
	if err != nil {
		return err
	}
	objectKey := remote.objectKey(key)
	err = remote.retry(ctx, ctx, func() error {
		attempt, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		stall := time.AfterFunc(remote.stallBound, func() { cancel(errStalled) })
		defer stall.Stop()
		// A reader for each attempt: the transport may still be reading the last one's.
		payload := &progress{
			ReadSeeker: io.NewSectionReader(data, start, size),
			moved:      func() { stall.Reset(remote.stallBound) },
		}
		_, err := remote.client.PutObject(attempt, &s3.PutObjectInput{Bucket: &remote.bucket, Key: &objectKey, Body: payload, ContentLength: &size})
		switch {
		case err != nil && data.failure() != nil:
			return nil // The body's own error: not the store's, and not to be sent again.
		case err != nil && errors.Is(context.Cause(attempt), errStalled):
			return errStalled
		}
		if err == nil {
			// Count the object's size once per completed Put; the SDK reads a seekable body
			// twice (payload hash then upload), so counting inside Read would double-count.
			countBytes(remote.name, "put", size)
		}
		return err
	})
	if failed := data.end(); failed != nil {
		return failed
	}
	return err
}

// rewindable gives the bytes left in body so that each attempt can send the
// same ones. A body that seeks is read as it is sent; any other is held in
// memory.
func rewindable(body io.Reader) (data *replay, start, size int64, err error) {
	seekable, ok := body.(io.ReadSeeker)
	if !ok {
		held, err := io.ReadAll(body)
		return &replay{body: bytes.NewReader(held)}, 0, int64(len(held)), err
	}
	if start, err = seekable.Seek(0, io.SeekCurrent); err != nil {
		return nil, 0, 0, err
	}
	end, err := seekable.Seek(0, io.SeekEnd)
	return &replay{body: seekable}, start, end - start, err
}

var errPutEnded = errors.New("the put has ended")

// replay reads a body that seeks from wherever an attempt asks. The transport
// may still be reading an earlier attempt's, so reads take the body in turn,
// and once the Put has ended nothing reads it again.
type replay struct {
	mu     sync.Mutex
	body   io.ReadSeeker
	failed error // The body's own.
	ended  bool
}

func (source *replay) ReadAt(into []byte, offset int64) (int, error) {
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.ended {
		return 0, errPutEnded
	}
	count, err := 0, error(nil)
	if _, err = source.body.Seek(offset, io.SeekStart); err == nil {
		count, err = io.ReadFull(source.body, into)
	}
	switch err {
	case nil, io.EOF:
	case io.ErrUnexpectedEOF:
		err = io.EOF
	default:
		source.failed = err
	}
	return count, err
}

func (source *replay) failure() error {
	source.mu.Lock()
	defer source.mu.Unlock()
	return source.failed
}

// end stops the reads of the body, waiting out one in flight.
func (source *replay) end() error {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.ended = true
	return source.failed
}

// progress tells when a request takes more of its body.
type progress struct {
	io.ReadSeeker
	moved func()
}

func (payload *progress) Read(into []byte) (int, error) {
	payload.moved()
	return payload.ReadSeeker.Read(into)
}

// Delete removes an object. S3 answers success for a key that isn't there.
func (remote *S3) Delete(ctx context.Context, key string) (err error) {
	defer func() { countRequest(remote.name, "delete", err) }()
	if !validKey(key) {
		return remote.badKey()
	}
	objectKey := remote.objectKey(key)
	err = remote.request(ctx, func(ctx context.Context) error {
		_, err := remote.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &remote.bucket, Key: &objectKey})
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
