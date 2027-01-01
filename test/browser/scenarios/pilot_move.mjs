// The pilot's hls.js player plays a film on separate picture and sound, is moved to one combined stream while it
// plays, and plays on past what it had buffered before the move.

import { assert, assertEqual } from "../lib/web_sign_in.mjs";

export default async function pilotMove({ config, page, control }) {
  await page.goto(`${config.values.origin}/`);
  await page.waitForFunction(() => document.querySelector("video").currentTime > 1);
  await control("move");
  // The old streams stop at 6 s: only the combined one reaches 9.
  await page.waitForFunction(() => document.querySelector("video").currentTime > 9);
  const seen = await page.evaluate(() => ({ ...window.seen, paused: document.querySelector("video").paused }));
  assertEqual(seen.moves, 1, "the moves the player followed");
  assertEqual(seen.paused, false, "the player is paused");
  assert(seen.errors.length === 0, `the player's errors: ${seen.errors}`);
}
