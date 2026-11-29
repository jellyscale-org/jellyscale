package store_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"testing"
)

// A name with a character XML can't carry is listed like any other, with the
// rest of its folder: the store is asked to encode the keys.
func TestAListingCarriesANameWithAControlCharacter(test *testing.T) {
	const name = "films/bell\x07.mkv"
	endpoint, _ := fakeS3(test, func(writer http.ResponseWriter, request *http.Request) {
		key, encoding := name, ""
		if request.URL.Query().Get("encoding-type") == "url" {
			key, encoding = url.QueryEscape(name), "<EncodingType>url</EncodingType>"
		}
		writer.Header().Set("Content-Type", "application/xml")
		io.WriteString(writer, fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bucket</Name>%s<IsTruncated>false</IsTruncated><Contents><Key>%s</Key><Size>3</Size><ETag>"v1"</ETag></Contents></ListBucketResult>`, encoding, key)) //nolint:errcheck
	})
	location := s3At(test, endpoint, "")
	if reason := location.Check(context.Background()); reason != "" {
		test.Errorf("a location holding such a name does not answer: %s", reason)
	}
	objects, skipped, err := location.List(context.Background(), "films")
	if err != nil || len(skipped) != 0 || len(objects) != 1 || objects[0].Key != name {
		test.Fatalf("List: %+v, skipped %+v, %v; want the one file %q", objects, skipped, err, name)
	}
}
