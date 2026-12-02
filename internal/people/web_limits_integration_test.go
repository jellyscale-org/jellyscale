//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// Operator commands that end an account's sign-ins count only sign-ins that
// were still live, agreeing with account list, while still deleting ended web
// rows from Postgres.
func TestOperatorSignOutAndTurnOffCountOnlyLiveWebSignIns(t *testing.T) {
	web := newWebServer(t)
	web.deploy.holdPeriodicChecks()

	t.Run("sign-out all with only an ended web sign-in", func(t *testing.T) {
		web := web.at(t)
		subject := "ended-count-signout"
		_, done := web.signIn(web.browser(), subject, "Chrome")
		deviceID := stringField(t, done.object(t)["device"].(map[string]any), "id")
		accountID := web.deploy.accountOf(subject)["id"]
		servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET last_used_at = now() - interval '15 days' WHERE id = $1", deviceID)

		if got := web.deploy.accountOf(subject)["devices"]; got != "0" {
			t.Fatalf("account list shows %s devices for an ended web sign-in, want 0", got)
		}
		out, code := web.deploy.operate("account", "sign-out", "--account", accountID, "--all")
		if code != 0 {
			t.Fatalf("account sign-out --all exited %d:\n%s", code, out)
		}
		if !strings.Contains(out, "0 devices signed out") {
			t.Fatalf("account sign-out --all printed %q, want 0 devices signed out", out)
		}
		if left := web.deploy.count("select count(*)::text from devices where account_id = '" + accountID + "'"); left != 0 {
			t.Fatalf("account sign-out --all left %d expired rows in devices, want 0", left)
		}
	})

	t.Run("account off with only an ended web sign-in", func(t *testing.T) {
		web := web.at(t)
		subject := "ended-count-off"
		_, done := web.signIn(web.browser(), subject, "Firefox")
		deviceID := stringField(t, done.object(t)["device"].(map[string]any), "id")
		accountID := web.deploy.accountOf(subject)["id"]
		servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET last_used_at = now() - interval '15 days' WHERE id = $1", deviceID)

		out, code := web.deploy.operate("account", "off", "--account", accountID)
		if code != 0 {
			t.Fatalf("account off exited %d:\n%s", code, out)
		}
		if !strings.Contains(out, "Devices ended: 0") {
			t.Fatalf("account off printed %q, want Devices ended: 0", out)
		}
		if left := web.deploy.count("select count(*)::text from devices where account_id = '" + accountID + "'"); left != 0 {
			t.Fatalf("account off left %d expired rows in devices, want 0", left)
		}
	})

	t.Run("sign-out all with one live and one ended web sign-in", func(t *testing.T) {
		web := web.at(t)
		subject := "ended-count-mixed"
		_, expiredDone := web.signIn(web.browser(), subject, "Old browser")
		expiredID := stringField(t, expiredDone.object(t)["device"].(map[string]any), "id")
		web.signIn(web.browser(), subject, "Current browser")
		accountID := web.deploy.accountOf(subject)["id"]
		servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET last_used_at = now() - interval '15 days' WHERE id = $1", expiredID)

		if got := web.deploy.accountOf(subject)["devices"]; got != "1" {
			t.Fatalf("account list shows %s devices, want 1", got)
		}
		out, code := web.deploy.operate("account", "sign-out", "--account", accountID, "--all")
		if code != 0 {
			t.Fatalf("account sign-out --all exited %d:\n%s", code, out)
		}
		if !strings.Contains(out, "1 devices signed out") {
			t.Fatalf("account sign-out --all printed %q, want 1 devices signed out", out)
		}
		if left := web.deploy.count("select count(*)::text from devices where account_id = '" + accountID + "'"); left != 0 {
			t.Fatalf("account sign-out --all left %d rows in devices, want 0", left)
		}
	})
}

// dstTZAroundNow builds a POSIX TZ string whose spring-forward (when forward
// is true) or fall-back (when forward is false) transition happened two days
// before today, so calendar-day intervals of 14 and 30 days span 335/719 or
// 337/721 hours regardless of the date the test runs.
func dstTZAroundNow(forward bool) string {
	now := time.Now().UTC()
	recent := now.AddDate(0, 0, -2)
	opposite := now.AddDate(0, 0, 180)
	// POSIX J-days are 1..365 ignoring Feb 29.
	jday := func(ts time.Time) int {
		day := ts.YearDay()
		if ts.Month() > time.February && isLeapYear(ts.Year()) {
			day--
		}
		return day
	}
	start, end := jday(recent), jday(opposite)
	if !forward {
		start, end = end, start
	}
	return fmt.Sprintf("STD0DST-1,J%d/0,J%d/0", start, end)
}

func isLeapYear(year int) bool {
	return (year%4 == 0 && year%100 != 0) || year%400 == 0
}

// The 14-day idle and 30-day maximum limits are exact elapsed durations (336
// and 720 hours) and do not shift by an hour across daylight saving transitions
// in a non-UTC Postgres session timezone.
func TestWebSignInLimitsDoNotShiftAcrossDaylightSaving(t *testing.T) {
	cases := []struct {
		name         string
		forward      bool
		wantDayHours string // What Postgres calendar "14 days" spans under this TZ.
		column       string
		age          string
		wantSignedIn bool
	}{
		{"spring forward keeps idle sign-in at 335h30m", true, "335", "last_used_at", "335 hours 30 minutes", true},
		{"spring forward keeps max-age sign-in at 719h30m", true, "335", "created_at", "719 hours 30 minutes", true},
		{"fall back ends idle sign-in at 336h30m", false, "337", "last_used_at", "336 hours 30 minutes", false},
		{"fall back ends max-age sign-in at 720h30m", false, "337", "created_at", "720 hours 30 minutes", false},
	}

	for _, forward := range []bool{true, false} {
		label := "spring-forward"
		if !forward {
			label = "fall-back"
		}
		t.Run(label, func(t *testing.T) {
			issuer := newScriptedIssuer(t)
			deploy := newFakeDeployment(t, issuer.fakeProvider)
			tz := dstTZAroundNow(forward)
			servertest.RunSQL(t, deploy.db.Name, fmt.Sprintf("ALTER DATABASE %s SET TimeZone = '%s'", servertest.Quote(deploy.db.Name), tz))
			base, process := deploy.serve()
			web := &webServer{t: t, deploy: deploy, issuer: issuer, process: process, base: base, sign: new(atomic.Int32)}
			web.deploy.holdPeriodicChecks()

			// Confirm the database session truly crosses a DST transition on a 14-day calendar interval.
			wantHours := "335"
			if !forward {
				wantHours = "337"
			}
			gotHours := web.deploy.row("SELECT round(extract(epoch from (now() - (now() - interval '14 days'))) / 3600)::int::text")
			if gotHours != wantHours {
				t.Fatalf("timezone %s spanned %s hours for calendar 14 days, want %s", tz, gotHours, wantHours)
			}

			for _, item := range cases {
				if item.forward != forward {
					continue
				}
				subject := "dst-viewer-" + web.newTag()
				tab, done := web.signIn(web.browser(), subject, "")
				id := stringField(t, done.object(t)["device"].(map[string]any), "id")
				servertest.RunSQL(t, web.deploy.db.Name, "UPDATE devices SET "+item.column+" = now() - $2::interval WHERE id = $1", id, item.age)
				got := tab.me()
				if item.wantSignedIn {
					if got.status != http.StatusOK {
						t.Fatalf("%s: status %d, want 200: %s", item.name, got.status, got.body)
					}
					if devices := web.deploy.accountOf(subject)["devices"]; devices != "1" {
						t.Fatalf("%s: account list shows %s devices, want 1", item.name, devices)
					}
				} else {
					wantNotSignedIn(t, item.name, got)
					if devices := web.deploy.accountOf(subject)["devices"]; devices != "0" {
						t.Fatalf("%s: account list shows %s devices, want 0", item.name, devices)
					}
				}
			}
		})
	}
}
