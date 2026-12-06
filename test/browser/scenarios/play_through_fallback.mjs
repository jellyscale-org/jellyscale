// A browser signed in on the web plays a converted film in hls.js through the
// change to an encode of the same codec, and seeks ahead and back across it. What
// it saw is reported to the Go test, which logs it.

import { assert, assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

export default async function playThroughFallback({ config, page, passkeys, control, press }) {
  const { provider, origin } = config.values;
  await registerPasskey(page, passkeys, control, press, provider);

  await page.goto(`${origin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  const seen = await page.evaluate(() => window.playFallback());
  await control("seen", seen);
  assertEqual(seen.delivery, "hls", "how the film is delivered");
  for (const step of seen.steps) {
    assert(step.frames > 0, `frames shown once ${step.what}: ${step.frames}`);
  }
  assert(seen.steps[2].frames > seen.steps[1].frames, "frames were shown after the seek back");
  assertEqual(seen.errors.filter((each) => each.fatal).length, 0, "the player's fatal errors");
}
