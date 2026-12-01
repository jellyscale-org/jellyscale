// Package browsertest runs Node scenarios that drive a real browser (Playwright,
// test/browser) against the real server and a disposable PocketID, for the
// browser tier of the tests (build tag browser, test/browser.sh).
//
// A check starts a Stack, and Each runs it once for every browser the run names
// and every screen size. Pass.Run starts one scenario as a subprocess and answers
// the steps it asks for over a small control channel, so a scenario can change the
// server's or the provider's state between two browser steps.
package browsertest
