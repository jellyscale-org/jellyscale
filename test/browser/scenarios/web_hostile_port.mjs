// Hostile-port browser check: a hostile HTTPS service on another port of
// localhost plants its own pending cookie and sends the viewer through PocketID,
// and in a second variation overwrites the viewer's pending cookie mid-sign-in.

import {
  assert,
  assertEqual,
  completePocketIDSignIn,
  registerPasskey,
  trackSignInResponses,
} from "../lib/web_sign_in.mjs";

export default async function webHostilePort({ config, context, page, passkeys, control, press }) {
  const { provider, hostile } = config.values;

  await registerPasskey(page, passkeys, control, press, provider);

  // Variation 1: Hostile port starts webSignIn with forged headers from its own
  // machine, plants the pending cookie in the victim's browser, and sends the
  // browser to PocketID.
  const forged = await control("hostile-forge-start");
  const tracker = trackSignInResponses(page, config.https);

  await page.goto(`${hostile}/trap`);
  await completePocketIDSignIn(page, press, provider, config.https);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  tracker.stop();

  // The browser came back to the server's / with the hostile state and a code;
  // the test page ignored the foreign state and sent no finishWebSignIn POST.
  assertEqual(page.url(), `${config.https}/`, "URL after hostile return fragment cleared");
  const pageEvents = await page.evaluate(() => window.__pageEvents);
  assert(
    pageEvents.some((event) => event.type === "ignored-foreign-return"),
    `expected page to ignore foreign state, got events: ${JSON.stringify(pageEvents)}`,
  );
  const finishPosts = tracker.records.filter(
    (entry) => entry.method === "POST" && entry.url === `${config.https}/api/v1/sign-in/web`,
  );
  assertEqual(finishPosts.length, 0, "test page must not send finishWebSignIn for foreign state");

  const returnHit = tracker.records.find(
    (entry) => entry.method === "GET" && entry.url.startsWith(`${config.https}/api/v1/sign-in/return?`),
  );
  assert(returnHit, "expected /api/v1/sign-in/return redirect");
  assert(
    returnHit.location.startsWith(`${config.https}/#`) && returnHit.location.includes(`state=${forged.state}`),
    `expected return redirect carrying hostile state ${forged.state}, got ${returnHit.location}`,
  );

  // No session cookie exists in the browser, and me is not-signed-in.
  const allCookies = await context.cookies();
  assert(
    !allCookies.some((cookie) => cookie.name === "__Host-jellyscale"),
    "no __Host-jellyscale session cookie may exist after hostile flow",
  );
  const meCheck = await page.evaluate(async () => {
    const response = await fetch("/api/v1/me");
    return { status: response.status, body: await response.json() };
  });
  assertEqual(meCheck.status, 401, "victim page me status");
  assertEqual(meCheck.body.reason, "not-signed-in", "victim page me reason");

  // Give the hostile service every cookie from the browser plus its own page key.
  await control("hostile-replay", {
    cookies: allCookies.map((cookie) => ({ name: cookie.name, value: cookie.value })),
  });
  await control("assert-no-devices");

  // Variation 2: Viewer starts their own sign-in, then the hostile port
  // overwrites the pending cookie before the viewer finishes at PocketID.
  await page.goto(`${config.https}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await page.waitForURL((url) => url.href.startsWith(`${provider}/`));

  await control("hostile-forge-start");
  const attackerTab = await context.newPage();
  try {
    await attackerTab.goto(`${hostile}/overwrite`);
    await attackerTab.locator("#planted", { hasText: "planted" }).waitFor();
  } finally {
    await attackerTab.close();
  }

  await completePocketIDSignIn(page, press, provider, config.https);
  await page.getByText("This sign-in has ended. Go back to Octave and start again.").waitFor();

  const cookiesAfterOverwrite = await context.cookies();
  assert(
    !cookiesAfterOverwrite.some((cookie) => cookie.name === "__Host-jellyscale"),
    "no session cookie may exist after pending cookie overwrite",
  );
  await control("assert-no-devices");
}
