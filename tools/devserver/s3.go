package main

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"jellyscale/internal/store"
)

// seaweed is the disposable object store the films are kept in, started
// the way test/s3-lib.sh starts one: the same image, identities and
// bucket creation, on a Docker-assigned port.
type seaweed struct {
	name     string
	endpoint string
	bucket   string
	region   string
	key      string
	secret   string
}

func seaweedContainer(set options) string {
	return fmt.Sprintf("jellyscale-dev-seaweed-%d", set.port)
}

func (remote *seaweed) remove() bool { return removeContainer(remote.name) }

func startSeaweed(ctx context.Context, work string, set options) (seaweed, error) {
	remote := seaweed{bucket: "films", region: "seaweed", key: "itkey", secret: "itsecret"}
	config := filepath.Join(work, "s3.json")
	body := fmt.Sprintf("{\"identities\":[{\"name\":\"it\",\"credentials\":[{\"accessKey\":\"%s\",\"secretKey\":\"%s\"}],\"actions\":[\"Admin\",\"Read\",\"Write\",\"List\"]}]}\n", remote.key, remote.secret)
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		return remote, err
	}
	name, err := startContainer(ctx, seaweedContainer(set),
		"-p", "127.0.0.1::8333", "-v", config+":/s3.json:ro",
		"chrislusf/seaweedfs:4.50", "server", "-s3", "-s3.config=/s3.json", "-volume.max=20", "-dir=/data")
	if err != nil {
		return remote, err
	}
	remote.name = name
	published, err := run(ctx, "docker", "port", name, "8333/tcp")
	if err != nil {
		return remote, err
	}
	first, _, _ := strings.Cut(published, "\n")
	remote.endpoint = "http://127.0.0.1:" + first[strings.LastIndex(first, ":")+1:]
	// Any answer says the doorway is up; the bucket is made in it, and the
	// server itself asks the location again before it starts.
	err = await(ctx, "the object store", func() error {
		response, err := http.Get(remote.endpoint + "/") //nolint:noctx // A reachability ask, like the provider's.
		if err != nil {
			return err
		}
		response.Body.Close()
		return nil
	})
	if err != nil {
		return remote, err
	}
	create := fmt.Sprintf("s3.bucket.create -name %s", remote.bucket)
	return remote, await(ctx, "the films bucket", func() error {
		_, err := run(ctx, "docker", "exec", name, "sh", "-c", "echo '"+create+"' | weed shell")
		return err
	})
}

// upload puts every file under films where the store keeps it, under its
// folder's name.
func (remote *seaweed) upload(ctx context.Context, films string) error {
	objects, err := store.NewS3(store.S3Location{
		Name: "films", Endpoint: remote.endpoint, Bucket: remote.bucket, Region: remote.region,
		AccessKeyID: remote.key, SecretAccessKey: remote.secret,
	})
	if err != nil {
		return err
	}
	return filepath.WalkDir(films, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(films, path)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		return objects.Put(ctx, filepath.ToSlash(relative), file)
	})
}
