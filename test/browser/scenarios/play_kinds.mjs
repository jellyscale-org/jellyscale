// A browser signed in on the web plays a WebM film through its link, told as
// WebM though its file is named as Matroska, and is offered a QuickTime film,
// told as QuickTime. Whether the browser plays the QuickTime film is reported to
// the Go test, which logs it.

import { assert, assertEqual, completePocketIDSignIn, registerPasskey } from "../lib/web_sign_in.mjs";

export default async function playKinds({ config, page, passkeys, control, press }) {
  const { provider, origin } = config.values;
  await registerPasskey(page, passkeys, control, press, provider);

  await page.goto(`${origin}/`);
  await page.locator("#status", { hasText: "signed-out" }).waitFor();
  await press(page.locator("#sign-in"));
  await completePocketIDSignIn(page, press, provider, origin);
  await page.locator("#status", { hasText: "signed-in" }).waitFor();

  const seen = await page.evaluate(() => window.playKinds());
  await control("seen", seen);
  const webm = seen.find((film) => film.name === "Web Tide");
  assert(webm !== undefined, "the WebM film was tried");
  assertEqual(webm.mimeType, "video/webm", "the WebM film's type");
  assert(webm.link.endsWith("/film.webm"), `the WebM film's link ${webm.link}`);
  assertEqual(webm.played, true, `the WebM film played (${webm.error})`);
  const quickTime = seen.find((film) => film.name === "Quick Tide");
  assert(quickTime !== undefined, "the QuickTime film was tried");
  assertEqual(quickTime.refused, undefined, "the QuickTime film's refusal");
  assertEqual(quickTime.mimeType, "video/quicktime", "the QuickTime film's type");
  assert(quickTime.link.endsWith("/film.mov"), `the QuickTime film's link ${quickTime.link}`);
}
