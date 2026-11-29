package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"
)

// ReadRange reads the range from a file opened as Open does.
func (location *Posix) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	body, _, err := location.Open(ctx, key, from, version)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return readExactly(body, length, location.Name)
}

// ReadRange asks for a closed range, so that no read is dropped half way.
func (remote *S3) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	body, _, err := remote.get(ctx, key, from, fmt.Sprintf("bytes=%d-%d", from, from+length-1), version)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return readExactly(body, length, remote.name)
}

func readExactly(body io.Reader, length int64, location string) ([]byte, error) {
	data := make([]byte, length)
	_, err := io.ReadFull(body, data)
	switch {
	case err == nil:
		return data, nil
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET):
		return nil, report(cut(location, io.ErrUnexpectedEOF))
	}
	return nil, err
}
