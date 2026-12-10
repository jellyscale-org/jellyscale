package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"jellyscale/internal/testenv/pocketid"
)

const (
	// The provider listens on this machine only and is thrown away at exit, so
	// these keys protect nothing.
	apiKey        = "development-only-static-api-key"
	encryptionKey = "development-only-encryption-key-0"

	viewersGroup   = "viewers"
	operatorsGroup = "operators"
	startBound     = 90 * time.Second
)

type postgres struct {
	name     string
	port     string
	password string
}

type provider struct {
	name         string
	address      string
	clientID     string
	clientSecret string
}

// removeContainer takes no context: one that has ended must not stop the removal.
func removeContainer(name string) bool {
	if name == "" {
		return true
	}
	out, err := exec.Command("docker", "rm", "-fv", name).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%w: %s", err, out)
	}
	return report("the container "+name, err)
}

// The containers are named by this run's ports, so a command in a second
// terminal finds them.
func postgresContainer(set options) string {
	return fmt.Sprintf("jellyscale-dev-postgres-%d", set.port)
}

func providerContainer(set options) string {
	return fmt.Sprintf("jellyscale-dev-pocketid-%d", set.providerPort)
}

func (database postgres) remove() bool { return removeContainer(database.name) }
func (identity provider) remove() bool { return removeContainer(identity.name) }

// startContainer starts a container under a name of this run's ports, so a second
// run on the same ports fails instead of touching the first one's. It returns the
// name only when this run made the container.
func startContainer(ctx context.Context, name string, args ...string) (string, error) {
	// Not cancelled midway: a container Docker has made must be known, to be removed.
	_, err := run(context.WithoutCancel(ctx), "docker", append([]string{"run", "-d", "--name", name}, args...)...)
	if err == nil {
		return name, nil
	}
	if strings.Contains(err.Error(), "is already in use by container") {
		return "", fmt.Errorf("another run uses these ports, or one was killed and left its containers. If none is running: docker rm -fv %s", name)
	}
	// Docker keeps a container it made but could not start, such as on a port in use.
	removeContainer(name)
	return "", err
}

func startPostgres(ctx context.Context, set options) (postgres, error) {
	database := postgres{password: secret()}
	name, err := startContainer(ctx, postgresContainer(set),
		"-e", "POSTGRES_PASSWORD="+database.password, "-p", "127.0.0.1::5432", "mirror.gcr.io/library/postgres:18-alpine")
	if err != nil {
		return database, err
	}
	database.name = name
	published, err := run(ctx, "docker", "port", name, "5432/tcp")
	if err != nil {
		return database, err
	}
	first, _, _ := strings.Cut(published, "\n")
	database.port = first[strings.LastIndex(first, ":")+1:]
	// The image first runs a server on its unix socket only, so ask over TCP.
	return database, await(ctx, "Postgres", func() error {
		_, err := run(ctx, "docker", "exec", name, "pg_isready", "-h", "127.0.0.1")
		return err
	})
}

// startProvider runs PocketID and makes the server's client, the groups and the people.
func startProvider(ctx context.Context, set options) (provider, error) {
	identity := provider{address: providerAddress(set)}
	name, err := startContainer(ctx, providerContainer(set),
		"-p", fmt.Sprintf("127.0.0.1:%d:1411", set.providerPort),
		"-e", "APP_URL="+identity.address,
		"-e", "STATIC_API_KEY="+apiKey,
		"-e", "ENCRYPTION_KEY="+encryptionKey,
		"-e", "ANALYTICS_DISABLED=true",
		"-e", "VERSION_CHECK_DISABLED=true",
		"-e", "UI_CONFIG_DISABLED=true",
		pocketid.Image)
	if err != nil {
		return identity, err
	}
	identity.name = name
	err = awaitProvider(ctx, identity.address)
	if err != nil {
		return identity, err
	}

	var viewers, operators, operator, viewer struct{ ID string }
	var client struct {
		ID            string
		CreatedSecret struct{ Secret string }
	}
	api := func(method, path string, body, answer any) {
		if err == nil {
			err = call(ctx, method, identity.address+path, body, answer)
		}
	}
	group := func(name string) map[string]any { return map[string]any{"name": name, "friendlyName": name} }
	api(http.MethodPost, "/api/user-groups", group(viewersGroup), &viewers)
	api(http.MethodPost, "/api/user-groups", group(operatorsGroup), &operators)
	api(http.MethodPost, "/api/users", personFields("operator"), &operator)
	api(http.MethodPost, "/api/users", personFields("viewer"), &viewer)
	api(http.MethodPost, "/api/users", personFields("outsider"), nil)
	api(http.MethodPut, "/api/user-groups/"+viewers.ID+"/users", map[string]any{"userIds": []string{operator.ID, viewer.ID}}, nil)
	api(http.MethodPut, "/api/user-groups/"+operators.ID+"/users", map[string]any{"userIds": []string{operator.ID}}, nil)

	registration := map[string]any{
		"name": "jellyscale", "callbackURLs": []string{set.publicAddress() + "/api/v1/sign-in/return"},
		"isPublic": false, "pkceEnabled": true,
	}
	api(http.MethodPost, "/api/oidc/clients", registration, &client)
	api(http.MethodPut, "/api/oidc/clients/"+client.ID+"/allowed-user-groups", map[string]any{"userGroupIds": []string{viewers.ID}}, nil)
	registration["isGroupRestricted"] = true
	api(http.MethodPut, "/api/oidc/clients/"+client.ID, registration, nil)
	identity.clientID, identity.clientSecret = client.ID, client.CreatedSecret.Secret
	return identity, err
}

func awaitProvider(ctx context.Context, address string) error {
	return await(ctx, "the identity provider", func() error {
		return call(ctx, http.MethodGet, address+"/.well-known/openid-configuration", nil, nil)
	})
}

// personFields is everything the provider keeps of a ready-made person; an
// update must send all of it.
func personFields(name string) map[string]any {
	return map[string]any{
		"username": name, "firstName": name, "lastName": "Example", "displayName": name,
		"email": name + "@example.test", "emailVerified": true,
	}
}

func providerAddress(set options) string {
	return fmt.Sprintf("http://localhost:%d", set.providerPort)
}

// printLoginCode makes a one-time login code at the running provider.
func printLoginCode(ctx context.Context, set options, person string) error {
	id, err := personID(ctx, set, person)
	if err != nil {
		return err
	}
	address := providerAddress(set)
	// Over 15 minutes the code has 12 characters, the only form the provider's code page takes.
	var token struct{ Token string }
	err = call(ctx, http.MethodPost, address+"/api/users/"+id+"/one-time-access-token", map[string]any{"ttl": "1h"}, &token)
	if err != nil {
		return err
	}
	fmt.Printf("Login code for %s, good once, for an hour: %s\nOr open: %s/lc/%s\n", person, token.Token, address, token.Token)
	return nil
}

// personID is a ready-made person's id at the running provider, which is also
// the subject the server knows them by.
func personID(ctx context.Context, set options, person string) (string, error) {
	var users struct {
		Data []struct{ ID, Username string }
	}
	if err := call(ctx, http.MethodGet, providerAddress(set)+"/api/users?search="+url.QueryEscape(person), nil, &users); err != nil {
		return "", fmt.Errorf("is the server running, with the same -provider-port, and its provider not stopped? %w", err)
	}
	for _, user := range users.Data {
		if user.Username == person {
			return user.ID, nil
		}
	}
	return "", fmt.Errorf("no person %q: name operator, viewer or outsider", person)
}

// call makes one request of the provider's API and reads its answer into answer, if given.
func call(ctx context.Context, method, target string, body, answer any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(bounded, method, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("X-API-Key", apiKey)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	out, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode >= 300 {
		return fmt.Errorf("%s %s: status %d: %s", method, target, response.StatusCode, out)
	}
	if answer == nil {
		return nil
	}
	return json.Unmarshal(out, answer)
}

// await asks until ok answers without error.
func await(ctx context.Context, what string, ok func() error) error {
	deadline := time.Now().Add(startBound)
	for {
		err := ok()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not answer within %v: %w", what, startBound, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
