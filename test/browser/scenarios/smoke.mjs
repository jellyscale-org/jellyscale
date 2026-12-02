// A browser opens the stand-in page at the server's address, registers a passkey at
// the provider and signs in with it. See internal/testenv/browsertest/smoke_browser_test.go.

const notSignedIn = /401.*not-signed-in/;

export default async function smoke({ config, context, page, passkeys, control, press }) {
  const { provider } = config.values;

  // The page and the server's answer reach the browser over HTTPS behind the
  // proxy, and over plain HTTP on localhost.
  for (const base of [config.https, config.http]) {
    await page.goto(`${base}/`);
    await page.locator("#me", { hasText: notSignedIn }).waitFor();
    const secure = await page.evaluate(() => isSecureContext);
    if (!secure) {
      throw new Error(`${base} is not a secure context, so the page could not use a passkey`);
    }
  }

  // The pass has the screen it was asked for: a computer's, or a phone's with touch.
  // Playwright's Firefox reports no touch points, so touch is told by the touch events and the coarse pointer.
  const screen = await page.evaluate(() => ({ width: innerWidth, touch: "ontouchstart" in window && matchMedia("(pointer: coarse)").matches }));
  const wanted = config.form === "phone" ? { width: 390, touch: true } : { width: 1280, touch: false };
  if (screen.width !== wanted.width || screen.touch !== wanted.touch) {
    throw new Error(`the ${config.form} pass has a screen ${screen.width} wide, with touch: ${screen.touch}`);
  }

  // Register a passkey at the provider, with a login code made for this step.
  const code = await control("login-code");
  await page.goto(`${provider}/lc/${code}`);
  await page.waitForURL("**/signup/add-passkey");
  await press(page.getByRole("button", { name: "Add Passkey" }));
  await page.waitForURL("**/settings/account");
  const registered = await passkeys.credentials();
  if (registered.length !== 1) {
    throw new Error(`the provider registered ${registered.length} passkeys, expected 1`);
  }

  // The provider's session is gone, so it must ask for the passkey, once.
  await context.clearCookies();
  const beforeSignIn = await passkeys.assertions();
  await signIn(page, press, config, { providerSession: false });
  await page.locator("#returned", { hasText: "returned with a code" }).waitFor();
  const afterSignIn = await passkeys.assertions();
  if (afterSignIn - beforeSignIn !== 1) {
    throw new Error(`the provider asked for the passkey ${afterSignIn - beforeSignIn} times, expected once`);
  }

  // The provider's session is live, so it must not ask again.
  await signIn(page, press, config, { providerSession: true });
  await page.locator("#returned", { hasText: "returned with a code" }).waitFor();
  const afterSecond = await passkeys.assertions();
  if (afterSecond !== afterSignIn) {
    throw new Error(`the provider asked for the passkey again with a live session: ${afterSecond - afterSignIn} times`);
  }

  // The server's state changes between two steps of the browser.
  await control("stop-server");
  await page.goto(`${config.https}/`);
  await page.locator("#me", { hasText: /^502 / }).waitFor();
  await control("start-server");
  await page.goto(`${config.https}/`);
  await page.locator("#me", { hasText: notSignedIn }).waitFor();
}

// signIn goes from the stand-in page to the provider and ends on the stand-in page with
// the provider's answer. With no live session at the provider, its first page asks for the
// passkey and its second asks to allow the sign-in. With one, and the sign-in allowed
// before, the provider answers at once.
async function signIn(page, press, config, { providerSession }) {
  await page.goto(`${config.https}/`);
  await press(page.locator("#sign-in"));
  if (!providerSession) {
    await page.waitForURL(`${config.values.provider}/interaction?**`);
    await press(page.getByRole("button", { name: "Sign in" }));
    await page.getByText("wants to access the following information").waitFor();
    await press(page.getByRole("button", { name: "Sign in" }));
  }
  await page.waitForURL(`${config.https}/return?**`);
}
