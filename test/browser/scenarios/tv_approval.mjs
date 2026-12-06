// TV approval browser check: a stand-in TV is approved through the test page
// at /tv, first from a browser that isn't signed in, which signs in from the
// TV's code and is asked for the passkey once in all, then from the same
// browser, now signed in, which is asked for the passkey once more to approve.

import { assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

// Once in each browser, Approve waits longer than a sign-in code's minute and
// well within a proof's five minutes. The wait is real and never measured.
const approveLater = 70_000;

// throughPasskey presses the button and follows PocketID's steps back to the page.
async function throughPasskey({ page, press, provider, origin, button }) {
  await press(page.locator(button));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: /^(found|approved|refused .*)$/ }).waitFor();
}

async function wantShown(page, code, label) {
  await page.locator("#status", { hasText: "found" }).waitFor();
  assertEqual(await page.locator("#code").textContent(), code, `${label}: the code shown`);
  assertEqual(await page.locator("#app").textContent(), "android-tv", `${label}: the app shown`);
  assertEqual(await page.locator("#name").textContent(), "Living Room TV", `${label}: the name shown`);
}

export default async function tvApproval({ config, page, passkeys, control, press }) {
  const { provider } = config.values;
  const origin = config.https;
  await registerPasskey(page, passkeys, control, press, provider);

  // A browser not signed in at the server.
  const first = await control("tv-start", { tv: "first" });
  assertEqual(first.approveAt, `${origin}/tv`, "where the TV says to approve");
  await page.goto(`${first.approveAt}?code=${encodeURIComponent(first.code)}`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  assertEqual(await page.locator("#code").textContent(), "", "a browser not signed in: the code shown");
  const beforeSignIn = await passkeys.assertions();
  await throughPasskey({ page, press, provider, origin, button: "#sign-in" });
  await wantShown(page, first.code, "after signing in from the TV's code");
  assertEqual(await control("tv-finish", { tv: "first" }), 202, "the TV's finish before Approve");
  if (config.form === "desktop") {
    await page.waitForTimeout(approveLater);
  }
  await press(page.locator("#approve"));
  const outcome = await Promise.race([
    page.locator("#status", { hasText: /^(approved|refused .*)$/ }).waitFor().then(() => "answered"),
    page.waitForURL((url) => url.href.startsWith(`${provider}/`)).then(() => "to the provider"),
  ]);
  assertEqual(outcome, "answered", "a browser that signed in from the TV's code, at Approve");
  assertEqual(await page.locator("#status").textContent(), "approved", "the page after Approve");
  assertEqual((await passkeys.assertions()) - beforeSignIn, 1, "a browser not signed in: passkey assertions from sign-in to Approve");
  assertEqual(await control("tv-finish", { tv: "first" }), 201, "the TV's finish once approved");
  assertEqual(await control("tv-is-signed-in", { tv: "first" }), 1, "TVs in the person's devices");

  // The same browser, already signed in: it shows the TV first, and Approve
  // goes to the provider for a proof.
  const second = await control("tv-start", { tv: "second" });
  await page.goto(`${second.approveAt}?code=${encodeURIComponent(second.code)}`);
  await wantShown(page, second.code, "already signed in");
  const beforeApproval = await passkeys.assertions();
  await throughPasskey({ page, press, provider, origin, button: "#approve" });
  assertEqual(await page.locator("#status").textContent(), "approved", "a browser already signed in: the page after the proof");
  assertEqual((await passkeys.assertions()) - beforeApproval, 1, "a browser already signed in: passkey assertions");
  assertEqual(await control("tv-finish", { tv: "second" }), 201, "a browser already signed in: the TV's finish once approved");
  assertEqual(await control("tv-is-signed-in", { tv: "second" }), 2, "TVs in the person's devices");
}
