//go:build browser

package people_test

import (
	"encoding/json"
	"strings"
	"testing"

	"jellyscale/internal/testenv/browsertest"
	"jellyscale/internal/testenv/servertest"
)

// A viewer signs in to the test page over HTTPS behind a proxy and on plain-HTTP
// loopback, returning to their original path and query. Both halves are required,
// foreign origins fail, cookie attributes hold, and a 1,024-byte return with a
// 128-character state keeps its pending cookie in real browsers.
func TestWebSignInCookiesBothHalvesAndLongestReturn(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := browsertest.StartStack(t)
		mountWebTestPages(stack.Front)
		plainFront := startPlainLoopbackServer(t, stack)
		otherPortHTTPS, otherHostHTTP := startForeignOriginServers(t)
		person := stack.Viewer("viewer-core")

		pass.Run(t, "web_sign_in_core", stack, map[string]any{
			"provider":       stack.Provider.Issuer,
			"plainHttp":      plainFront.HTTP,
			"otherPortHttps": otherPortHTTPS,
			"otherHostHttp":  otherHostHTTP,
			"longestReturn":  longestReturn(),
		}, map[string]browsertest.Step{
			"login-code": func(*testing.T, json.RawMessage) any {
				return stack.Provider.LoginCode(person)
			},
			"refresh-tokens": func(*testing.T, json.RawMessage) any {
				return len(stack.Provider.Proxy().RefreshTokens())
			},
			"observed-responses": func(*testing.T, json.RawMessage) any {
				return stack.Front.Observed()
			},
		})
	})
}

// A hostile service on another HTTPS port of localhost cannot steal a web sign-in
// by planting its own pending cookie, and overwriting a viewer's pending cookie
// mid-sign-in leaves nobody signed in.
func TestHostilePortCannotStealOrFinishAWebSignIn(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := browsertest.StartStack(t)
		mountWebTestPages(stack.Front)
		hostile := startHostilePortService(t)
		person := stack.Viewer("viewer-hostile")

		pass.Run(t, "web_hostile_port", stack, map[string]any{
			"provider": stack.Provider.Issuer,
			"hostile":  hostile.address,
		}, map[string]browsertest.Step{
			"login-code": func(*testing.T, json.RawMessage) any {
				return stack.Provider.LoginCode(person)
			},
			"hostile-forge-start": func(t *testing.T, _ json.RawMessage) any {
				state, authorize := hostile.forgeStart(t, stack.Front.HTTPS)
				return map[string]any{"state": state, "authorize": authorize}
			},
			"hostile-replay": func(t *testing.T, args json.RawMessage) any {
				var payload struct {
					Cookies []stolenCookie `json:"cookies"`
				}
				if err := json.Unmarshal(args, &payload); err != nil {
					t.Fatal(err)
				}
				hostile.replayWithStolenCookies(t, stack.Front.HTTPS, payload.Cookies)
				return nil
			},
			"assert-no-devices": func(t *testing.T, _ json.RawMessage) any {
				if count := servertest.CountRows(t, stack.DB.Name, "SELECT count(*) FROM devices"); count != 0 {
					t.Fatalf("devices table holds %d rows, want 0", count)
				}
				accountID := stackAccountID(t, stack, person)
				out := operateStack(t, stack, "account", "devices", "--account", accountID)
				if strings.Contains(out, "\tweb\t") {
					t.Fatalf("account devices lists a web sign-in:\n%s", out)
				}
				return nil
			},
		})
	})
}

// With PocketID's session still live, every way a web sign-in ends makes the
// next web sign-in ask for the passkey again before returning any code.
func TestEveryEndingOfAWebSignInAsksForThePasskeyAgain(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := browsertest.StartStack(t)
		mountWebTestPages(stack.Front)
		person := stack.Viewer("viewer-reproof")
		var phoneCredential string

		pass.Run(t, "web_reproof", stack, map[string]any{
			"provider": stack.Provider.Issuer,
		}, map[string]browsertest.Step{
			"login-code": func(*testing.T, json.RawMessage) any {
				return stack.Provider.LoginCode(person)
			},
			"sign-out-from-phone": func(t *testing.T, _ json.RawMessage) any {
				if phoneCredential == "" {
					phoneCredential = signInPhoneOnStack(t, stack, person)
				}
				signOutWebFromPhone(t, stack, phoneCredential)
				return nil
			},
			"expire-idle": func(t *testing.T, _ json.RawMessage) any {
				servertest.RunSQL(t, stack.DB.Name, "UPDATE devices SET last_used_at = now() - interval '15 days' WHERE app = 'web'")
				return nil
			},
			"expire-max": func(t *testing.T, _ json.RawMessage) any {
				servertest.RunSQL(t, stack.DB.Name, "UPDATE devices SET created_at = now() - interval '31 days' WHERE app = 'web'")
				return nil
			},
			"account-off-and-on": func(t *testing.T, _ json.RawMessage) any {
				accountID := stackAccountID(t, stack, person)
				operateStack(t, stack, "account", "off", "--account", accountID)
				operateStack(t, stack, "account", "on", "--account", accountID)
				return nil
			},
			"disable-at-provider-and-wait": func(t *testing.T, _ json.RawMessage) any {
				stack.Provider.UpdateUser(person, "viewer-reproof", "viewer-reproof@example.test", true)
				servertest.RunSQL(t, stack.DB.Name, "UPDATE provider_grants SET check_at = now() - interval '1 minute'")
				servertest.WaitUntil(t, "periodic check to end web device after provider disable", func() bool {
					return servertest.CountRows(t, stack.DB.Name, "SELECT count(*) FROM devices WHERE app = 'web'") == 0
				})
				stack.Provider.UpdateUser(person, "viewer-reproof", "viewer-reproof@example.test", false)
				return nil
			},
		})
	})
}

// The test page shows hedged end-by-time words when either limit has passed,
// ignores forged query reasons while showing valid ones, coordinates two tabs
// without losing a newer key, and re-checks me when returning via back button.
func TestPageHedgedWordsForgedReasonTabsAndBackForwardCache(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := browsertest.StartStack(t)
		mountWebTestPages(stack.Front)
		person := stack.Viewer("viewer-page")

		pass.Run(t, "web_page_rules", stack, map[string]any{
			"provider": stack.Provider.Issuer,
		}, map[string]browsertest.Step{
			"login-code": func(*testing.T, json.RawMessage) any {
				return stack.Provider.LoginCode(person)
			},
			"expire-idle": func(t *testing.T, _ json.RawMessage) any {
				servertest.RunSQL(t, stack.DB.Name, "UPDATE devices SET last_used_at = now() - interval '15 days' WHERE app = 'web'")
				return nil
			},
			"expire-max": func(t *testing.T, _ json.RawMessage) any {
				servertest.RunSQL(t, stack.DB.Name, "UPDATE devices SET created_at = now() - interval '31 days' WHERE app = 'web'")
				return nil
			},
			"operator-sign-out-all": func(t *testing.T, _ json.RawMessage) any {
				accountID := stackAccountID(t, stack, person)
				operateStack(t, stack, "account", "sign-out", "--account", accountID, "--all")
				return nil
			},
		})
	})
}
