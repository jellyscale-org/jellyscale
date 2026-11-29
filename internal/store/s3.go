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
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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

func (s *S3) objectKey(key string) string {
	if s.prefix == "" {
		return key
	}
	return s.prefix + "/" + key
}

func (s *S3) badKey() error {
	return report(&fault{kind: ErrBadKey, location: s.name, cause: "a key that breaks the key rules"})
}

// Check says in plain words why the location does not answer, or "" when it does.
func (s *S3) Check(ctx context.Context) string {
	err := s.request(ctx, func(ctx context.Context) error { return s.listOne(ctx, s.objectKey("")) })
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

// listOne asks for one key under prefix: unlike a HEAD, its answer names a
// bucket that does not exist.
func (s *S3) listOne(ctx context.Context, prefix string) error {
	_, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix, MaxKeys: aws.Int32(1)})
	return err
}

// List pages through the bucket. Each listing page already carries size and
// ETag, so a scan costs one request per thousand objects, with no HEADs.
func (s *S3) List(ctx context.Context, folder string) ([]Object, []Skipped, error) {
	folder = strings.TrimSuffix(folder, "/")
	if folder != "" && !validKey(folder) {
		return nil, nil, s.badKey()
	}
	root := s.objectKey(folder)
	if folder != "" {
		root += "/"
	}
	var objects []Object
	var skipped []Skipped
	input := &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &root}
	for {
		var page *s3.ListObjectsV2Output
		err := s.request(ctx, func(ctx context.Context) (err error) {
			page, err = s.client.ListObjectsV2(ctx, input)
			return err
		})
		if err != nil {
			return nil, nil, err
		}
		for _, item := range page.Contents {
			key := strings.TrimPrefix(aws.ToString(item.Key), s.objectKey(""))
			switch {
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
	reportSkipped(s.name, skipped)
	return objects, skipped, nil
}

func unquoted(etag *string) string { return strings.Trim(aws.ToString(etag), `"`) }

// Stat asks with one HEAD, and for a key that is not there, with a one-key list
// that tells a missing bucket from a missing key.
func (s *S3) Stat(ctx context.Context, key string) (Object, error) {
	if !validKey(key) {
		return Object{}, s.badKey()
	}
	bounded, cancel := s.bounded(ctx, s.requestBound)
	defer cancel(nil)
	objectKey := s.objectKey(key)
	var head *s3.HeadObjectOutput
	err := s.retry(ctx, bounded, func() (err error) {
		head, err = s.client.HeadObject(bounded, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &objectKey})
		return err
	})
	if errors.Is(err, ErrNotFound) {
		if listErr := s.retry(ctx, bounded, func() error { return s.listOne(bounded, objectKey+"/") }); listErr != nil {
			return Object{}, listErr
		}
	}
	if err != nil {
		return Object{}, err
	}
	return Object{Key: key, Size: aws.ToInt64(head.ContentLength), ETag: unquoted(head.ETag)}, nil
}

// Open reads from an offset to the end of the object in one GET.
func (s *S3) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, Object, error) {
	if !validKey(key) {
		return nil, Object{}, s.badKey()
	}
	objectKey := s.objectKey(key)
	input := &s3.GetObjectInput{Bucket: &s.bucket, Key: &objectKey}
	if from > 0 {
		input.Range = aws.String(fmt.Sprintf("bytes=%d-", from))
	}
	if version != "" {
		input.IfMatch = aws.String(`"` + version + `"`)
	}
	// reading lasts as long as the body; the bound on the first byte is taken
	// off it once that has come.
	reading, cancel := context.WithCancelCause(ctx)
	firstByte := time.AfterFunc(s.firstByteBound, func() { cancel(errBound) })
	defer firstByte.Stop()
	var output *s3.GetObjectOutput
	var buffered *bufio.Reader
	err := s.retry(ctx, reading, func() (err error) {
		output, err = s.client.GetObject(reading, input)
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
	body := &s3Body{store: s, caller: ctx, reading: reading, cancel: cancel, buffered: buffered, closer: output.Body}
	if input.Range != nil && output.ContentRange == nil { // Not the range asked for: SeaweedFS's empty success.
		body.Close()
		return &whole{ReadCloser: http.NoBody, left: 1, location: s.name}, Object{Key: key, ETag: version}, nil
	}
	object := Object{Key: key, Size: from + aws.ToInt64(output.ContentLength), ETag: unquoted(output.ETag)}
	if version != "" && object.ETag != version { // A store that ignored If-Match.
		body.Close()
		return nil, Object{}, report(&fault{kind: ErrChanged, location: s.name, cause: "another version was answered"})
	}
	return &whole{ReadCloser: body, left: aws.ToInt64(output.ContentLength), location: s.name}, object, nil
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

func (b *s3Body) Read(into []byte) (int, error) {
	wait := time.AfterFunc(b.store.waitBound, func() { b.cancel(errBound) })
	count, err := b.buffered.Read(into)
	wait.Stop()
	switch {
	case err == nil || err == io.EOF:
		return count, err
	case b.caller.Err() != nil:
		return count, b.caller.Err()
	case errors.Is(context.Cause(b.reading), errBound):
		return count, report(&fault{kind: ErrTimeout, location: b.store.name, cause: "no byte in time"})
	case errors.Is(err, io.ErrUnexpectedEOF):
		return count, cut(b.store.name, io.ErrUnexpectedEOF)
	case errors.Is(err, syscall.ECONNRESET):
		return count, cut(b.store.name, syscall.ECONNRESET)
	}
	return count, report(&fault{kind: ErrFailed, location: b.store.name, cause: "the body could not be read"})
}

func (b *s3Body) Close() error {
	err := b.closer.Close()
	b.cancel(nil)
	return err
}

// Put sends the body in one request. There is no bound on the whole of it: an
// attempt that stops making progress is ended and sent again.
func (s *S3) Put(ctx context.Context, key string, body io.Reader) error {
	if !validKey(key) {
		return s.badKey()
	}
	data, start, size, err := rewindable(body)
	if err != nil {
		return err
	}
	objectKey := s.objectKey(key)
	return s.retry(ctx, ctx, func() error {
		attempt, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		stall := time.AfterFunc(s.stallBound, func() { cancel(errStalled) })
		defer stall.Stop()
		// A reader for each attempt: the transport may still be reading the last one's.
		payload := &progress{
			ReadSeeker: io.NewSectionReader(data, start, size),
			moved:      func() { stall.Reset(s.stallBound) },
		}
		_, err := s.client.PutObject(attempt, &s3.PutObjectInput{Bucket: &s.bucket, Key: &objectKey, Body: payload, ContentLength: &size})
		if err != nil && errors.Is(context.Cause(attempt), errStalled) {
			return errStalled
		}
		return err
	})
}

// rewindable gives the bytes left in body so that each attempt can send the
// same ones. A file is read where it is; any other body is held in memory.
func rewindable(body io.Reader) (data io.ReaderAt, start, size int64, err error) {
	seekable, ok := body.(interface {
		io.ReaderAt
		io.Seeker
	})
	if !ok {
		held, err := io.ReadAll(body)
		return bytes.NewReader(held), 0, int64(len(held)), err
	}
	if start, err = seekable.Seek(0, io.SeekCurrent); err != nil {
		return nil, 0, 0, err
	}
	end, err := seekable.Seek(0, io.SeekEnd)
	return seekable, start, end - start, err
}

// progress tells when a request takes more of its body.
type progress struct {
	io.ReadSeeker
	moved func()
}

func (p *progress) Read(into []byte) (int, error) {
	p.moved()
	return p.ReadSeeker.Read(into)
}

// Delete removes an object. S3 answers success for a key that isn't there.
func (s *S3) Delete(ctx context.Context, key string) error {
	if !validKey(key) {
		return s.badKey()
	}
	objectKey := s.objectKey(key)
	err := s.request(ctx, func(ctx context.Context) error {
		_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &objectKey})
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
