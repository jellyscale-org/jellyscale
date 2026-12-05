// TV approval browser check: a stand-in TV is approved through the test page
// at /tv, first from a browser that signs in on the way, then from one already
// signed in. Every trip to PocketID asks for the passkey once.

import { assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

// throughPasskey presses the button, follows PocketID's steps back to the page,
// and checks that the provider asked for the passkey once on the way.
async function throughPasskey({ page, passkeys, press, provider, origin, button, label }) {
  const before = await passkeys.assertions();
  await press(page.locator(button));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: /^(found|approved|refused .*)$/ }).waitFor();
  assertEqual((await passkeys.assertions()) - before, 1, `${label}: passkey assertions`);
}

async function wantShown(page, code, label) {
  await page.locator("#status", { hasText: "found" }).waitFor();
  assertEqual(await page.locator("#code").textContent(), code, `${label}: the code shown`);
  assertEqual(await page.locator("#app").textContent(), "android-tv", `${label}: the app shown`);
  assertEqual(await page.locator("#name").textContent(), "Living Room TV", `${label}: the name shown`);
}

async function approveTV({ page, passkeys, press, control, provider, origin, tv, label }) {
  await throughPasskey({ page, passkeys, press, provider, origin, button: "#approve", label: `${label}, the proof` });
  assertEqual(await page.locator("#status").textContent(), "approved", `${label}: the page after the proof`);
  assertEqual(await control("tv-finish", { tv }), 201, `${label}: the TV's finish once approved`);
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
  await throughPasskey({ page, passkeys, press, provider, origin, button: "#sign-in", label: "signing in to approve" });
  await wantShown(page, first.code, "after signing in");
  assertEqual(await control("tv-finish", { tv: "first" }), 202, "the TV's finish before approval");
  await approveTV({ page, passkeys, press, control, provider, origin, tv: "first", label: "a browser that signed in on the way" });
  assertEqual(await control("tv-is-signed-in", { tv: "first" }), 1, "TVs in the person's devices");

  // The same browser, already signed in.
  const second = await control("tv-start", { tv: "second" });
  await page.goto(`${second.approveAt}?code=${encodeURIComponent(second.code)}`);
  await wantShown(page, second.code, "already signed in");
  await approveTV({ page, passkeys, press, control, provider, origin, tv: "second", label: "a browser already signed in" });
  assertEqual(await control("tv-is-signed-in", { tv: "second" }), 2, "TVs in the person's devices");
}
