// Shared helpers for web sign-in browser scenarios.

export function assert(condition, message) {
  if (!condition) {
    throw new Error(message);
  }
}

export function assertEqual(actual, expected, label) {
  if (actual !== expected) {
    throw new Error(`${label}: got ${JSON.stringify(actual)}, want ${JSON.stringify(expected)}`);
  }
}

// registerPasskey signs the browser in to PocketID with a one-time login code
// and registers one passkey on the virtual authenticator. The PocketID session
// stays live for the rest of the pass.
export async function registerPasskey(page, passkeys, control, press, provider) {
  const code = await control("login-code");
  await page.goto(`${provider}/lc/${code}`);
  await page.waitForURL("**/signup/add-passkey");
  await press(page.getByRole("button", { name: "Add Passkey" }));
  await page.waitForURL("**/settings/account");
  const registered = await passkeys.credentials();
  assertEqual(registered.length, 1, "registered passkey count");
}

// completePocketIDSignIn drives PocketID's interaction pages (passkey step and,
// when shown, the consent screen) until the browser returns to returnOrigin.
export async function completePocketIDSignIn(page, press, provider, returnOrigin) {
  await page.waitForURL((url) => url.href.startsWith(`${provider}/`));
  let steps = 0;
  while (page.url().startsWith(`${provider}/`)) {
    steps += 1;
    if (steps > 6) {
      throw new Error(`PocketID interaction did not finish after ${steps} steps at ${page.url()}`);
    }
    const button = page.getByRole("button", { name: /^(Sign in|Authenticate|Verify|Continue)$/i }).first();
    // PocketID may auto-complete a passkey reauthentication and redirect without showing a button.
    const outcome = await Promise.race([
      page.waitForURL((url) => url.href.startsWith(`${returnOrigin}/`)).then(() => "returned"),
      button.waitFor({ state: "visible" }).then(() => "button"),
    ]);
    if (outcome === "returned") {
      break;
    }
    const previousText = await page.locator("body").innerText();
    await press(button);
    await page.waitForFunction(
      ({ providerPrefix, priorText }) => {
        if (!location.href.startsWith(providerPrefix)) {
          return true;
        }
        return document.body.innerText !== priorText;
      },
      { providerPrefix: `${provider}/`, priorText: previousText },
    );
  }
  await page.waitForURL((url) => url.href.startsWith(`${returnOrigin}/`));
}

// parseSetCookieHeader splits a raw Set-Cookie header into name, value and
// lower-cased attribute map so checks can inspect Domain= omission directly.
export function parseSetCookieHeader(header) {
  const parts = header.split(";").map((part) => part.trim()).filter(Boolean);
  const eq = parts[0].indexOf("=");
  const name = parts[0].slice(0, eq);
  const value = parts[0].slice(eq + 1);
  const attrs = {};
  for (const part of parts.slice(1)) {
    const idx = part.indexOf("=");
    if (idx === -1) {
      attrs[part.toLowerCase()] = true;
    } else {
      attrs[part.slice(0, idx).toLowerCase()] = part.slice(idx + 1);
    }
  }
  return { name, value, attrs };
}

// trackSignInResponses records Set-Cookie headers and navigation URLs for one
// sign-in cycle on baseOrigin.
export function trackSignInResponses(page, baseOrigin) {
  const records = [];
  const onResponse = async (response) => {
    const url = response.url();
    if (!url.startsWith(`${baseOrigin}/`)) {
      return;
    }
    const allHeaders = await response.headersArray();
    const setCookies = allHeaders
      .filter((entry) => entry.name.toLowerCase() === "set-cookie")
      .map((entry) => entry.value);
    const locationHeader = allHeaders.find((entry) => entry.name.toLowerCase() === "location")?.value || "";
    records.push({
      method: response.request().method(),
      url,
      status: response.status(),
      location: locationHeader,
      setCookies,
    });
  };
  page.on("response", onResponse);
  return {
    records,
    stop: () => page.off("response", onResponse),
  };
}

// assertWebCookies verifies Step 2 and Step 10 cookie placement and attributes
// over HTTPS (__Host-*) or plain-HTTP loopback.
export async function assertWebCookies({
  page,
  context,
  baseOrigin,
  records,
  secure,
  sessionName,
  pendingName,
}) {
  const startResponses = records.filter(
    (entry) => entry.method === "GET" && entry.url.startsWith(`${baseOrigin}/api/v1/sign-in/web?`),
  );
  assert(startResponses.length >= 1, "expected at least one GET /api/v1/sign-in/web response");
  const pendingSetHeaders = startResponses.flatMap((entry) =>
    entry.setCookies
      .map((raw) => ({ parsed: parseSetCookieHeader(raw), raw }))
      .filter((item) => item.parsed.name === pendingName),
  );
  assertEqual(pendingSetHeaders.length, 1, `number of Set-Cookie headers for ${pendingName} on start`);
  const pendingAttrs = pendingSetHeaders[0].parsed.attrs;
  assertEqual(Boolean(pendingAttrs.httponly), true, `${pendingName} HttpOnly`);
  assertEqual((pendingAttrs.samesite || "").toLowerCase(), "lax", `${pendingName} SameSite`);
  assertEqual(pendingAttrs.path, "/", `${pendingName} Path`);
  assertEqual(Boolean(pendingAttrs.secure), secure, `${pendingName} Secure`);
  assert(!("domain" in pendingAttrs), `pending Set-Cookie must omit Domain: ${pendingSetHeaders[0].raw}`);

  const returnResponses = records.filter((entry) => entry.url.startsWith(`${baseOrigin}/api/v1/sign-in/return`));
  assert(returnResponses.length >= 1, "expected at least one /api/v1/sign-in/return response");
  for (const entry of returnResponses) {
    assertEqual(entry.status, 302, "return response status");
    const setsSession = entry.setCookies.some((raw) => parseSetCookieHeader(raw).name === sessionName);
    assert(!setsSession, `return 302 must not set ${sessionName}: ${JSON.stringify(entry.setCookies)}`);
  }

  const finishResponses = records.filter(
    (entry) => entry.method === "POST" && entry.url === `${baseOrigin}/api/v1/sign-in/web`,
  );
  assertEqual(finishResponses.length, 1, "POST /api/v1/sign-in/web count");
  assertEqual(finishResponses[0].status, 201, "finishWebSignIn status");

  const sessionSetHeaders = records.flatMap((entry) =>
    entry.setCookies
      .map((raw) => ({ url: entry.url, method: entry.method, parsed: parseSetCookieHeader(raw), raw }))
      .filter((item) => item.parsed.name === sessionName),
  );
  assertEqual(sessionSetHeaders.length, 1, `number of Set-Cookie headers for ${sessionName}`);
  assertEqual(sessionSetHeaders[0].method, "POST", "session cookie set only on POST finish");
  assertEqual(sessionSetHeaders[0].url, `${baseOrigin}/api/v1/sign-in/web`, "session cookie set only on finish URL");
  assert(!("domain" in sessionSetHeaders[0].parsed.attrs), `session Set-Cookie must omit Domain: ${sessionSetHeaders[0].raw}`);

  const cookies = await context.cookies(baseOrigin);
  const sessionCookie = cookies.find((cookie) => cookie.name === sessionName);
  assert(sessionCookie, `context.cookies() is missing ${sessionName}`);
  assertEqual(sessionCookie.httpOnly, true, `${sessionName} httpOnly`);
  assertEqual(sessionCookie.sameSite, "Strict", `${sessionName} sameSite`);
  assertEqual(sessionCookie.path, "/", `${sessionName} path`);
  assertEqual(sessionCookie.secure, secure, `${sessionName} secure`);
  assert(!sessionCookie.domain.startsWith("."), `${sessionName} must be host-only, got domain ${sessionCookie.domain}`);

  const nowSeconds = Date.now() / 1000;
  const daysUntilExpiry = (sessionCookie.expires - nowSeconds) / 86400;
  assert(
    daysUntilExpiry > 29 && daysUntilExpiry < 31,
    `${sessionName} expiry should be about 30 days away, got ${daysUntilExpiry.toFixed(2)} days`,
  );

  const pendingCookie = cookies.find((cookie) => cookie.name === pendingName);
  assert(!pendingCookie, `pending cookie ${pendingName} must be gone after finish`);

  const docCookie = await page.evaluate(() => document.cookie);
  assert(!docCookie.includes(sessionName), `document.cookie must not expose ${sessionName}: ${docCookie}`);
  assert(!docCookie.includes(pendingName), `document.cookie must not expose ${pendingName}: ${docCookie}`);
}
