//go:build browser

package people_test

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/browsertest"
)

// tvApprovalPageHTML stands in for Octave Web's page at /tv until Octave builds
// it. A browser not signed in shows nothing about the TV, signs in with a proof
// for its code in one trip when identity says the server takes one, then shows
// what is asking, and Approve sends that proof. A browser already signed in
// shows what is asking first, and Approve goes to the provider for a proof and
// approves on the way back.
const tvApprovalPageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>TV Approval Test Page</title>
<style>
  body { font-family: sans-serif; margin: 16px; }
  button { display: inline-block; margin: 6px 4px; padding: 10px 14px; font-size: 16px; }
</style>
</head>
<body>
<h1>Approve a TV</h1>
<p id="status">loading</p>
<p id="code"></p>
<p id="app"></p>
<p id="name"></p>
<button id="sign-in" type="button" hidden>Sign in</button>
<button id="approve" type="button" hidden>Approve</button>
<script>
const statusEl = document.getElementById("status");
const signInButton = document.getElementById("sign-in");
const approveButton = document.getElementById("approve");
const code = new URLSearchParams(location.search).get("code") || "";
const returnPath = "/tv?code=" + encodeURIComponent(code);

function base64url(bytes) {
  let binary = "";
  for (let index = 0; index < bytes.length; index++) {
    binary += String.fromCharCode(bytes[index]);
  }
  return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/g, "");
}

function randomBase64url(byteCount) {
  const bytes = new Uint8Array(byteCount);
  crypto.getRandomValues(bytes);
  return base64url(bytes);
}

async function sha256Base64url(text) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return base64url(new Uint8Array(digest));
}

function refused(body) {
  statusEl.textContent = "refused " + (body.reason || "failed");
}

async function startTrip(kind, pageKey, extra) {
  const state = randomBase64url(32);
  sessionStorage.setItem("pendingState", state);
  sessionStorage.setItem("pendingKind", kind);
  const query = new URLSearchParams(Object.assign({}, extra, {
    challenge: await sha256Base64url(pageKey),
    state,
    return: returnPath,
  }));
  location.assign("/api/v1/sign-in/web?" + query.toString());
}

// proof is the proof a sign-in from the TV's code carried, kept in page memory only.
let proof = "";

async function serverProvesOnSignIn() {
  const response = await fetch("/api");
  const identity = await response.json().catch(() => ({}));
  const version = (identity.versions || []).find((entry) => entry.version === "v1") || {};
  return ((version.optionalFields || {}).webSignIn || []).includes("proveFor");
}

async function startSignIn() {
  const pageKey = randomBase64url(32);
  sessionStorage.setItem("pendingPageKey", pageKey);
  if (await serverProvesOnSignIn()) {
    await startTrip("proving", pageKey, { proveFor: code });
    return;
  }
  await startTrip("sign-in", pageKey, {});
}

async function startProof() {
  await startTrip("proof", localStorage.getItem("pageKey"), { approve: code });
}

async function pressApprove() {
  if (!proof) {
    await startProof();
    return;
  }
  const carried = proof;
  proof = "";
  await approve(carried);
}

async function showApproval() {
  const pageKey = localStorage.getItem("pageKey");
  if (!pageKey) {
    statusEl.textContent = "signed-out";
    signInButton.hidden = false;
    return;
  }
  const response = await fetch("/api/v1/tv-approvals/" + encodeURIComponent(code), {
    headers: { "Jellyscale-Page-Key": pageKey },
  });
  const body = await response.json().catch(() => ({}));
  if (response.status === 401 && body.reason === "not-signed-in") {
    localStorage.removeItem("pageKey");
    statusEl.textContent = "signed-out";
    signInButton.hidden = false;
    return;
  }
  if (response.status !== 200) {
    refused(body);
    return;
  }
  document.getElementById("code").textContent = body.code;
  document.getElementById("app").textContent = body.app;
  document.getElementById("name").textContent = body.name || "";
  statusEl.textContent = "found";
  approveButton.hidden = false;
}

async function finishSignIn(signInCode, pageKey) {
  const response = await fetch("/api/v1/sign-in/web", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ code: signInCode, pageKey, name: "Approving Browser" }),
  });
  if (response.status !== 201) {
    refused(await response.json().catch(() => ({})));
    return false;
  }
  localStorage.setItem("pageKey", pageKey);
  return true;
}

async function approve(proof) {
  const response = await fetch("/api/v1/tv-approvals/" + encodeURIComponent(code), {
    method: "POST",
    headers: { "Content-Type": "application/json", "Jellyscale-Page-Key": localStorage.getItem("pageKey") },
    body: JSON.stringify({ proof }),
  });
  if (response.status === 204) {
    statusEl.textContent = "approved";
    return;
  }
  refused(await response.json().catch(() => ({})));
}

async function init() {
  const fragment = new URLSearchParams(location.hash.slice(1));
  // The fragment goes before anything else can read or leak it.
  history.replaceState(null, "", location.pathname + location.search);
  const expected = sessionStorage.getItem("pendingState");
  const kind = sessionStorage.getItem("pendingKind");
  const pendingKey = sessionStorage.getItem("pendingPageKey");
  sessionStorage.clear();
  if (fragment.has("state")) {
    if (!expected || fragment.get("state") !== expected) {
      statusEl.textContent = "foreign-return";
      return;
    }
    if (fragment.has("reason")) {
      refused({ reason: fragment.get("reason") });
      return;
    }
    if (kind === "proof") {
      await approve(fragment.get("proof"));
      return;
    }
    if ((kind === "sign-in" || kind === "proving") && !(await finishSignIn(fragment.get("code"), pendingKey))) {
      return;
    }
    if (kind === "proving") {
      proof = fragment.get("proof") || "";
    }
  }
  await showApproval();
}

signInButton.addEventListener("click", () => startSignIn());
approveButton.addEventListener("click", () => pressApprove());
init();
</script>
</body>
</html>
`

// standInTV is a TV app at the front's address: its verifier, and the code it shows.
type standInTV struct {
	verifier string
	code     string
}

var tvClientOverTLS = &http.Client{
	Timeout:   15 * time.Second,
	Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
}

// tvCall posts body to the front's path and returns the status and the answer.
func tvCall(t *testing.T, target string, body map[string]any) (int, map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := tvClientOverTLS.Post(target, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("the stand-in TV's request to %s: %v", target, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	answer := map[string]any{}
	_ = json.Unmarshal(raw, &answer)
	return response.StatusCode, answer
}

// A person approves a TV from a browser: once in a browser not yet signed in,
// which signs in through PocketID on the way and is asked for the passkey once
// in all, and once in the same browser, now signed in, which is asked again for
// that approval. The page shows what the TV said it is, and the TV is then
// signed in as the person, in their devices. At one size of each browser,
// Approve is pressed more than a minute after the sign-in, and still approves.
func TestATVIsApprovedFromABrowserThroughThePasskeyStep(t *testing.T) {
	browsertest.Each(t, func(t *testing.T, pass browsertest.Pass) {
		stack := browsertest.StartStack(t)
		stack.Front.Page("/tv", tvApprovalPageHTML)
		person := stack.Viewer("viewer-tv")
		tvs := map[string]*standInTV{}
		credentials := map[string]string{}
		label := func(args json.RawMessage) string {
			var named struct {
				TV string `json:"tv"`
			}
			if err := json.Unmarshal(args, &named); err != nil || named.TV == "" {
				t.Fatalf("a step names no TV: %s", args)
			}
			return named.TV
		}

		pass.Run(t, "tv_approval", stack, map[string]any{
			"provider": stack.Provider.Issuer,
		}, map[string]browsertest.Step{
			"login-code": func(*testing.T, json.RawMessage) any {
				return stack.Provider.LoginCode(person)
			},
			"tv-start": func(t *testing.T, args json.RawMessage) any {
				tv := &standInTV{verifier: browserRandomToken(t)}
				sum := sha256.Sum256([]byte(tv.verifier))
				status, answer := tvCall(t, stack.Front.HTTPS+"/api/v1/tv-sign-ins", map[string]any{
					"app": "android-tv", "challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "name": "Living Room TV",
				})
				if status != http.StatusCreated {
					t.Fatalf("the stand-in TV asking for a code: status %d, want 201: %v", status, answer)
				}
				tv.code, _ = answer["code"].(string)
				tvs[label(args)] = tv
				return map[string]any{"code": tv.code, "approveAt": answer["approveAt"]}
			},
			"tv-finish": func(t *testing.T, args json.RawMessage) any {
				tv := tvs[label(args)]
				status, answer := tvCall(t, stack.Front.HTTPS+"/api/v1/tv-sign-ins/finish", map[string]any{"code": tv.code, "verifier": tv.verifier})
				if credential, ok := answer["credential"].(string); ok {
					credentials[label(args)] = credential
				}
				return status
			},
			"tv-is-signed-in": func(t *testing.T, args json.RawMessage) any {
				request, err := http.NewRequest(http.MethodGet, stack.Front.HTTPS+"/api/v1/me", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+credentials[label(args)])
				response, err := tvClientOverTLS.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				_ = response.Body.Close()
				if response.StatusCode != http.StatusOK {
					t.Fatalf("the approved TV's credential: status %d, want 200", response.StatusCode)
				}
				out := operateStack(t, stack, "account", "devices", "--account", stackAccountID(t, stack, person))
				return strings.Count(out, "\tandroid-tv\t")
			},
		})
	})
}
