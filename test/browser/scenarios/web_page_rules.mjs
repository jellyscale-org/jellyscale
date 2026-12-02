// Web page rules browser check: hedged end-by-time words, forged query reason
// ignored, valid query reasons shown, multi-tab coordination, and back
// navigation re-checking me.

import {
  assert,
  assertEqual,
  completePocketIDSignIn,
  registerPasskey,
} from "../lib/web_sign_in.mjs";

async function signInAt(page, press, provider, httpsOrigin, path = "/") {
  await page.goto(`${httpsOrigin}${path}`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, httpsOrigin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
}

export default async function webPageRules({ config, context, page, passkeys, control, press }) {
  const { provider } = config.values;
  const hedgedPattern = /most likely ended after 14 days unused or at its 30-day limit/i;
  const genericPattern = /You are not signed in/i;

  await registerPasskey(page, passkeys, control, press, provider);

  // Step 8a: 15 days unused -> hedged end-by-time words.
  await signInAt(page, press, provider, config.https);
  await page.evaluate(() => {
    const fifteenDaysAgo = new Date(Date.now() - 15 * 24 * 60 * 60 * 1000).toISOString();
    localStorage.setItem("lastAcceptedAt", fifteenDaysAgo);
  });
  await control("expire-idle");
  await press(page.locator("#check-me"));
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const idleMessage = await page.locator("#message").innerText();
  assert(hedgedPattern.test(idleMessage), `expected hedged end-by-time message for 15 days idle, got: ${idleMessage}`);

  // Step 8b: 31 days since signedInAt -> hedged end-by-time words.
  await signInAt(page, press, provider, config.https);
  await page.evaluate(() => {
    const thirtyOneDaysAgo = new Date(Date.now() - 31 * 24 * 60 * 60 * 1000).toISOString();
    localStorage.setItem("signedInAt", thirtyOneDaysAgo);
  });
  await control("expire-max");
  await press(page.locator("#check-me"));
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const maxMessage = await page.locator("#message").innerText();
  assert(hedgedPattern.test(maxMessage), `expected hedged end-by-time message for 31 days max, got: ${maxMessage}`);

  // Step 8c: Both times inside limits -> generic words.
  await signInAt(page, press, provider, config.https);
  await control("operator-sign-out-all");
  await press(page.locator("#check-me"));
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const insideLimitsMessage = await page.locator("#message").innerText();
  assert(genericPattern.test(insideLimitsMessage), `expected generic words inside limits, got: ${insideLimitsMessage}`);
  assert(!hedgedPattern.test(insideLimitsMessage), `must not show hedged words inside limits: ${insideLimitsMessage}`);

  // Step 8d: Storage emptied -> generic words.
  await signInAt(page, press, provider, config.https);
  await page.evaluate(() => localStorage.clear());
  await press(page.locator("#check-me"));
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const emptyStorageMessage = await page.locator("#message").innerText();
  assert(genericPattern.test(emptyStorageMessage), `expected generic words with empty storage, got: ${emptyStorageMessage}`);
  assert(!hedgedPattern.test(emptyStorageMessage), `must not show hedged words with empty storage: ${emptyStorageMessage}`);

  // Step 8e: Forged query reason shows nothing and starts no sign-in; valid query reasons show their own words.
  await page.goto(`${config.https}/?reason=account-off&action=ask-operator`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  assertEqual(page.url(), `${config.https}/?reason=account-off&action=ask-operator`, "forged reason started no navigation");
  assertEqual((await page.locator("#message").innerText()).trim(), "", "forged account-off reason must show nothing");

  await page.goto(`${config.https}/?reason=wrong-origin&action=ask-operator`);
  await page.locator("#status", { hasText: "query-refusal" }).waitFor();
  assert(
    /Wrong origin \(ask-operator\)/i.test(await page.locator("#message").innerText()),
    "wrong-origin query reason must show its own words",
  );

  await page.goto(`${config.https}/?reason=invalid-request&action=update-app`);
  await page.locator("#status", { hasText: "query-refusal" }).waitFor();
  assert(
    /Invalid sign-in request \(update-app\)/i.test(await page.locator("#message").innerText()),
    "invalid-request query reason must show its own words",
  );

  // Step 9a: Two tabs — an old key's refusal in Tab 2 never removes the newer key Tab 1 stored.
  await signInAt(page, press, provider, config.https);
  const oldKey = await page.evaluate(() => localStorage.getItem("pageKey"));
  const tab2 = await context.newPage();
  try {
    await tab2.goto(`${config.https}/`);
    await tab2.locator("#status", { hasText: "signed-in" }).waitFor();
    await control("operator-sign-out-all");

    // Hold Tab 2's real 401 answer from /api/v1/me until Tab 1 (page) finishes signing in.
    let releaseTab2;
    const tab2Held = new Promise((resolve) => {
      releaseTab2 = resolve;
    });
    let tab2Arrived;
    const waitTab2Arrived = new Promise((resolve) => {
      tab2Arrived = resolve;
    });
    let heldOnce = false;
    await tab2.route(`${config.https}/api/v1/me`, async (route) => {
      if (!heldOnce) {
        heldOnce = true;
        // Chromium's CDP omits Sec-Fetch-Site from route.request().headers(); restore the same-origin header.
        const response = await route.fetch({
          headers: { ...route.request().headers(), "sec-fetch-site": "same-origin" },
        });
        tab2Arrived();
        await tab2Held;
        await route.fulfill({ response });
        return;
      }
      await route.continue();
    });

    await press(tab2.locator("#check-me"));
    await waitTab2Arrived;

    // Tab 1 (page, which holds the virtual authenticator) signs in and stores a new pageKey.
    await signInAt(page, press, provider, config.https);
    const newKey = await page.evaluate(() => localStorage.getItem("pageKey"));
    assert(newKey && newKey !== oldKey, "Tab 1 should have stored a new pageKey");

    releaseTab2();
    await tab2.locator("#status", { hasText: "signed-in" }).waitFor();
    await tab2.unroute(`${config.https}/api/v1/me`);

    const keyAfterTab2Refusal = await tab2.evaluate(() => localStorage.getItem("pageKey"));
    assertEqual(keyAfterTab2Refusal, newKey, "Tab 2 refusal must keep Tab 1's newer key");
    const eventsAfterRefusal = await tab2.evaluate(() => window.__pageEvents);
    assert(
      eventsAfterRefusal.some((event) => event.type === "kept-newer-key"),
      "Tab 2 should have detected and kept the newer key before retrying me",
    );

    // Step 9b: A tab that needs to sign in while another tab's mark is under 10 minutes old waits for the key to change.
    await press(page.locator("#sign-out"));
    await page.locator("#status", { hasText: "signed-out" }).waitFor();
    await tab2.goto(`${config.https}/`);
    await tab2.locator("#status", { hasText: "signed-out" }).waitFor();

    // Tab 1 starts signing in (writing its signing-in mark and navigating to PocketID).
    await press(page.locator("#sign-in"));
    await page.waitForURL((url) => url.href.startsWith(`${provider}/`));

    // While Tab 1's mark is fresh, Tab 2 asks to sign in and must wait instead of navigating.
    await press(tab2.locator("#sign-in"));
    await tab2.locator("#status", { hasText: "waiting-other-tab" }).waitFor();
    assertEqual(tab2.url(), `${config.https}/`, "Tab 2 must wait instead of navigating while Tab 1's mark is fresh");
    assert(await tab2.locator("#sign-in-here").isVisible(), "Tab 2 should offer to sign in from this tab instead");

    // Tab 1 finishes signing in at PocketID, writing the new pageKey to localStorage.
    await completePocketIDSignIn(page, press, provider, config.https);
    await page.locator("#status", { hasText: "signed-in" }).waitFor();

    // Tab 2 observes the storage event and signs itself in without starting another flow.
    await tab2.locator("#status", { hasText: "signed-in" }).waitFor();
    const tab2Events = await tab2.evaluate(() => window.__pageEvents);
    assert(
      tab2Events.some((event) => event.type === "saw-other-tab-key"),
      "Tab 2 must wake up on storage event when Tab 1 stores the new key",
    );
  } finally {
    await tab2.close();
  }

  // Step 9c: After signing out, pressing Back to a previously signed-in page calls me and shows nothing of the person.
  await page.goto(`${config.https}/watch?x=1`);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
  assert((await page.locator("#viewer").innerText()).includes("Signed in"), "watch page should show viewer while signed in");

  await press(page.locator("#go-account"));
  await page.waitForURL(`${config.https}/account`);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  await press(page.locator("#sign-out"));
  await page.locator("#status", { hasText: "signed-out" }).waitFor();

  let meCallsAfterBack = 0;
  const countMe = (request) => {
    if (request.url() === `${config.https}/api/v1/me`) {
      meCallsAfterBack += 1;
    }
  };
  page.on("request", countMe);
  await page.goBack();
  await page.waitForURL(`${config.https}/watch?x=1`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  page.off("request", countMe);

  const viewerTextAfterBack = (await page.locator("#viewer").innerText()).trim();
  assertEqual(viewerTextAfterBack, "", "viewer text must be empty after signing out and pressing Back");
  assert(meCallsAfterBack >= 1, `expected /api/v1/me to be called after Back button, got ${meCallsAfterBack}`);
}
