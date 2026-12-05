// A browser signed in on the web seeks each film to a chapter's start and sees
// the chapter before just ahead of it and the chapter itself just past it. A film
// the browser is to be refused is refused as one the device can't play.

import { assert, assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

export default async function seekToChapters({ config, page, passkeys, control, press }) {
  const { provider, origin, countsFromZero, refused } = config.values;
  await registerPasskey(page, passkeys, control, press, provider);

  await page.goto(`${origin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  const seen = await page.evaluate((fromZero) => window.seekChapters(fromZero), countsFromZero);
  await control("seen", seen);
  assertEqual(seen.length, 3, "films tried");
  const turnedAway = seen.filter((film) => film.refused);
  assertEqual(turnedAway.map((film) => `${film.name}: ${film.refused}`).join(), refused.map((name) => `${name}: device-cannot-play`).join(), "films refused");
  const played = seen.filter((film) => !film.refused);
  assertEqual(played.filter((film) => film.fileStartMs > 1900).length, 2 - refused.length, "films played whose clock starts at 2 s");
  for (const film of played) {
    const opensAt = countsFromZero ? 0 : film.fileStartMs / 1000;
    assert(Math.abs(film.openedAt - opensAt) < 0.05, `${film.name} opens at ${film.openedAt} s, not ${opensAt} s`);
    assertEqual(film.before, "red", `${film.name}: just before the chapter's start`);
    assertEqual(film.after, "blue", `${film.name}: just after the chapter's start`);
  }
}
