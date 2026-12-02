//go:build integration

package people_test

import (
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// requestAt is a signed-in request of the tab sent to another replica of the
// same server, which is told the server's own address as the page's origin.
func (tab *webTab) requestAt(base, method, path string) webReply {
	tab.t.Helper()
	return webSend(tab.t, tab.browser.client, method, base+path, tab.browser.sameOrigin(method, tab.key), nil)
}

// deviceOf is the entry of the device list with that id, or nil.
func deviceOf(devices []map[string]any, id string) map[string]any {
	for _, device := range devices {
		if device["id"] == id {
			return device
		}
	}
	return nil
}

// However a web sign-in ends, its next request is not signed in, on the replica
// that served it and on another, and the person's other devices are not ended
// by the ways that end only that one.
func TestAWebSignInEndsAtItsNextRequestOnEveryReplicaHoweverItEnded(t *testing.T) {
	web := newWebServer(t)
	replica, _ := web.deploy.replica()
	ways := []struct {
		name       string
		end        func(t *testing.T, web *webServer, tab *webTab, deviceID, phone, subject string)
		phoneStays bool
	}{
		{"signed out there", func(t *testing.T, web *webServer, tab *webTab, _, _, _ string) {
			if got := tab.request(http.MethodPost, "/api/v1/sign-out"); got.status != http.StatusNoContent {
				t.Fatalf("signing out: status %d, want 204: %s", got.status, got.body)
			}
		}, true},
		{"signed out from a phone's device list", func(t *testing.T, web *webServer, _ *webTab, id, phone, _ string) {
			if got := deleteDevice(t, web.base, phone, id); got.status != http.StatusNoContent {
				t.Fatalf("signing the browser out from the phone: status %d, want 204: %s", got.status, got.body)
			}
		}, true},
		{"signed out by the operator", func(t *testing.T, web *webServer, _ *webTab, _, _, subject string) {
			if out, code := web.deploy.operate("account", "sign-out", "--account", web.deploy.accountOf(subject)["id"], "--all"); code != 0 {
				t.Fatalf("the operator's sign-out: exit %d: %s", code, out)
			}
		}, false},
		{"the account turned off", func(t *testing.T, web *webServer, _ *webTab, _, _, subject string) {
			if out, code := web.deploy.operate("account", "off", "--account", web.deploy.accountOf(subject)["id"]); code != 0 {
				t.Fatalf("turning the account off: exit %d: %s", code, out)
			}
		}, false},
		{"unused for 14 days", func(t *testing.T, web *webServer, _ *webTab, id, _, _ string) {
			servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET last_used_at = now() - interval '14 days 1 hour' WHERE id = $1", id)
		}, true},
		{"30 days after it began", func(t *testing.T, web *webServer, _ *webTab, id, _, _ string) {
			servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET created_at = now() - interval '30 days 1 hour' WHERE id = $1", id)
		}, true},
	}
	for _, way := range ways {
		t.Run(way.name, func(t *testing.T) {
			web := web.at(t)
			subject := "ending-viewer-" + web.newTag()
			tab, done := web.signIn(web.browser(), subject, "Chrome on Linux")
			phone := web.phone(subject)
			id := stringField(t, done.object(t)["device"].(map[string]any), "id")
			if got := tab.requestAt(replica, http.MethodGet, "/api/v1/me"); got.status != http.StatusOK {
				t.Fatalf("before it ended, on the other replica: status %d, want 200: %s", got.status, got.body)
			}
			way.end(t, web, tab, id, phone, subject)
			wantNotSignedIn(t, "the next request", tab.me())
			wantNotSignedIn(t, "the next request on another replica", tab.requestAt(replica, http.MethodGet, "/api/v1/me"))
			wantNotSignedIn(t, "the list on another replica", tab.requestAt(replica, http.MethodGet, "/api/v1/devices"))
			if way.phoneStays {
				if got := me(t, web.base, phone); got.status != http.StatusOK {
					t.Fatalf("the phone's own sign-in after the browser's ended: status %d, want 200: %s", got.status, got.body)
				}
				if deviceOf(deviceList(t, web.base, phone), id) != nil {
					t.Fatalf("the browser's ended sign-in is still in the phone's device list")
				}
			}
		})
	}
}

// A web sign-in lasts to the last moment of its limits: just under 14 days
// unused, and just under 30 days after it began however much it is used. Only
// a web sign-in has those limits: a phone's stays however long it is unused.
func TestAWebSignInStaysUntilItsLimitsAndAPhoneHasNone(t *testing.T) {
	web := newWebServer(t)
	rows := []struct {
		name     string
		column   string
		interval string
		signedIn bool
	}{
		{"unused for 13 days 23 hours", "last_used_at", "13 days 23 hours", true},
		{"unused for 14 days 1 hour", "last_used_at", "14 days 1 hour", false},
		{"in use, 29 days 23 hours after it began", "created_at", "29 days 23 hours", true},
		{"in use, 30 days 1 hour after it began", "created_at", "30 days 1 hour", false},
	}
	for _, row := range rows {
		subject := "limit-viewer-" + web.newTag()
		tab, done := web.signIn(web.browser(), subject, "")
		id := stringField(t, done.object(t)["device"].(map[string]any), "id")
		servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET "+row.column+" = now() - $2::interval WHERE id = $1", id, row.interval)
		got := tab.me()
		if row.signedIn && got.status != http.StatusOK {
			t.Fatalf("%s: status %d, want 200: %s", row.name, got.status, got.body)
		}
		if !row.signedIn {
			wantNotSignedIn(t, row.name, got)
		}
	}
	phone := web.phone("limit-phone-viewer")
	setLastUsed(t, web.deploy, deviceIDOf(t, web.deploy, phone), "40 days")
	if got := me(t, web.base, phone); got.status != http.StatusOK {
		t.Fatalf("a phone unused for 40 days: status %d, want 200: %s", got.status, got.body)
	}
}

// An ended web sign-in is swept, and the provider's grant of an account it was
// the last sign-in of goes with it, while an account that still has a device
// keeps its grant.
func TestAnEndedWebSignInIsSweptAndTakesTheLastGrantWithIt(t *testing.T) {
	web := newWebServer(t)
	web.signIn(web.browser(), "only-web-viewer", "")
	web.signIn(web.browser(), "web-and-phone-viewer", "")
	phone := web.phone("web-and-phone-viewer")
	grantsOf := func(subject string) int {
		return web.deploy.count("select count(*)::text from provider_grants where account_id in (select id from accounts where subject = '" + subject + "')")
	}
	if grantsOf("only-web-viewer") == 0 || grantsOf("web-and-phone-viewer") == 0 {
		t.Fatalf("the provider's grants are not kept while the sign-ins live")
	}
	web.ago("created_at", "31 days")
	waitFor(t, "the minute job to sweep the ended web sign-ins", func() bool { return web.webDevices() == 0 })
	waitFor(t, "the grant of the account with no device left to go", func() bool { return grantsOf("only-web-viewer") == 0 })
	if grantsOf("web-and-phone-viewer") == 0 {
		t.Fatalf("the grant of an account that still has a phone was removed")
	}
	if got := me(t, web.base, phone); got.status != http.StatusOK {
		t.Fatalf("the phone after the web sign-ins were swept: status %d, want 200: %s", got.status, got.body)
	}
}

// A web sign-in is in the person's list of devices with its name, flagged as the
// one in use only for the browser itself, and is signed out from there like any
// other: from a phone, or from the browser itself.
func TestAWebSignInIsListedAndSignedOutLikeAnyOtherDevice(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, done := web.signIn(visitor, "listed-viewer", "Firefox on Android")
	webID := stringField(t, done.object(t)["device"].(map[string]any), "id")
	phone := web.phone("listed-viewer")
	phoneID := deviceIDOf(t, web.deploy, phone)

	fromPhone := deviceList(t, web.base, phone)
	fromBrowser := tab.devices()
	if len(fromPhone) != 2 || len(fromBrowser) != 2 {
		t.Fatalf("the lists hold %d and %d devices, want the browser and the phone in both", len(fromPhone), len(fromBrowser))
	}
	for label, list := range map[string][]map[string]any{"the phone's list": fromPhone, "the browser's list": fromBrowser} {
		entry := deviceOf(list, webID)
		if entry == nil {
			t.Fatalf("%s lacks the web sign-in: %v", label, list)
		}
		checkDeviceKeys(t, entry)
		if entry["app"] != "web" || entry["name"] != "Firefox on Android" {
			t.Fatalf("%s shows the web sign-in as %v, want app web and its name", label, entry)
		}
		utcTime(t, label, entry, "signedInAt")
		utcTime(t, label, entry, "lastUsedAt")
	}
	if deviceOf(fromPhone, webID)["current"] != false || deviceOf(fromBrowser, webID)["current"] != true || deviceOf(fromBrowser, phoneID)["current"] != false {
		t.Fatalf("the lists flag the device in use wrongly: the phone's %v, the browser's %v", fromPhone, fromBrowser)
	}

	// From the browser, the phone is signed out.
	if got := tab.request(http.MethodDelete, "/api/v1/devices/"+phoneID); got.status != http.StatusNoContent {
		t.Fatalf("signing the phone out from the browser: status %d, want 204: %s", got.status, got.body)
	}
	wantRefusal(t, "the phone after the browser signed it out", me(t, web.base, phone), http.StatusUnauthorized, "not-signed-in", "sign-in")

	// A sign-in without a name has none in the list.
	unnamed, unnamedDone := web.signIn(web.browser(), "listed-viewer", "")
	if name, present := unnamedDone.object(t)["device"].(map[string]any)["name"]; !present || name != nil {
		t.Fatalf("a web sign-in sent with no name has the name %v, want null", name)
	}
	if entry := deviceOf(unnamed.devices(), stringField(t, unnamedDone.object(t)["device"].(map[string]any), "id")); entry == nil || entry["name"] != nil {
		t.Fatalf("the unnamed web sign-in's list entry is %v, want a null name", entry)
	}
}

// Signing out of a browser ends its sign-in and tells the browser to drop its
// cookie, with the attributes it was set with; the old cookie and key then sign
// no one in, and signing out again is refused.
func TestSigningOutOfABrowserEndsItAndExpiresItsCookie(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "leaving-viewer", "")
	cookie := loopbackSessionCookie + "=" + visitor.holds(loopbackSessionCookie)
	out := tab.request(http.MethodPost, "/api/v1/sign-out")
	if out.status != http.StatusNoContent {
		t.Fatalf("signing out: status %d, want 204: %s", out.status, out.body)
	}
	wantUncached(t, "the sign-out", out)
	if lines := out.header.Values("Set-Cookie"); len(lines) != 1 {
		t.Fatalf("the sign-out sets %d cookies %q, want only the session's end", len(lines), lines)
	}
	wantExpired(t, "the sign-out", out.cookie(loopbackSessionCookie), loopbackSessionCookie, http.SameSiteStrictMode, false)
	if visitor.holds(loopbackSessionCookie) != "" {
		t.Fatalf("the browser still holds the session cookie after signing out")
	}
	header := visitor.sameOrigin(http.MethodGet, tab.key)
	header.Set("Cookie", cookie)
	wantNotSignedIn(t, "the old cookie with its key", webSend(t, appClient, http.MethodGet, web.base+"/api/v1/me", header, nil))
	wantNotSignedIn(t, "a second sign-out", tab.request(http.MethodPost, "/api/v1/sign-out"))
	if web.webDevices() != 0 {
		t.Fatalf("%d web sign-ins remain after signing out", web.webDevices())
	}
}
