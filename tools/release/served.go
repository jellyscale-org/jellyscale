package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// readyTimeout bounds the wait for a container: only a hang reaches it.
	readyTimeout = 5 * time.Minute
	pollInterval = 500 * time.Millisecond
	// requestTimeout bounds one request for the contract.
	requestTimeout = 10 * time.Second

	apiPort  = "8420"
	confPath = "/etc/jellyscale/jellyscale.conf"
)

// waiting is how long a container is waited for and how often it is asked.
// Its zero value is what a real run waits.
type waiting struct{ limit, every time.Duration }

// poll runs step until it finishes, or until the limit says it hangs. A step
// that is not finished says why not, and the limit's error repeats the last of
// those.
func poll(ctx context.Context, w waiting, what string, step func(context.Context) (finished bool, err error)) error {
	if w.limit == 0 {
		w.limit = readyTimeout
	}
	if w.every == 0 {
		w.every = pollInterval
	}
	ctx, cancel := context.WithTimeout(ctx, w.limit)
	defer cancel()
	tick := time.NewTicker(w.every)
	defer tick.Stop()
	var notYet error
	for {
		finished, err := step(ctx)
		if finished {
			return err
		}
		// A step that time ran out under says only that, not why it was not ready.
		if err != nil && ctx.Err() == nil {
			notYet = err
		}
		select {
		case <-ctx.Done():
			if notYet == nil {
				notYet = ctx.Err()
			}
			return fmt.Errorf("%s was not ready within %s: %w", what, w.limit, notYet)
		case <-tick.C:
		}
	}
}

// database is the Postgres each image's api role runs against: one container
// on a network of its own, started when first needed, with a database for each
// image so that none meets what another migrated.
type database struct {
	docker docker
	image  string // pinned by digest
	wait   waiting

	started   bool
	startErr  error
	password  string
	databases int
}

func (db *database) start(ctx context.Context) error {
	if !db.started {
		db.started = true
		db.startErr = db.boot(ctx)
	}
	return db.startErr
}

func (db *database) boot(ctx context.Context) error {
	d := db.docker
	db.password = rand.Text()
	if _, err := d.do(ctx, "network", "create", "--label", d.label(), d.name("network")); err != nil {
		return err
	}
	_, err := d.do(ctx, "run", "--detach", "--label", d.label(), "--name", d.name("postgres"), "--network", d.name("network"),
		"--env", "POSTGRES_PASSWORD="+db.password, db.image)
	if err != nil {
		return err
	}
	return db.waitFor(ctx, d.name("postgres"), "Postgres", func(ctx context.Context) error {
		// Over TCP: while it sets itself up, Postgres answers on a socket alone and then restarts.
		_, err := d.do(ctx, "exec", d.name("postgres"), "pg_isready", "-h", "127.0.0.1", "-U", "postgres")
		return err
	})
}

// waitFor asks ready until it succeeds. A container that has ended never will,
// so that is reported at once, not when the limit is up; and a failure says
// what the container printed.
func (db *database) waitFor(ctx context.Context, container, what string, ready func(context.Context) error) error {
	err := poll(ctx, db.wait, what, func(ctx context.Context) (bool, error) {
		err := ready(ctx)
		if err == nil {
			return true, nil
		}
		state, inspectErr := db.docker.do(ctx, "inspect", "--format", "{{.State.Status}}", container)
		if inspectErr != nil {
			return false, inspectErr
		}
		if state = strings.TrimSpace(state); state == "exited" || state == "dead" {
			return true, fmt.Errorf("%s %s", what, state)
		}
		return false, err
	})
	if err != nil {
		return db.withLog(ctx, err, container)
	}
	return nil
}

// contractOf is the SHA-256 of what ref's api role answers to GET
// /api/v1/contract when it runs as platform.
func (db *database) contractOf(ctx context.Context, ref, platform string) observation {
	body, err := db.serve(ctx, ref, platform)
	if err != nil {
		return unseen(err)
	}
	return seen("sha256:" + hexSum(body))
}

// serve starts the api role of ref on a database of its own and returns the
// contract it answers with. The role answers only once it has migrated its
// database and is ready, so the answer is the one a client gets.
func (db *database) serve(ctx context.Context, ref, platform string) ([]byte, error) {
	if err := db.start(ctx); err != nil {
		return nil, fmt.Errorf("the database did not start: %w", err)
	}
	d := db.docker
	db.databases++
	name := fmt.Sprintf("v%d", db.databases)
	if _, err := d.do(ctx, "exec", d.name("postgres"), "psql", "-h", "127.0.0.1", "-U", "postgres", "-c", "CREATE DATABASE "+name); err != nil {
		return nil, err
	}
	conf, cleanup, err := writeSettings(d.name("postgres"), name)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	api := d.name("api-" + name)
	clientSecret, sealKey := secrets()
	_, err = d.do(ctx, "run", "--detach", "--label", d.label(), "--name", api, "--network", d.name("network"),
		"--platform", platform, "--pull", "never", "--publish", "127.0.0.1::"+apiPort,
		"--volume", conf+":"+confPath+":ro",
		"--env", "JELLYSCALE_DATABASE_PASSWORD="+db.password,
		"--env", "JELLYSCALE_IDENTITY_CLIENT_SECRET="+clientSecret,
		"--env", "JELLYSCALE_IDENTITY_SEAL_KEY="+sealKey,
		ref, "api", "--config", confPath)
	if err != nil {
		return nil, err
	}
	// Removed once it has answered or failed to, which frees its connections to
	// the database and, under emulation, a good deal of memory. It goes before
	// the settings it reads. What this cannot remove, removeStarted removes and
	// reports.
	defer func() { _, _ = d.do(context.WithoutCancel(ctx), "rm", "--force", "--volumes", api) }()
	published, err := d.do(ctx, "port", api, apiPort+"/tcp")
	if err != nil {
		return nil, db.withLog(ctx, err, api)
	}
	address, _, _ := strings.Cut(strings.TrimSpace(published), "\n")

	var body []byte
	err = db.waitFor(ctx, api, "the api role", func(ctx context.Context) (err error) {
		body, err = get(ctx, "http://"+address+contractPath)
		return err
	})
	if err != nil {
		return nil, err
	}
	return body, nil
}

// withLog is err and the end of what the container printed.
func (db *database) withLog(ctx context.Context, err error, container string) error {
	return fmt.Errorf("%w; it printed: %s", err, db.tail(ctx, container))
}

// tail is the end of what a container printed, or why that cannot be read.
func (db *database) tail(ctx context.Context, name string) string {
	stdout, stderr, err := db.docker.start(ctx, "logs", "--tail", "20", name)
	if err != nil {
		return err.Error()
	}
	return strings.TrimSpace(stdout + stderr)
}

// secrets are what an api role needs of the environment to start, and are
// random, so that none is kept anywhere: the client secret is any text, and
// the seal key is 32 random bytes as 43 base64url characters.
func secrets() (clientSecret, sealKey string) {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // Never fails: it ends the program if the system has no randomness.
	return rand.Text(), base64.RawURLEncoding.EncodeToString(key)
}

// writeSettings writes the least configuration that starts an api role on the
// database. The role runs as UID 1000, which is not whoever runs this, so the
// directory and the file must be readable by anyone.
func writeSettings(host, database string) (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "release-verify-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	path = filepath.Join(dir, "jellyscale.conf")
	text := fmt.Sprintf(`listen = 0.0.0.0:%s
database.host = %s
database.port = 5432
database.name = %s
database.user = postgres
database.tls = disable
publicAddress = http://127.0.0.1:9
identity.issuer = http://127.0.0.1:9
identity.clientId = jellyscale
identity.operatorGroup = operators
`, apiPort, host, database)
	err = errors.Join(os.Chmod(dir, 0o755), os.WriteFile(path, []byte(text), 0o644))
	if err == nil {
		err = os.Chmod(path, 0o644) // Whatever the umask took off the file.
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

// get returns the contract the url answers with.
func get(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return contractBody(contractPath, response.StatusCode, body)
}
