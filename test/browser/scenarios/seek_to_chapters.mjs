// A browser signed in on the web seeks each film to a chapter's start and sees
// the chapter before just ahead of it and the chapter itself just past it.

import { assert, assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

export default async function seekToChapters({ config, page, passkeys, control, press }) {
  const { provider, origin, countsFromZero } = config.values;
  await registerPasskey(page, passkeys, control, press, provider);

  await page.goto(`${origin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  const seen = await page.evaluate((fromZero) => window.seekChapters(fromZero), countsFromZero);
  await control("seen", seen);
  assertEqual(seen.length, 3, "films tried");
  assertEqual(seen.filter((film) => film.fileStartMs > 1900).length, 2, "films whose clock starts at 2 s");
  for (const film of seen) {
    const opensAt = countsFromZero ? 0 : film.fileStartMs / 1000;
    assert(Math.abs(film.openedAt - opensAt) < 0.05, `${film.name} opens at ${film.openedAt} s, not ${opensAt} s`);
    assertEqual(film.before, "red", `${film.name}: just before the chapter's start`);
    assertEqual(film.after, "blue", `${film.name}: just after the chapter's start`);
  }
}
