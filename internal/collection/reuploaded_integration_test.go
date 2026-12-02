//go:build integration

package collection_test

// What keeps a film's reading although its version changed, and what two copies
// that stop and start agreeing are.

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// uploadedInParts puts a film into an object store in parts, as an upload tool
// does with a large one.
func (deploy *rig) uploadedInParts(location, started, key string, body []byte, partSize int) {
	deploy.t.Helper()
	remote := objectStoreNamed(deploy.t, started)
	setting := "location." + location + ".prefix = "
	at := slices.IndexFunc(deploy.lines, func(line string) bool { return strings.HasPrefix(line, setting) })
	bucket, objectKey := remote.bucket, strings.TrimPrefix(deploy.lines[at], setting)+"/"+key
	client := s3.New(s3.Options{BaseEndpoint: &remote.endpoint, Region: remote.region, UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(remote.key, remote.secret, "")})
	ctx := context.Background()
	upload, err := client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &bucket, Key: &objectKey})
	if err != nil {
		deploy.t.Fatal(err)
	}
	var parts []types.CompletedPart
	number := int32(0)
	for chunk := range slices.Chunk(body, partSize) {
		number++
		sent, err := client.UploadPart(ctx, &s3.UploadPartInput{Bucket: &bucket, Key: &objectKey,
			UploadId: upload.UploadId, PartNumber: aws.Int32(number), Body: bytes.NewReader(chunk)})
		if err != nil {
			deploy.t.Fatal(err)
		}
		parts = append(parts, types.CompletedPart{ETag: sent.ETag, PartNumber: aws.Int32(number)})
	}
	_, err = client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &bucket, Key: &objectKey,
		UploadId: upload.UploadId, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		deploy.t.Fatal(err)
	}
}

func TestAFilmUploadedAgainInOtherPartsOrRenamedKeepsItsReading(t *testing.T) {
	// Over two of the smallest parts a store takes: about 17 MiB. A constant
	// quantiser, because the size of a film made to a bitrate changes with how
	// many threads the encoder has, which is the machine's.
	film := madeFilm(t, ".mkv", append(picture("640x360", "4"), "-vf", "noise=alls=60:allf=t",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "24")...)
	if len(film) < 11<<20 {
		t.Fatalf("the fixture is %d bytes; want over 11 MiB", len(film))
	}
	for _, started := range []string{"seaweedfs", "garage"} {
		t.Run(started, func(t *testing.T) {
			setting, runs := countingFFprobe(t)
			deploy := newRig(t)
			deploy.objects("films", started)
			const key, renamed = "Again (2001).mkv", "Again Renamed (2001).mkv"
			deploy.put("films", key, film)
			worker := deploy.startOn(setting)
			first := deploy.awaitRead("films", key)
			read := runs()
			kept := func(what string, now stored) {
				t.Helper()
				if now.ID != first.ID || now.TrackList != first.TrackList || runs() != read {
					t.Errorf("%s: reading %s, track list %s, %d more ffprobe runs; want %s %s and none",
						what, now.ID, now.TrackList, runs()-read, first.ID, first.TrackList)
				}
			}
			for _, partSize := range []int{5 << 20, 6 << 20} {
				token, checked := deploy.tokens(key)
				deploy.uploadedInParts("films", started, key, film, partSize)
				deploy.scan(worker)
				kept("uploaded again", deploy.awaitCheckedAnew("films", key, checked))
				if now, _ := deploy.tokens(key); now == token {
					t.Fatalf("an upload in parts of %d bytes kept the version %s: this proves nothing", partSize, token)
				}
			}
			deploy.put("films", renamed, film)
			deploy.remove("films", key)
			deploy.scan(worker)
			kept("renamed", deploy.awaitRead("films", renamed))
		})
	}
}

func TestCopiesThatDifferAndThenAgreeAgainAreOneVersionAgain(t *testing.T) {
	original, edited := editedInPlace(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.disk("shelf")
	const key = "Rejoined (2001).mkv"
	// Other films, so that a shelf that changes isn't taken to be away.
	deploy.put("films", key, original)
	deploy.put("shelf", key, original)
	worker := deploy.startOn()
	first := deploy.awaitRead("films", key)
	titles := func() int {
		return deploy.number("SELECT count(DISTINCT item_id) FROM media_sources WHERE state = 'present'")
	}

	for _, each := range []struct {
		name  string
		body  []byte
		joins bool
	}{{"differing", edited, false}, {"agreeing again", original, true}} {
		_, checked := deploy.tokens(key)
		deploy.put("shelf", key, each.body)
		deploy.scan(worker)
		eventually(t, "the shelf's copy "+each.name, func() (bool, string) {
			now, found := deploy.storedNow("shelf", key)
			return found && now.Checked && now.State == "read" && (now.ID == first.ID) == each.joins, now.ID + " " + checked
		})
		if kept := deploy.awaitRead("films", key); kept.ID != first.ID {
			t.Errorf("%s: the unchanged copy moved to reading %s", each.name, kept.ID)
		}
		if count := titles(); count != 1 {
			t.Errorf("%s: the copies are %d titles; want one, with one history", each.name, count)
		}
		apart := slices.ContainsFunc(deploy.report(), func(line string) bool {
			return strings.HasSuffix(line, "they are separate versions of one title.")
		})
		if apart == each.joins {
			t.Errorf("%s: the report names them as separate versions: %v", each.name, apart)
		}
	}
}
