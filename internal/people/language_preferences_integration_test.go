//go:build integration

package people_test

import (
	"net/http"
	"testing"
)

// A profile keeps one set of language preferences, signed-in devices of that
// profile read the same set, and nobody else's is exposed. Write validation
// keeps the set on a refused request.
func TestLanguagePreferencesFollowTheProfileAndNoOneElse(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	first := provider.signIn(t, base, "same-person", "android-mobile")
	second := provider.signIn(t, base, "same-person", "apple-mobile")
	other := provider.signIn(t, base, "another-person", "android-mobile")
	path := base + "/api/v1/preferences/languages"
	read := func(credential string) reply {
		t.Helper()
		return send(t, appClient, http.MethodGet, path, bearer(credential), nil)
	}
	defaults := map[string]any{"audioMode": "original", "preferredAudioLanguage": nil, "subtitleMode": "off", "preferredSubtitleLanguage": nil}
	wantPreferences(t, "defaults for the first device", read(first), defaults)
	wantPreferences(t, "defaults for another viewer", read(other), defaults)

	write := send(t, appClient, http.MethodPut, path, bearer(first), map[string]any{
		"audioMode": "preferred", "preferredAudioLanguage": "en",
		"subtitleMode": "when-needed", "preferredSubtitleLanguage": "pt-BR",
	})
	kept := map[string]any{"audioMode": "preferred", "preferredAudioLanguage": "eng", "subtitleMode": "when-needed", "preferredSubtitleLanguage": "por-BR"}
	wantPreferences(t, "the write's answer", write, kept)
	wantPreferences(t, "another device of the same profile", read(second), kept)
	wantPreferences(t, "another viewer", read(other), defaults)

	for _, body := range []map[string]any{
		{"audioMode": "anything", "subtitleMode": "off"},
		{"audioMode": "original", "subtitleMode": "anything"},
		{"audioMode": "preferred", "subtitleMode": "off"},
		{"audioMode": "original", "subtitleMode": "off", "preferredAudioLanguage": "eng"},
		{"audioMode": "original", "subtitleMode": "off", "preferredAudioLanguage": "not-a-language"},
	} {
		wantRefusal(t, "an invalid write", send(t, appClient, http.MethodPut, path, bearer(second), body),
			http.StatusBadRequest, "invalid-request", "update-app")
		wantPreferences(t, "the kept set after a refused write", read(first), kept)
	}
	wantRefusal(t, "no credential", send(t, appClient, http.MethodGet, path, nil, nil),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantRefusal(t, "no credential on a write", send(t, appClient, http.MethodPut, path, nil, defaults),
		http.StatusUnauthorized, "not-signed-in", "sign-in")

	cleared := send(t, appClient, http.MethodPut, path, bearer(second), defaults)
	wantPreferences(t, "cleared languages", cleared, defaults)
	wantPreferences(t, "the first device after clearing", read(first), defaults)
}

func wantPreferences(t *testing.T, label string, answer reply, wanted map[string]any) {
	t.Helper()
	if answer.status != http.StatusOK {
		t.Fatalf("%s: status %d, want 200: %s", label, answer.status, answer.body)
	}
	got := answer.object(t)
	if len(got) != len(wanted) {
		t.Fatalf("%s: the answer has %d fields, want %d: %s", label, len(got), len(wanted), answer.body)
	}
	for field, want := range wanted {
		if got[field] != want {
			t.Errorf("%s: %s is %v, want %v: %s", label, field, got[field], want, answer.body)
		}
	}
}
