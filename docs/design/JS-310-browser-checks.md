# JS-310: the browser checks, as specified

These are the checks of [JS-310's design](JS-310.md) (Proof 4, 6, 7, 8, 9 and "Octave Web served by the server") that need a real browser. The repository has no browser harness to run them in: no scenario runner, no committed Playwright or WebDriver use (`spikes/redirect/chromium.mjs` is a one-off that needs an outside `playwright-core` and a fixed browser path), and CI installs no browser. Until one exists they are `unchecked`, and what the server can show without a browser is in the Go checks in `internal/people/web_sign_in_*_integration_test.go`.

## What it needs

- **A runner.** Node and `playwright-core` 1.61 or later (its `context.credentials` does the passkey step in Firefox and Chromium alike). Or Chromium's virtual authenticator over CDP (`WebAuthn.addVirtualAuthenticator`) for Chromium, and geckodriver 0.37.0 or later with Firefox 152 or later for Firefox. A new dependency goes to the tech lead first (docs/lanes.md).
- **Browsers in CI:** Chromium and Firefox 152 or later; about a few hundred MB, downloaded once and cached.
- **A test proxy** (Go, in `internal/testenv`): ends HTTPS with a generated certificate the browser is told to trust (`ignoreHTTPSErrors`), rewrites `Host`, forwards `/api` to the server, and serves one test page at `/` that does what the design's "What Octave must do" steps 2 to 9 say. The Go checks already have such a proxy in `web_sign_in_proxy_integration_test.go` to start from.
- **PocketID reached as `localhost`**, because a WebAuthn relying party can't be an IP address: its `APP_URL` and the server's `identity.issuer` use `localhost`, and the server's `publicAddress` is `https://localhost:<proxy port>` (and again `http://localhost:<port>` for the loopback names).
- **Cost:** about 150 lines of Go for the proxy and the page's server, about 400 of Node for the scenario, and per run four passes (two browsers, a computer and a phone-sized screen of 390 by 844 with touch) of about a minute each, PocketID start included.

## Setup of each pass

1. Start PocketID, the server and the proxy as above. Make one viewer, a client for the server, and a one-time login code for the viewer.
2. In the browser, open PocketID with the code and register a passkey, with the virtual authenticator or `context.credentials` attached to the context (resident key, user verification on and passing, presence simulated). Never sign out of PocketID itself: its session stays live for the rest of the pass.

## The steps and what each must show

1. **Sign in and return** (AC1). Open `/`, press the test page's sign-in. Expect, in order: a navigation to `/api/v1/sign-in/web`, PocketID's own page asking for the passkey, then back at `/` with `#state=…&code=…`. Expect the page to have removed the fragment by `history.replaceState` before it did anything else, and to end on the page it was on (the test page starts from `/watch?x=1`, which must be what it comes back to).
2. **Cookies, set where they should be** (Proof 4). With Playwright's `context.cookies()` and the network log:
   - exactly one `Set-Cookie` of the session, on the `POST /api/v1/sign-in/web` answer, and none on the `302` from `/api/v1/sign-in/return`;
   - the session cookie is `__Host-jellyscale` over HTTPS and `jellyscale` on `http://localhost`, `httpOnly`, `sameSite: Strict`, `path: /`, no `domain`, `secure` over HTTPS only, expiry about 30 days away;
   - the pending cookie was kept during the provider's redirect (it is `Lax`; the sign-in completed) and is gone after the finish;
   - `document.cookie` holds neither.
3. **Both halves** (AC1). From the page: `me` answers 200. `fetch` with the cookie but no `Jellyscale-Page-Key`, and with the header but `credentials: 'omit'`, and with another key, each answer `not-signed-in`. A request from a page of another origin (the test serves a second page on another port of `localhost`, and on another name) answers `wrong-origin` and its preflight fails.
4. **The hostile port** (Proof 1). A second HTTPS server on another port of `localhost` plays the service. From its own machine, with forged headers, it calls `webSignIn` with its own key, then answers a page load by setting the pending cookie it was given (the browser accepts it: cookies ignore ports) and sends the browser to the provider address it was given. The viewer completes the passkey. Expect: the browser comes back to the server's `/#state=<the service's>&code=…`; the test page ignores the foreign `state` and sends nothing; `context.cookies()` holds no session cookie; `me` from the page is `not-signed-in`; the service, given every cookie in `context.cookies()` and its own key, is `not-signed-in` on `me`, the device list and `signOut`; and `account devices` shows none. A second variation sets the pending cookie after the viewer's own start: the viewer comes back to the page that says the sign-in has ended, and nobody is signed in.
5. **Asked for the passkey again** (AC5, Proof 7). With PocketID's session still live, for each way a web sign-in ends in turn (signed out in the page; signed out from a native credential's device list; 14 days unused and 30 days, by moving the stored times; the account turned off and on by the operator's command; the viewer disabled and enabled at PocketID), start a web sign-in again and expect PocketID to ask for the passkey (the authenticator's assertion count rises by one) before any code is returned. The first sign-in's own assertion counts the same way.
6. **The longest return** (Proof 9). Start from a page whose `return` is `/` and 1,023 `&` characters, with a 128-character `state`. Expect the pending cookie to be in `context.cookies()` (not dropped by the browser) and the sign-in to come back to that exact path and query.
7. **Phone screen size.** Steps 1 to 3 again at 390 by 844 with touch: the test page and PocketID's pages are usable, and the sign-in works.
8. **Tabs and the back/forward cache** (Proof 8, Octave's part, on the test page). Two tabs: an old key's refusal in one never removes the key the other stored; a tab that needs to sign in while another's mark is under ten minutes old waits for the key to change. After signing out, going back with the browser's back button makes the page call `me` and show nothing of the person.
9. **Names over HTTPS and on loopback** (Proof 4). Steps 1 and 2 are run once through the HTTPS proxy and once at `http://localhost:<port>`; the cookie names and attributes are those of each.

Not covered by anything here: Safari (outside the task), and the real Octave Web, which JS-317's release check runs again.
