//go:build integration

package main_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Start-up failures name which dependency failed and why, without leaking
// placeholder film titles, paths, credentials or bad config values.
func TestStartUpFailuresNameThingAndCauseWithoutSecrets(t *testing.T) {
	const (
		secretTitle = "Sample Secret Film (2024)"
		secretPath  = "Films/" + secretTitle + "/film.mkv"
		secretCred  = "SECRET_S3_KEY_VAL_999"
		badFlagVal  = "SECRET_LOG_SETTING_VAL"
	)

	t.Run("invalid logs.detailed setting is refused without echoing its value", func(t *testing.T) {
		lines := append(baseLines(), "logs.detailed = "+badFlagVal)
		code, out := runCommand(t, locationEnv(), "api", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("server started with invalid logs.detailed:\n%s", out)
		}
		if !strings.Contains(out, "setting logs.detailed at line ") || !strings.Contains(out, "must be true or false") {
			t.Errorf("missing logs.detailed rule in refusal:\n%s", out)
		}
		if strings.Contains(out, badFlagVal) {
			t.Errorf("bad setting value leaked:\n%s", out)
		}
	})

	t.Run("missing and invalid database.caFile are distinguished", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		missingCA := filepath.Join(t.TempDir(), "missing-ca.pem")
		lines := servertest.WithoutLine(servertest.Settings(t, db, "127.0.0.1:0"), 5)
		lines = servertest.WithAppended(lines, "database.caFile = "+missingCA)
		code, out := runCommand(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("server started with missing caFile:\n%s", out)
		}
		if !strings.Contains(out, "Not started: cannot read database.caFile: it does not exist. Check database.caFile.") {
			t.Errorf("unexpected missing caFile message:\n%s", out)
		}

		badCA := filepath.Join(t.TempDir(), "bad-ca.pem")
		if err := os.WriteFile(badCA, []byte("not a pem cert"), 0o600); err != nil {
			t.Fatal(err)
		}
		lines = servertest.WithoutLine(servertest.Settings(t, db, "127.0.0.1:0"), 5)
		lines = servertest.WithAppended(lines, "database.caFile = "+badCA)
		code, out = runCommand(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("server started with invalid PEM caFile:\n%s", out)
		}
		if !strings.Contains(out, "Not started: database.caFile holds no valid PEM certificate. Check database.caFile.") {
			t.Errorf("unexpected bad PEM caFile message:\n%s", out)
		}
	})

	t.Run("Postgres refusing TLS names that Postgres does not accept TLS", func(t *testing.T) {
		db := servertest.NewDatabase(t)
		lines := servertest.WithoutLine(servertest.Settings(t, db, "127.0.0.1:0"), 5)
		code, out := runCommand(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("server started against plain Postgres with verify-full:\n%s", out)
		}
		want := "the TLS connection to Postgres failed with database.tls set to verify-full: Postgres does not accept TLS connections."
		if !strings.Contains(out, want) {
			t.Errorf("missing TLS refusal detail %q:\n%s", want, out)
		}
	})

	t.Run("S3 location checks turn known codes into actionable words and show unknown codes raw without leaking paths", func(t *testing.T) {
		cases := []struct {
			name   string
			status int
			code   string
			want   string
		}{
			{
				name:   "InvalidAccessKeyId",
				status: http.StatusForbidden,
				code:   "InvalidAccessKeyId",
				want:   "Location films does not answer: the store rejected the access key id (HTTP 403 InvalidAccessKeyId).",
			},
			{
				name:   "SignatureDoesNotMatch",
				status: http.StatusForbidden,
				code:   "SignatureDoesNotMatch",
				want:   "Location films does not answer: the store rejected the secret access key (HTTP 403 SignatureDoesNotMatch).",
			},
			{
				name:   "unknown S3 code is shown raw",
				status: http.StatusForbidden,
				code:   "CustomStoreFault",
				want:   "Location films does not answer: the store refused the credentials or access (HTTP 403 CustomStoreFault).",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/xml")
					w.WriteHeader(tc.status)
					fmt.Fprintf(w, `<Error><Code>%s</Code><Message>denied for %s using %s</Message></Error>`, tc.code, secretPath, secretCred)
				}))
				t.Cleanup(srv.Close)

				lines := append(baseLines(), s3Lines("films", srv.URL)...)
				lines = append(lines, diskLines("made", t.TempDir())...)
				lines = append(lines, "made.location = made", "logs.detailed = true")
				env := locationEnv(
					"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID=FILMSKEYID",
					"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY="+secretCred,
				)
				code, out := runCommand(t, env, "location", "check", "--config", servertest.ConfigFile(t, lines))
				if code == 0 {
					t.Fatalf("location check passed on HTTP %d %s:\n%s", tc.status, tc.code, out)
				}
				if !strings.Contains(out, tc.want) {
					t.Errorf("missing %q in:\n%s", tc.want, out)
				}
				for _, forbidden := range []string{secretTitle, secretPath, secretCred} {
					if strings.Contains(out, forbidden) {
						t.Errorf("forbidden value %q leaked:\n%s", forbidden, out)
					}
				}
			})
		}

		// A refused S3 port names ECONNREFUSED without leaking paths or secrets.
		closed := servertest.ClosedPort(t)
		lines := append(baseLines(), s3Lines("films", fmt.Sprintf("http://127.0.0.1:%d", closed))...)
		lines = append(lines, diskLines("made", t.TempDir())...)
		lines = append(lines, "made.location = made", "logs.detailed = true")
		env := locationEnv(
			"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID=FILMSKEYID",
			"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY="+secretCred,
		)
		code, out := runCommand(t, env, "location", "check", "--config", servertest.ConfigFile(t, lines))
		if code == 0 {
			t.Fatalf("location check passed on closed port:\n%s", out)
		}
		if !strings.Contains(out, "Location films does not answer: the store could not be reached:") || !strings.Contains(out, "ECONNREFUSED") {
			t.Errorf("expected unreachable with ECONNREFUSED:\n%s", out)
		}
		if strings.Contains(out, secretCred) {
			t.Errorf("secret leaked:\n%s", out)
		}
	})
}

// Detailed logs show safe causes beside each logged failure when logs.detailed
// is true, leave logs unchanged when false, and never carry a film title or
// path, a credential, or a request value.
func TestDetailedLogsCarrySafeCausesWithoutSecretsOrRequestValues(t *testing.T) {
	t.Parallel()

	const (
		reqChallenge   = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		reqStateOff    = "reqstate-off-marker-0123456789abcdefghijklm"
		reqStateOn     = "reqstate-on-marker-0123456789abcdefghijklmn"
		reqCodeMarker  = "reqcode-marker-0123456789abcdefghijklmnopqr"
		idpSecret      = "SECRET_IDP_CLIENT_VAL_777"
		secretTitle    = "Sample Secret Film (2024)"
		secretFilmPath = "Films/" + secretTitle + "/film.mkv"
		s3Secret       = "SECRET_S3_WORKER_VAL_888"
	)

	t.Run("logs.detailed false omits detail field", func(t *testing.T) {
		t.Parallel()
		db := servertest.NewDatabase(t)
		closedIssuer := fmt.Sprintf("http://127.0.0.1:%d", servertest.ClosedPort(t))
		lines := withSetting(servertest.Settings(t, db, "127.0.0.1:0"), "identity.issuer", closedIssuer)
		env := servertest.Env(db.Password, "JELLYSCALE_IDENTITY_CLIENT_SECRET="+idpSecret)
		process, base := startServerWithEnv(t, env, lines)

		resp := sendNoRedirect(t, base+"/api/v1/sign-in?app=android-mobile&challenge="+reqChallenge+"&state="+reqStateOff+"&redirected=1")
		if loc := resp.Header.Get("Location"); !strings.Contains(loc, "reason=provider-unavailable") {
			t.Fatalf("expected provider-unavailable redirect, got status %d Location %q", resp.StatusCode, loc)
		}
		awaitOutputLine(t, process, "Failed the provider did not answer in signIn: 1 in the last minute.")
		out := process.Out().String()
		process.Terminate()
		process.ExitCode(t)

		rec := findJSONLog(t, out, "Failed the provider did not answer in signIn: 1 in the last minute.")
		if _, hasDetail := rec["detail"]; hasDetail {
			t.Errorf("logs.detailed=false should not emit detail field: %v", rec)
		}
		for _, forbidden := range []string{reqStateOff, idpSecret, db.Password} {
			if strings.Contains(out, forbidden) {
				t.Errorf("forbidden value %q leaked:\n%s", forbidden, out)
			}
		}
	})

	t.Run("logs.detailed true adds ECONNREFUSED detail on unreachable provider", func(t *testing.T) {
		t.Parallel()
		db := servertest.NewDatabase(t)
		closedIssuer := fmt.Sprintf("http://127.0.0.1:%d", servertest.ClosedPort(t))
		lines := withSetting(servertest.Settings(t, db, "127.0.0.1:0"), "identity.issuer", closedIssuer)
		lines = servertest.WithAppended(lines, "logs.detailed = true")
		env := servertest.Env(db.Password, "JELLYSCALE_IDENTITY_CLIENT_SECRET="+idpSecret)
		process, base := startServerWithEnv(t, env, lines)

		resp := sendNoRedirect(t, base+"/api/v1/sign-in?app=android-mobile&challenge="+reqChallenge+"&state="+reqStateOn+"&redirected=1")
		if loc := resp.Header.Get("Location"); !strings.Contains(loc, "reason=provider-unavailable") {
			t.Fatalf("expected provider-unavailable redirect, got status %d Location %q", resp.StatusCode, loc)
		}
		awaitOutputLine(t, process, "Failed the provider did not answer in signIn: 1 in the last minute.")
		out := process.Out().String()
		process.Terminate()
		process.ExitCode(t)

		rec := findJSONLog(t, out, "Failed the provider did not answer in signIn: 1 in the last minute.")
		detail, _ := rec["detail"].(string)
		if !strings.Contains(detail, "ECONNREFUSED") {
			t.Errorf("expected detail with ECONNREFUSED, got %q in %v", detail, rec)
		}
		for _, forbidden := range []string{reqStateOn, idpSecret, db.Password} {
			if strings.Contains(out, forbidden) {
				t.Errorf("forbidden value %q leaked:\n%s", forbidden, out)
			}
		}
	})

	t.Run("logs.detailed true translates provider invalid_client without leaking error_description or code", func(t *testing.T) {
		t.Parallel()
		var idp *httptest.Server
		idp = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/openid-configuration":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q}`,
					idp.URL, idp.URL+"/authorize", idp.URL+"/token", idp.URL+"/jwks")
			case "/token":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"error":"invalid_client","error_description":"rejected %s for code %s"}`, idpSecret, reqCodeMarker)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(idp.Close)

		db := servertest.NewDatabase(t)
		lines := withSetting(servertest.Settings(t, db, "127.0.0.1:0"), "identity.issuer", idp.URL)
		lines = servertest.WithAppended(lines, "logs.detailed = true")
		env := servertest.Env(db.Password, "JELLYSCALE_IDENTITY_CLIENT_SECRET="+idpSecret)
		process, base := startServerWithEnv(t, env, lines)

		// Start sign-in to obtain the pending cookie and server-generated provider state.
		resp1 := sendNoRedirect(t, base+"/api/v1/sign-in?app=android-mobile&challenge="+reqChallenge+"&state="+reqStateOn)
		if resp1.StatusCode != http.StatusFound {
			t.Fatalf("signIn status = %d, want 302", resp1.StatusCode)
		}
		// Redirected to publicAddress first if host differs; follow once to reach authorize redirect.
		if strings.HasPrefix(resp1.Header.Get("Location"), "http://127.0.0.1:") && strings.Contains(resp1.Header.Get("Location"), "/api/v1/sign-in?") {
			parsedLoc, err := url.Parse(resp1.Header.Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			resp1 = sendNoRedirect(t, base+parsedLoc.RequestURI())
		}
		authLoc, err := url.Parse(resp1.Header.Get("Location"))
		if err != nil {
			t.Fatalf("bad authorize Location %q: %v", resp1.Header.Get("Location"), err)
		}
		providerState := authLoc.Query().Get("state")
		if providerState == "" || len(resp1.Cookies()) == 0 {
			t.Fatalf("missing provider state (%q) or pending cookie (%d)", providerState, len(resp1.Cookies()))
		}

		// Return from provider with marker code; /token rejects with invalid_client.
		req, err := http.NewRequest(http.MethodGet, base+"/api/v1/sign-in/return?state="+url.QueryEscape(providerState)+"&code="+url.QueryEscape(reqCodeMarker), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range resp1.Cookies() {
			req.AddCookie(c)
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp2, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp2.Body.Close()

		awaitOutputLine(t, process, "Failed the provider answered status 400 with invalid_client in signInReturn: 1 in the last minute.")
		out := process.Out().String()
		process.Terminate()
		process.ExitCode(t)

		rec := findJSONLog(t, out, "Failed the provider answered status 400 with invalid_client in signInReturn: 1 in the last minute.")
		detail, _ := rec["detail"].(string)
		if !strings.Contains(detail, "the identity provider rejected jellyscale's client id or client secret (invalid_client)") {
			t.Errorf("unexpected invalid_client detail %q in %v", detail, rec)
		}
		for _, forbidden := range []string{reqStateOn, reqCodeMarker, idpSecret, db.Password} {
			if strings.Contains(out, forbidden) {
				t.Errorf("forbidden value %q leaked:\n%s", forbidden, out)
			}
		}
	})

	t.Run("worker store fault with logs.detailed true logs actionable S3 detail without film path or secret", func(t *testing.T) {
		t.Parallel()
		s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, `<Error><Code>SignatureDoesNotMatch</Code><Message>bad signature for %s key %s</Message></Error>`, secretFilmPath, s3Secret)
		}))
		t.Cleanup(s3Srv.Close)

		db := servertest.NewDatabase(t)
		lines := append(servertest.Settings(t, db, "127.0.0.1:0"), s3Lines("films", s3Srv.URL)...)
		lines = append(lines, diskLines("made", t.TempDir())...)
		lines = append(lines, "made.location = made", "logs.detailed = true")
		env := servertest.Env(db.Password,
			"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID=FILMSKEYID",
			"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY="+s3Secret,
		)
		process := servertest.Start(t, env, "worker", "--config", servertest.ConfigFile(t, lines))
		awaitOutputLine(t, process, "Store refused at location films:")
		out := process.Out().String()
		process.Terminate()
		process.ExitCode(t)

		rec := findJSONLog(t, out, "Store refused at location films:")
		detail, _ := rec["detail"].(string)
		if !strings.Contains(detail, "secret access key rejected (SignatureDoesNotMatch)") {
			t.Errorf("expected actionable S3 detail, got %q in %v", detail, rec)
		}
		for _, forbidden := range []string{secretTitle, secretFilmPath, s3Secret, db.Password} {
			if strings.Contains(out, forbidden) {
				t.Errorf("forbidden value %q leaked:\n%s", forbidden, out)
			}
		}
	})
}

func withSetting(lines []string, key, value string) []string {
	out := append([]string{}, lines...)
	prefix := key + " = "
	for i, line := range out {
		if strings.HasPrefix(line, prefix) {
			out[i] = prefix + value
			return out
		}
	}
	return append(out, prefix+value)
}

func startServerWithEnv(t *testing.T, env, lines []string) (*servertest.Process, string) {
	t.Helper()
	p := servertest.Start(t, env, "api", "--config", servertest.ConfigFile(t, lines))
	addr := p.Await(t, "the listening line", servertest.ListenedLine)[1]
	p.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))
	return p, "http://" + addr
}

func sendNoRedirect(t *testing.T, rawURL string) *http.Response {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func findJSONLog(t *testing.T, out, msgFragment string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") || !strings.Contains(line, msgFragment) {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		return rec
	}
	t.Fatalf("no JSON log line containing %q in:\n%s", msgFragment, out)
	return nil
}
