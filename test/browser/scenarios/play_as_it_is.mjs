// A browser signed in on the web plays a film as it is in its own video element,
// seeks, and finds its link refused once the playback ends. The time from Play
// to the first picture is reported to the Go test, which logs it.

import { assert, assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

export default async function playAsItIs({ config, page, passkeys, control, press }) {
  const { provider, origin } = config.values;
  await registerPasskey(page, passkeys, control, press, provider);

  await page.goto(`${origin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  const seen = await page.evaluate(() => window.play());
  await control("first-picture", seen.tookMs);
  assertEqual(seen.delivery, "file", "how the film is delivered");
  assertEqual(seen.how, "as-it-is", "how the film is sent");
  assert(Math.abs(seen.afterSeek - 4) < 0.5, `after a seek to 4 s the film is at ${seen.afterSeek} s`);
  assertEqual(seen.ended, 204, "endPlayback");
  assertEqual(seen.refused, 410, "the link once the playback ended");
}
