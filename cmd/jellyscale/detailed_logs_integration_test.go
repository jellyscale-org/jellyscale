//go:build integration

package main_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv/servertest"
)

// With detailed logs on, failures carry their own error text, while configured
// secrets and sign-in codes never appear — even when a provider repeats them in
// its token endpoint body, error_description and failed GET bodies, or an S3
// store refuses a wrong secret.
func TestDetailedLogsCarryCausesWithoutCredentials(t *testing.T) {
	t.Parallel()

	const (
		reqChallenge  = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
		reqState      = "reqstate-detail-marker-0123456789abcdefghijk"
		reqCodeMarker = "reqcode-detail-marker-0123456789abcdefghijkl"
		idpSecret     = "SECRET_IDP_CLIENT_VAL_777"
		s3KeyID       = "SECRET_S3_ACCESS_KEY_ID_666"
		s3Secret      = "SECRET_S3_WORKER_VAL_888"
		secretTitle   = "Sample Secret Film (2024)"
	)

	t.Run("provider token endpoint, error_description and failed GET bodies never leak secret or code", func(t *testing.T) {
		t.Parallel()
		var tokenCalls atomic.Int32
		var idp *httptest.Server
		idp = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/.well-known/openid-configuration":
				writer.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(writer, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q}`,
					idp.URL, idp.URL+"/authorize", idp.URL+"/token", idp.URL+"/jwks")
			case "/token":
				if tokenCalls.Add(1) == 1 {
					writer.Header().Set("Content-Type", "application/json")
					writer.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(writer, `{"error":"invalid_client","error_description":"rejected %s for code %s"}`, idpSecret, reqCodeMarker)
					return
				}
				writer.WriteHeader(http.StatusInternalServerError)
				fmt.Fprintf(writer, "token server boom for %s and %s", idpSecret, reqCodeMarker)
			default:
				http.NotFound(writer, request)
			}
		}))
		t.Cleanup(idp.Close)

		// Second provider fails discovery GET >= 400 with body echoing secret and code.
		failingGet := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusInternalServerError)
			fmt.Fprintf(writer, "discovery GET failed for %s and %s", idpSecret, reqCodeMarker)
		}))
		t.Cleanup(failingGet.Close)

		db := servertest.NewDatabase(t)
		lines := withSetting(servertest.Settings(t, db, "127.0.0.1:0"), "identity.issuer", idp.URL)
		lines = servertest.WithAppended(lines, "logs.detailed = true")
		env := servertest.Env(db.Password, "JELLYSCALE_IDENTITY_CLIENT_SECRET="+idpSecret)
		process, base := startServerWithEnv(t, env, lines)

		// First exchange: HTTP 400 with error_description echoing secret + code.
		doReturn := func() {
			resp1 := sendNoRedirect(t, base+"/api/v1/sign-in?app=android-mobile&challenge="+reqChallenge+"&state="+reqState+"&redirected=1")
			if resp1.StatusCode != http.StatusFound {
				t.Fatalf("signIn status = %d, want 302", resp1.StatusCode)
			}
			authLoc, err := url.Parse(resp1.Header.Get("Location"))
			if err != nil {
				t.Fatalf("bad authorize Location %q: %v", resp1.Header.Get("Location"), err)
			}
			providerState := authLoc.Query().Get("state")
			if providerState == "" || len(resp1.Cookies()) == 0 {
				t.Fatalf("missing provider state (%q) or pending cookie (%d)", providerState, len(resp1.Cookies()))
			}
			req, err := http.NewRequest(http.MethodGet, base+"/api/v1/sign-in/return?state="+url.QueryEscape(providerState)+"&code="+url.QueryEscape(reqCodeMarker), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, cookie := range resp1.Cookies() {
				req.AddCookie(cookie)
			}
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp2, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp2.Body.Close()
		}
		doReturn()
		// Second exchange: HTTP 500 raw body echoing secret + code.
		doReturn()

		// Separate API server hitting failed GET discovery returning HTTP 500 body echoing secret + code.
		dbGet := servertest.NewDatabase(t)
		linesGet := withSetting(servertest.Settings(t, dbGet, "127.0.0.1:0"), "identity.issuer", failingGet.URL)
		linesGet = servertest.WithAppended(linesGet, "logs.detailed = true")
		envGet := servertest.Env(dbGet.Password, "JELLYSCALE_IDENTITY_CLIENT_SECRET="+idpSecret)
		processGet, baseGet := startServerWithEnv(t, envGet, linesGet)
		respGet := sendNoRedirect(t, baseGet+"/api/v1/sign-in?app=android-mobile&challenge="+reqChallenge+"&state="+reqState+"&redirected=1")
		if loc := respGet.Header.Get("Location"); !strings.Contains(loc, "reason=provider-unavailable") {
			t.Fatalf("expected provider-unavailable redirect, got status %d Location %q", respGet.StatusCode, loc)
		}

		awaitOutputLine(t, process, "Failed the provider answered status 400 with invalid_client in signInReturn: 1 in the last minute.")
		awaitOutputLine(t, process, "Failed the provider answered status 500 with no known error code in signInReturn: 1 in the last minute.")
		awaitOutputLine(t, processGet, "Failed the provider's discovery document could not be read in signIn: 1 in the last minute.")

		out := process.Out().String()
		outGet := processGet.Out().String()
		process.Terminate()
		process.ExitCode(t)
		processGet.Terminate()
		processGet.ExitCode(t)

		rec400 := findJSONLog(t, out, "Failed the provider answered status 400 with invalid_client in signInReturn: 1 in the last minute.")
		if got, _ := rec400["detail"].(string); got != "oauth2: HTTP 400 invalid_client" {
			t.Errorf("400 detail = %q, want %q", got, "oauth2: HTTP 400 invalid_client")
		}
		rec500 := findJSONLog(t, out, "Failed the provider answered status 500 with no known error code in signInReturn: 1 in the last minute.")
		if got, _ := rec500["detail"].(string); got != "oauth2: HTTP 500" {
			t.Errorf("500 detail = %q, want %q", got, "oauth2: HTTP 500")
		}
		recGet := findJSONLog(t, outGet, "Failed the provider's discovery document could not be read in signIn: 1 in the last minute.")
		if got, _ := recGet["detail"].(string); !strings.Contains(got, "500 Internal Server Error") {
			t.Errorf("GET 500 detail = %q, want normalized HTTP 500 status", got)
		}

		for _, combined := range []string{out, outGet} {
			for _, forbidden := range []string{idpSecret, reqCodeMarker, db.Password, dbGet.Password} {
				if strings.Contains(combined, forbidden) {
					t.Errorf("credential or code %q leaked:\n%s", forbidden, combined)
				}
			}
		}
	})

	// net/http quotes the first bytes of a reply nobody asked for.
	t.Run("a stray reply from the token endpoint never leaks its token", func(t *testing.T) {
		t.Parallel()
		const strayToken = "SECRET_STRAY_REFRESH_TOKEN_999"
		var idp *httptest.Server
		idp = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/.well-known/openid-configuration":
				writer.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(writer, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"jwks_uri":%q}`,
					idp.URL, idp.URL+"/authorize", idp.URL+"/token", idp.URL+"/jwks")
			case "/token":
				conn, buffered, err := http.NewResponseController(writer).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				t.Cleanup(func() { conn.Close() })
				// One write, so the stray bytes are there when the reply has been read.
				fmt.Fprintf(buffered, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}%s", strayToken)
				if err := buffered.Flush(); err != nil {
					t.Error(err)
				}
			default:
				http.NotFound(writer, request)
			}
		}))
		t.Cleanup(idp.Close)

		db := servertest.NewDatabase(t)
		lines := withSetting(servertest.Settings(t, db, "127.0.0.1:0"), "identity.issuer", idp.URL)
		lines = servertest.WithAppended(lines, "logs.detailed = true")
		process, base := startServerWithEnv(t, servertest.Env(db.Password), lines)

		started := sendNoRedirect(t, base+"/api/v1/sign-in?app=android-mobile&challenge="+reqChallenge+"&state="+reqState+"&redirected=1")
		authorize, err := url.Parse(started.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		back, err := http.NewRequest(http.MethodGet, base+"/api/v1/sign-in/return?state="+url.QueryEscape(authorize.Query().Get("state"))+"&code="+reqCodeMarker, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, cookie := range started.Cookies() {
			back.AddCookie(cookie)
		}
		answer, err := http.DefaultTransport.RoundTrip(back)
		if err != nil {
			t.Fatal(err)
		}
		answer.Body.Close()

		awaitOutputLine(t, process, "in api: 1 in the last minute.")
		out := process.Out().String()
		process.Terminate()
		process.ExitCode(t)

		detail, _ := findJSONLog(t, out, "in api: 1 in the last minute.")["detail"].(string)
		if want := "Unsolicited response received on idle HTTP channel"; detail != want {
			t.Errorf("detail = %q, want %q", detail, want)
		}
		if strings.Contains(out, strayToken) {
			t.Errorf("token leaked:\n%s", out)
		}
	})

	t.Run("S3 store refusing wrong secret with logs.detailed true hides credentials", func(t *testing.T) {
		t.Parallel()
		s3Server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/xml")
			writer.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(writer, `<Error><Code>SignatureDoesNotMatch</Code><Message>bad signature for %s key %s secret %s</Message></Error>`,
				secretTitle, s3KeyID, s3Secret)
		}))
		t.Cleanup(s3Server.Close)

		db := servertest.NewDatabase(t)
		lines := append(servertest.Settings(t, db, "127.0.0.1:0"), s3Lines("films", s3Server.URL)...)
		lines = append(lines, diskLines("made", t.TempDir())...)
		lines = append(lines, "made.location = made", "logs.detailed = true")
		env := servertest.Env(db.Password,
			"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID="+s3KeyID,
			"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY="+s3Secret,
		)
		process := servertest.Start(t, env, "worker", "--config", servertest.ConfigFile(t, lines))
		awaitOutputLine(t, process, "Store refused at location films:")
		out := process.Out().String()
		process.Terminate()
		process.ExitCode(t)

		if !strings.Contains(out, "Location films does not answer: the store rejected the secret access key (HTTP 403 SignatureDoesNotMatch).") {
			t.Errorf("missing actionable S3 start-up check refusal:\n%s", out)
		}
		rec := findJSONLog(t, out, "Store refused at location films:")
		detail, _ := rec["detail"].(string)
		if !strings.Contains(detail, "SignatureDoesNotMatch") || !strings.Contains(detail, "[secret]") {
			t.Errorf("detail = %q, want S3 error text with redacted secrets", detail)
		}
		for _, forbidden := range []string{s3KeyID, s3Secret, db.Password} {
			if strings.Contains(out, forbidden) {
				t.Errorf("credential %q leaked:\n%s", forbidden, out)
			}
		}
	})
}

// With detailed logs off, a collection failure on a file with a placeholder
// title never logs the title, omits detail, and carries its fixed cause in error.
func TestCollectionFailureWithDetailOffOmitsTitleAndNamesCause(t *testing.T) {
	t.Parallel()

	const (
		secretTitle = "Sample Secret Film (2024)"
		filmRelPath = secretTitle + "/" + secretTitle + ".mkv"
	)

	filmsDir := t.TempDir()
	fullPath := filepath.Join(filmsDir, filmRelPath)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte("not a valid video file"), 0o644); err != nil {
		t.Fatal(err)
	}

	db := servertest.NewDatabase(t)
	lines := append(servertest.Settings(t, db, "127.0.0.1:0"), diskLines("films", filmsDir)...)
	lines = append(lines, diskLines("made", t.TempDir())...)
	lines = append(lines, "made.location = made")
	cfgPath := servertest.ConfigFile(t, lines)
	env := servertest.Env(db.Password)

	// Migrate once via location/api? Start worker briefly after installing a trigger
	// once schema exists: run scan request? No, start api/account to apply migrations cleanly.
	code, migrateOut := runCommand(t, env, "account", "list", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("migrating database via account list failed (%d):\n%s", code, migrateOut)
	}

	// Install a trigger on readings updates that fails with an error carrying
	// the placeholder title when the worker records the end of the reading.
	host, port := servertest.PostgresAddress(t)
	conn, err := pgx.Connect(context.Background(), fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		db.User, db.Password, host, port, db.Name))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(context.Background(), fmt.Sprintf(`
		CREATE FUNCTION fail_reading_commit() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF OLD.worker IS NOT NULL AND NEW.worker IS NULL THEN
				RAISE EXCEPTION 'reading commit failed for %s' USING ERRCODE = 'P0001';
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER fail_reading_commit BEFORE UPDATE ON readings
			FOR EACH ROW EXECUTE FUNCTION fail_reading_commit();`, secretTitle))
	if err != nil {
		t.Fatal(err)
	}

	process := servertest.Start(t, env, "worker", "--config", cfgPath)
	awaitOutputLine(t, process, "recording the end of a check failed")
	out := process.Out().String()
	process.Terminate()
	process.ExitCode(t)

	if strings.Contains(out, secretTitle) {
		t.Fatalf("detail-off collection log leaked film title %q:\n%s", secretTitle, out)
	}
	if strings.Contains(out, db.Password) {
		t.Fatalf("detail-off collection log leaked database password:\n%s", out)
	}
	rec := findJSONLog(t, out, "recording the end of a check failed")
	if _, hasDetail := rec["detail"]; hasDetail {
		t.Errorf("detail-off collection log should omit detail: %v", rec)
	}
	if got, _ := rec["error"].(string); got != "SQLSTATE P0001" {
		t.Errorf("error = %q, want %q in %v", got, "SQLSTATE P0001", rec)
	}
}

func withSetting(lines []string, key, value string) []string {
	out := append([]string{}, lines...)
	prefix := key + " = "
	for index, line := range out {
		if strings.HasPrefix(line, prefix) {
			out[index] = prefix + value
			return out
		}
	}
	return append(out, prefix+value)
}

func startServerWithEnv(t *testing.T, env, lines []string) (*servertest.Process, string) {
	t.Helper()
	process := servertest.Start(t, env, "api", "--config", servertest.ConfigFile(t, lines))
	addr := process.Await(t, "the listening line", servertest.ListenedLine)[1]
	process.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))
	return process, "http://" + addr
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
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		return record
	}
	t.Fatalf("no JSON log line containing %q in:\n%s", msgFragment, out)
	return nil
}
