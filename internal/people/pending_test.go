package people

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A phone pending cookie omits the zero Started time, a web pending cookie
// carries its non-zero Started time, and an older phone cookie that still
// holds the zero timestamp remains readable.
func TestPendingStartedOmittedForPhonesAndOldCookiesStayReadable(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		base := "http://" + request.Host
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"jwks_uri":               base + "/jwks",
		})
	}))
	t.Cleanup(provider.Close)

	service := testService(t, provider.URL, provider.Client())
	_, sealedPhone, err := service.Begin(context.Background(), "android-mobile", strings.Repeat("c", 43), strings.Repeat("s", 43))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	rawPhone, err := base64.RawURLEncoding.DecodeString(sealedPhone)
	if err != nil {
		t.Fatal(err)
	}
	plainPhone, err := service.open(rawPhone, "pending sign-in")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plainPhone), `"Started"`) || strings.Contains(string(plainPhone), "0001-01-01") {
		t.Fatalf("phone pending JSON carries zero Started field: %s", plainPhone)
	}

	_, sealedWeb, err := service.BeginWeb(context.Background(), strings.Repeat("c", 43), strings.Repeat("s", 43), "/watch")
	if err != nil {
		t.Fatalf("BeginWeb: %v", err)
	}
	openedWeb, err := service.OpenPending(sealedWeb)
	if err != nil {
		t.Fatalf("OpenPending(web): %v", err)
	}
	if !openedWeb.Web || openedWeb.Started.IsZero() {
		t.Fatalf("web pending lost Started: %+v", openedWeb)
	}

	// Older releases serialized zero time.Time as 0001-01-01T00:00:00Z; keep them readable across rollout.
	legacyJSON := `{"App":"android-mobile","Challenge":"` + strings.Repeat("c", 43) + `","AppState":"` + strings.Repeat("s", 43) + `","State":"provider-state","Nonce":"provider-nonce","Verifier":"provider-verifier","Started":"0001-01-01T00:00:00Z","Expires":"` + time.Now().Add(PendingLife).UTC().Format(time.RFC3339Nano) + `"}`
	sealedLegacy := base64.RawURLEncoding.EncodeToString(service.seal([]byte(legacyJSON), "pending sign-in"))
	openedLegacy, err := service.OpenPending(sealedLegacy)
	if err != nil {
		t.Fatalf("OpenPending(legacy): %v", err)
	}
	if openedLegacy.App != "android-mobile" || openedLegacy.State != "provider-state" || !openedLegacy.Started.IsZero() {
		t.Fatalf("legacy pending decoded unexpectedly: %+v", openedLegacy)
	}
}
