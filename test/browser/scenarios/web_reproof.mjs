// Re-proof browser check: with PocketID's session still live, every way a web
// sign-in ends makes the next web sign-in ask for the passkey again.

import {
  assertEqual,
  completePocketIDSignIn,
  registerPasskey,
} from "../lib/web_sign_in.mjs";

async function signInExpectingPasskey({ page, passkeys, press, provider, httpsOrigin, label }) {
  await page.goto(`${httpsOrigin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const before = await passkeys.assertions();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, httpsOrigin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
  const after = await passkeys.assertions();
  assertEqual(after - before, 1, `${label}: passkey assertions`);
}

export default async function webReproof({ config, page, passkeys, control, press }) {
  const { provider } = config.values;

  await registerPasskey(page, passkeys, control, press, provider);

  // First sign-in itself must ask for the passkey once.
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "first web sign-in",
  });

  // 1. Signed out in the page.
  await press(page.locator("#sign-out"));
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "after sign-out in page",
  });

  // 2. Signed out from a native credential's device list.
  await control("sign-out-from-phone");
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "after sign-out from phone device list",
  });

  // 3. Ended after 14 days unused (stored time moved).
  await control("expire-idle");
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "after 14 days unused",
  });

  // 4. Ended at 30-day limit (stored time moved).
  await control("expire-max");
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "after 30 days max",
  });

  // 5. Account turned off and on by operator command.
  await control("account-off-and-on");
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "after account off and on",
  });

  // 6. Viewer disabled and enabled at PocketID (periodic check ends web sign-in).
  await control("disable-at-provider-and-wait");
  await signInExpectingPasskey({
    page,
    passkeys,
    press,
    provider,
    httpsOrigin: config.https,
    label: "after disabled and re-enabled at PocketID",
  });
}
