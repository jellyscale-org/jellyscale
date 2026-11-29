//go:build integration

package people_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// deviceKeys are the keys of one entry of a device list, sorted. A list holds
// nothing else about a device: no address, no user agent, nothing watched.
var deviceKeys = []string{"app", "current", "id", "lastUsedAt", "name", "signedInAt"}

// deviceColumns are the columns `account devices` prints, in the order the design gives them.
var deviceColumns = []string{"id", "app", "name", "signedInAt", "lastUsedAt"}

// uuidShape is a uuid in its text form, in either letter case.
var uuidShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// unknownDevice is a uuid that no device has.
const unknownDevice = "00000000-0000-4000-8000-000000000000"

// reachBound only ends a wait for a statement the check holds. A right build
// reaches it well inside a second.
const reachBound = time.Minute

// signInAs signs a phone in as the person, for the app value named, and sends
// the fields the app sends at createDevice. It returns the device's credential.
func signInAs(t *testing.T, base string, person *pocketid.Person, app string, fields map[string]any) string {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.openAs(app)
	if start.status != http.StatusFound {
		t.Fatalf("starting a sign-in for %s: status %d, want a redirect to the provider: %s", app, start.status, start.body)
	}
	landing := person.Authorize(t, start.location, allScopes)
	back := send(t, ph.browser, http.MethodGet, landing.Address, nil, nil)
	created := ph.exchangeWith(queryParam(t, back.location, "code"), fields)
	if created.status != http.StatusCreated {
		t.Fatalf("the device request for %s with fields %v: status %d, want 201: %s", app, fields, created.status, created.body)
	}
	return stringField(t, created.object(t), "credential")
}

// exchangeWith posts the code and the app's verifier, with the fields given, as
// the app does at createDevice.
func (ph *phone) exchangeWith(code string, fields map[string]any) reply {
	body := map[string]any{"code": code, "verifier": ph.verifier}
	for key, value := range fields {
		body[key] = value
	}
	return send(ph.t, appClient, http.MethodPost, ph.base+"/api/v1/devices", nil, body)
}

// listAt asks for the devices the credential's person has signed in.
func listAt(t *testing.T, base, credential string) reply {
	t.Helper()
	return send(t, appClient, http.MethodGet, base+"/api/v1/devices", bearer(credential), nil)
}

// deviceList is the device list at base, which must answer 200.
func deviceList(t *testing.T, base, credential string) []map[string]any {
	t.Helper()
	answer := listAt(t, base, credential)
	if answer.status != http.StatusOK {
		t.Fatalf("the device list: status %d, want 200: %s", answer.status, answer.body)
	}
	return devicesIn(t, answer)
}

// devicesIn reads the devices a list answer holds.
func devicesIn(t *testing.T, answer reply) []map[string]any {
	t.Helper()
	items, ok := answer.object(t)["devices"].([]any)
	if !ok {
		t.Fatalf("the answer holds no devices list: %s", answer.body)
	}
	devices := []map[string]any{}
	for _, item := range items {
		device, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("a device in the list is not an object: %v", item)
		}
		devices = append(devices, device)
	}
	return devices
}

// ownDevice is the entry the list marks as the device the credential is using.
func ownDevice(t *testing.T, base, credential string) map[string]any {
	t.Helper()
	var inUse []map[string]any
	for _, device := range deviceList(t, base, credential) {
		if device["current"] == true {
			inUse = append(inUse, device)
		}
	}
	if len(inUse) != 1 {
		t.Fatalf("the list marks %d devices as the one in use, want 1", len(inUse))
	}
	return inUse[0]
}

// idsOf is the id of each entry, in the order of the list.
func idsOf(devices []map[string]any) []string {
	var ids []string
	for _, device := range devices {
		id, _ := device["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// deleteDevice asks for one device of the credential's person to be signed out.
func deleteDevice(t *testing.T, base, credential, id string) reply {
	t.Helper()
	return send(t, appClient, http.MethodDelete, base+"/api/v1/devices/"+id, bearer(credential), nil)
}

// wantRefusal fails unless the answer is the refusal the contract gives for its
// status, reason and action. The status is looked at first, so an answer that is
// not a refusal at all is reported as the status it was.
func wantRefusal(t *testing.T, label string, answer reply, status int, reason, action string) {
	t.Helper()
	if answer.status != status {
		t.Fatalf("%s: status %d, want %d with reason %s and action %s: %s", label, answer.status, status, reason, action, answer.body)
	}
	document := answer.object(t)
	if document["service"] != "jellyscale" || document["reason"] != reason || document["action"] != action {
		t.Fatalf("%s: want reason %s and action %s, the answer is %s", label, reason, action, answer.body)
	}
}

// checkDeviceKeys fails unless the entry holds exactly the keys the design gives.
func checkDeviceKeys(t *testing.T, device map[string]any) {
	t.Helper()
	keys := make([]string, 0, len(device))
	for key := range device {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, deviceKeys) {
		t.Fatalf("a device in the list holds the keys %v, want exactly %v", keys, deviceKeys)
	}
}

// utcTime reads one time the list gives: RFC 3339 in UTC.
func utcTime(t *testing.T, label string, device map[string]any, key string) time.Time {
	t.Helper()
	text := stringField(t, device, key)
	when, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || !strings.HasSuffix(text, "Z") {
		t.Fatalf("%s: %s is %q, want RFC 3339 in UTC", label, key, text)
	}
	return when
}

// wantEntry fails unless the entry is a device signed in with that app and that
// name (an empty name is none), flagged as the one in use or not, with the times
// the design gives: the last use within five minutes, and for a device not used
// since its sign-in, the same time as the sign-in.
func wantEntry(t *testing.T, label string, device map[string]any, app, name string, current bool) {
	t.Helper()
	checkDeviceKeys(t, device)
	if !uuidShape.MatchString(stringField(t, device, "id")) {
		t.Fatalf("%s: id %v is not a uuid", label, device["id"])
	}
	var wantName any
	if name != "" {
		wantName = name
	}
	if device["app"] != app || device["name"] != wantName || device["current"] != current {
		t.Fatalf("%s: app %v, name %v, current %v; want app %s, name %v, current %t",
			label, device["app"], device["name"], device["current"], app, wantName, current)
	}
	utcTime(t, label, device, "signedInAt")
	lastUsed := utcTime(t, label, device, "lastUsedAt")
	if lastUsed.Before(time.Now().Add(-5 * time.Minute)) {
		t.Fatalf("%s: last used %v, more than five minutes before the list was read", label, device["lastUsedAt"])
	}
	if device["lastUsedAt"] != device["signedInAt"] {
		t.Fatalf("%s: last used %v, want its sign-in time %v: a device's time starts at its sign-in", label, device["lastUsedAt"], device["signedInAt"])
	}
}

// parseDeviceList reads `account devices`: a header with exactly the design's
// columns, then one tab-separated line for each device.
func parseDeviceList(t *testing.T, out string) []map[string]string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	header := strings.Split(lines[0], "\t")
	if !slices.Equal(header, deviceColumns) {
		t.Fatalf("the header is %q, want the columns %q:\n%s", header, deviceColumns, out)
	}
	devices := []map[string]string{}
	for _, line := range lines[1:] {
		fields := strings.Split(line, "\t")
		if len(fields) != len(header) {
			t.Fatalf("a device line has %d columns, the header has %d: %q", len(fields), len(header), line)
		}
		device := map[string]string{}
		for index, column := range header {
			device[column] = fields[index]
		}
		devices = append(devices, device)
	}
	return devices
}

// operateWithoutSecrets runs an operator's command with its configuration and
// neither secret in the environment: the account commands take no secret.
func (deploy *deployment) operateWithoutSecrets(args ...string) (string, int) {
	env := servertest.WithoutEnv(deploy.env, "JELLYSCALE_IDENTITY_CLIENT_SECRET", "JELLYSCALE_IDENTITY_SEAL_KEY")
	return servertest.Run(deploy.t, env, append(args, "--config", deploy.config)...)
}

// deviceIDOf is the id of the device a credential belongs to, read from the
// database. A check of a sign-out takes its ids here, so that it fails on the
// sign-out and not on the device list, which only other checks test.
func deviceIDOf(t *testing.T, deploy *deployment, credential string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(credential))
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var id string
	if err := conn.QueryRow(context.Background(), "select id::text from devices where credential_hash = $1", sum[:]).Scan(&id); err != nil {
		t.Fatalf("the device of the credential is not in the database: %v", err)
	}
	return id
}

// setLastUsed sets a device's stored last-use time to that long ago, as a Postgres interval.
func setLastUsed(t *testing.T, deploy *deployment, id, ago string) {
	t.Helper()
	servertest.RunSQL(t, deploy.db.Name, "UPDATE devices SET last_used_at = now() - $2::interval WHERE id = $1", id, ago)
}

// storedWithin is whether a device's stored last-use time is within that long
// ago, as a Postgres interval, by the database's own clock.
func storedWithin(t *testing.T, deploy *deployment, id, ago string) bool {
	t.Helper()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var within bool
	if err := conn.QueryRow(context.Background(), "select last_used_at > now() - $2::interval from devices where id = $1", id, ago).Scan(&within); err != nil {
		t.Fatalf("read the stored last-use time: %v", err)
	}
	return within
}

// lastUsedAge is how long ago the list says the credential's device was last used.
func lastUsedAge(t *testing.T, base, credential string) time.Duration {
	t.Helper()
	return time.Since(utcTime(t, "the device in use", ownDevice(t, base, credential), "lastUsedAt"))
}

// inFlight is an answer that a request makes in a goroutine, read later.
type inFlight struct {
	answer reply
	err    error
}

// startAnswer makes one request in a goroutine, and returns the channel its
// answer comes on. A goroutine never fails the check itself: a Fatal there would
// leave the test's own steps undone.
func startAnswer(method, target string, header map[string]string) <-chan inFlight {
	answers := make(chan inFlight, 1)
	go func() {
		answer, err := answerTo(method, target, header)
		answers <- inFlight{answer: answer, err: err}
	}()
	return answers
}

// answerTo makes one request with the app's client, and returns the answer or the error that stopped it.
func answerTo(method, target string, header map[string]string) (reply, error) {
	request, err := http.NewRequest(method, target, nil)
	if err != nil {
		return reply{}, err
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := appClient.Do(request)
	if err != nil {
		return reply{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return reply{status: response.StatusCode, location: response.Header.Get("Location"), body: body}, err
}

// awaitStep waits until the statement a check holds is reached. A request that
// answers first never reached it, and the check fails with that answer.
func awaitStep(t *testing.T, what string, held <-chan struct{}, answers <-chan inFlight) {
	t.Helper()
	select {
	case <-held:
	case early := <-answers:
		t.Fatalf("%s: the request answered %d (error %v) before the statement the check holds was reached: %s",
			what, early.answer.status, early.err, early.answer.body)
	case <-time.After(reachBound):
		t.Fatalf("%s: the statement the check holds was not reached within %v", what, reachBound)
	}
}

// freeAddress is a loopback address nothing listens on, for a replica a check starts behind a proxy.
func freeAddress(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t))
}
