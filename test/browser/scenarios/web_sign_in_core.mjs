// Web sign-in browser check: sign-in and return to /watch?x=1, cookie placement
// and attributes over HTTPS and plain-HTTP loopback, both halves and cross-origin
// failures, and the 1,024-byte return with a 128-character state.

import {
  assert,
  assertEqual,
  assertWebCookies,
  completePocketIDSignIn,
  registerPasskey,
  trackSignInResponses,
} from "../lib/web_sign_in.mjs";

export default async function webSignInCore({ config, context, page, passkeys, control, press }) {
  const { provider, plainHttp, otherPortHttps, otherHostHttp, longestReturn } = config.values;

  // Verify screen size and touch mode (Step 7 runs the whole scenario at 390x844 with touch).
  await page.goto(`${config.https}/watch?x=1`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const screen = await page.evaluate(() => ({
    width: innerWidth,
    touch: "ontouchstart" in window && matchMedia("(pointer: coarse)").matches,
  }));
  const wantedScreen = config.form === "phone" ? { width: 390, touch: true } : { width: 1280, touch: false };
  assertEqual(screen.width, wantedScreen.width, `${config.form} viewport width`);
  assertEqual(screen.touch, wantedScreen.touch, `${config.form} touch capability`);

  // Register passkey once; keep PocketID session live for the pass.
  await registerPasskey(page, passkeys, control, press, provider);

  // Step 1 & 2: Sign in from /watch?x=1 over HTTPS behind the proxy.
  await page.goto(`${config.https}/watch?x=1`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();

  const tracker = trackSignInResponses(page, config.https);
  const visitedUrls = [];
  const onFrameNav = (frame) => {
    if (frame === page.mainFrame()) {
      visitedUrls.push(frame.url());
    }
  };
  page.on("framenavigated", onFrameNav);

  const assertionsBeforeFirst = await passkeys.assertions();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, config.https);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
  page.off("framenavigated", onFrameNav);
  tracker.stop();

  const assertionsAfterFirst = await passkeys.assertions();
  assertEqual(assertionsAfterFirst - assertionsBeforeFirst, 1, "first sign-in passkey assertions");

  // Confirm navigation order: /api/v1/sign-in/web -> PocketID -> /watch?x=1.
  const startHit = tracker.records.findIndex(
    (entry) => entry.method === "GET" && entry.url.startsWith(`${config.https}/api/v1/sign-in/web?`),
  );
  const returnHit = tracker.records.findIndex(
    (entry) => entry.method === "GET" && entry.url.startsWith(`${config.https}/api/v1/sign-in/return?`),
  );
  assert(startHit !== -1, "expected navigation to /api/v1/sign-in/web");
  assert(returnHit > startHit, "expected /api/v1/sign-in/return after /api/v1/sign-in/web");
  assert(visitedUrls.some((url) => url.startsWith(`${provider}/`)), "expected browser to visit PocketID");
  assertEqual(page.url(), `${config.https}/watch?x=1`, "final URL after sign-in");

  // Confirm fragment was removed by history.replaceState before finishWebSignIn was sent.
  const pageEvents = await page.evaluate(() => window.__pageEvents);
  const clearedIndex = pageEvents.findIndex((event) => event.type === "fragment-cleared");
  const finishIndex = pageEvents.findIndex((event) => event.type === "finish-start");
  assert(clearedIndex !== -1, "expected fragment-cleared event");
  assert(finishIndex > clearedIndex, "fragment must be cleared before finishWebSignIn");
  assertEqual(pageEvents[clearedIndex].hadCode, true, "return fragment carried code");
  assertEqual(pageEvents[clearedIndex].hadState, true, "return fragment carried state");
  assertEqual(pageEvents[clearedIndex].hashAfterReplace, "", "hash empty right after replaceState");
  assertEqual(pageEvents[finishIndex].hashAtFinish, "", "hash empty when finishWebSignIn ran");

  // Confirm PocketID issued a refresh token under prompt=login + max_age=0.
  const refreshTokenCount = await control("refresh-tokens");
  assert(refreshTokenCount >= 1, `expected PocketID to issue a refresh token, got ${refreshTokenCount}`);

  // Step 2: Cookie placement, attributes, pending cookie cleared, document.cookie empty.
  await assertWebCookies({
    page,
    context,
    baseOrigin: config.https,
    records: tracker.records,
    secure: true,
    sessionName: "__Host-jellyscale",
    pendingName: "__Host-jellyscale_sign_in",
  });

  // Step 3: Both halves required; cross-origin requests fail.
  const bothHalves = await page.evaluate(async () => {
    const key = localStorage.getItem("pageKey");
    const run = async (init) => {
      const response = await fetch("/api/v1/me", init);
      const body = await response.json();
      return { status: response.status, reason: body.reason || null };
    };
    return {
      ok: await run({ headers: { "Jellyscale-Page-Key": key } }),
      noKey: await run({}),
      noCookie: await run({ credentials: "omit", headers: { "Jellyscale-Page-Key": key } }),
      wrongKey: await run({ headers: { "Jellyscale-Page-Key": "A".repeat(43) } }),
    };
  });
  assertEqual(bothHalves.ok.status, 200, "me with both halves");
  assertEqual(bothHalves.noKey.status, 401, "me with cookie only");
  assertEqual(bothHalves.noKey.reason, "not-signed-in", "me with cookie only reason");
  assertEqual(bothHalves.noCookie.status, 401, "me with page key only");
  assertEqual(bothHalves.noCookie.reason, "not-signed-in", "me with page key only reason");
  assertEqual(bothHalves.wrongKey.status, 401, "me with wrong page key");
  assertEqual(bothHalves.wrongKey.reason, "not-signed-in", "me with wrong page key reason");

  const validKey = await page.evaluate(() => localStorage.getItem("pageKey"));
  for (const foreignOrigin of [otherPortHttps, otherHostHttp]) {
    const foreignPage = await context.newPage();
    try {
      await foreignPage.goto(`${foreignOrigin}/`);
      await foreignPage.locator("#ready").waitFor();

      // Simple cross-origin request with credentials: browser blocks JS reading; server response is checked via Front.
      const beforeSimple = (await control("observed-responses")).length;
      const simpleBlocked = await foreignPage.evaluate(async (target) => {
        try {
          await fetch(`${target}/api/v1/me`, { credentials: "include" });
          return false;
        } catch {
          return true;
        }
      }, config.https);
      assert(simpleBlocked, `simple cross-origin fetch from ${foreignOrigin} should be blocked by CORS`);
      const afterSimple = (await control("observed-responses")).slice(beforeSimple);
      const simpleHit = afterSimple.find((entry) => entry.method === "GET" && entry.path === "/api/v1/me");
      assert(simpleHit, `expected server to receive GET /api/v1/me from ${foreignOrigin}, got ${JSON.stringify(afterSimple)}`);
      assertEqual(simpleHit.origin, foreignOrigin, `${foreignOrigin} simple fetch Origin header`);
      assertEqual(simpleHit.hasAccessControl, false, `${foreignOrigin} simple fetch must carry no Access-Control-* header`);
      const simpleBody = JSON.parse(simpleHit.body);
      if (foreignOrigin === otherPortHttps) {
        // Another port on localhost receives the session cookie, so the server answers 403 wrong-origin.
        assertEqual(simpleHit.status, 403, `${foreignOrigin} simple fetch status`);
        assertEqual(simpleBody.reason, "wrong-origin", `${foreignOrigin} simple fetch reason`);
      } else {
        // Another host receives no cookie on GET /api/v1/me, and a simple POST to finishWebSignIn answers 403 wrong-origin.
        assert(simpleHit.status === 401 || simpleHit.status === 403, `${foreignOrigin} simple fetch status ${simpleHit.status}`);
        const beforeFinishOrigin = (await control("observed-responses")).length;
        const finishOriginBlocked = await foreignPage.evaluate(async (target) => {
          try {
            await fetch(`${target}/api/v1/sign-in/web`, { method: "POST", body: "{}" });
            return false;
          } catch {
            return true;
          }
        }, config.https);
        assert(finishOriginBlocked, `cross-origin POST from ${foreignOrigin} should be blocked by CORS`);
        const afterFinishOrigin = (await control("observed-responses")).slice(beforeFinishOrigin);
        const finishHit = afterFinishOrigin.find((entry) => entry.method === "POST" && entry.path === "/api/v1/sign-in/web");
        assert(finishHit, `expected server to receive POST /api/v1/sign-in/web from ${foreignOrigin}`);
        assertEqual(finishHit.status, 403, `${foreignOrigin} finishWebSignIn status`);
        assertEqual(JSON.parse(finishHit.body).reason, "wrong-origin", `${foreignOrigin} finishWebSignIn reason`);
        assertEqual(finishHit.hasAccessControl, false, `${foreignOrigin} finishWebSignIn must carry no Access-Control-*`);
      }

      // Request carrying Jellyscale-Page-Key triggers an OPTIONS preflight that must fail with no Access-Control-* headers.
      const beforePreflight = (await control("observed-responses")).length;
      const preflightBlocked = await foreignPage.evaluate(
        async ({ target, key }) => {
          try {
            await fetch(`${target}/api/v1/me`, {
              credentials: "include",
              headers: { "Jellyscale-Page-Key": key },
            });
            return false;
          } catch {
            return true;
          }
        },
        { target: config.https, key: validKey },
      );
      assert(preflightBlocked, `preflighted fetch from ${foreignOrigin} must fail`);
      const afterPreflight = (await control("observed-responses")).slice(beforePreflight);
      const optionsHit = afterPreflight.find((entry) => entry.method === "OPTIONS" && entry.path === "/api/v1/me");
      assert(optionsHit, `expected OPTIONS preflight from ${foreignOrigin}, got ${JSON.stringify(afterPreflight)}`);
      assert(optionsHit.status >= 400, `OPTIONS preflight from ${foreignOrigin} status ${optionsHit.status}`);
      assertEqual(optionsHit.hasAccessControl, false, `OPTIONS preflight from ${foreignOrigin} must carry no Access-Control-*`);
      assert(
        !afterPreflight.some((entry) => entry.method === "GET" && entry.path === "/api/v1/me"),
        `failed preflight from ${foreignOrigin} must stop the browser from sending GET /api/v1/me`,
      );
    } finally {
      await foreignPage.close();
    }
  }

  // Step 6: The longest return (/ + 1,023 '&') with a 128-character state.
  await page.goto(`${config.https}${longestReturn}`);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
  await press(page.locator("#sign-in-long-state"));
  await page.waitForURL((url) => url.href.startsWith(`${provider}/`));

  // While on PocketID, confirm the browser kept the pending cookie (not dropped over 4,096 bytes).
  const pendingDuringLong = (await context.cookies(config.https)).find(
    (cookie) => cookie.name === "__Host-jellyscale_sign_in",
  );
  assert(pendingDuringLong, "browser dropped the worst-case __Host-jellyscale_sign_in cookie");
  const pairBytes = pendingDuringLong.name.length + 1 + pendingDuringLong.value.length;
  assert(pairBytes <= 4000, `worst-case pending cookie is ${pairBytes} bytes, want <= 4000`);

  await completePocketIDSignIn(page, press, provider, config.https);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
  assertEqual(page.url(), `${config.https}${longestReturn}`, "final URL after worst-case return sign-in");

  // Step 10: Plain-HTTP loopback cookie names (jellyscale / jellyscale_web_sign_in).
  // Reuse page so Chromium's page-bound virtual authenticator handles PocketID's passkey step.
  await page.goto(`${plainHttp}/watch?x=1`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  const plainTracker = trackSignInResponses(page, plainHttp);
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, plainHttp);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();
  plainTracker.stop();

  assertEqual(page.url(), `${plainHttp}/watch?x=1`, "plain-HTTP final URL");
  await assertWebCookies({
    page,
    context,
    baseOrigin: plainHttp,
    records: plainTracker.records,
    secure: false,
    sessionName: "jellyscale",
    pendingName: "jellyscale_web_sign_in",
  });
}
