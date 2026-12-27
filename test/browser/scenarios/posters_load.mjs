// A browser signed in on the web reads the films and shows lists and a film's
// details, and shows the film's poster in a grid of image elements, each loaded
// whole, with no credential needed. Without its page key, a list is refused.

import { assert, assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

export default async function postersLoad({ config, page, passkeys, control, press }) {
  const { provider, origin, grid } = config.values;
  await registerPasskey(page, passkeys, control, press, provider);

  await page.goto(`${origin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  const seen = await page.evaluate((count) => window.browse(count), grid);
  assertEqual(seen.films, 200, "the films list");
  assertEqual(seen.shows, 200, "the shows list");
  assertEqual(seen.details, 200, "the film's details");
  assertEqual(seen.withoutKey, 401, "the films list without the page key");
  const link = /^\/api\/stream\/v1\/pictures\/[0-9a-f-]{36}\/poster\/[A-Za-z0-9_-]{43}$/;
  assert(link.test(seen.filmPoster), `the film's poster link ${seen.filmPoster} is not a path naming the title, poster kind, and a digest`);
  assert(link.test(seen.showPoster), `the show's poster link ${seen.showPoster} is not a path naming the title, poster kind, and a digest`);
  assertEqual(seen.detailsPoster, seen.filmPoster, "the poster the film's details give");
  const failed = seen.widths.filter((width) => width !== 20).length;
  assertEqual(failed, 0, `posters of ${seen.widths.length} that did not load whole`);
}
