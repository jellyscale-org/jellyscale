// node check.mjs <browser>...: fails naming each browser that cannot start, with what
// the browser said (a missing library is named there) and the commands that put it right.
import { chromium, firefox } from "playwright-core";

const engines = { chromium, firefox };
const installNames = { chromium: "chromium-headless-shell", firefox: "firefox" };
const missing = [];
for (const name of process.argv.slice(2)) {
  const engine = engines[name];
  if (!engine) {
    missing.push(`${name}: not a browser this tier drives (${Object.keys(engines).join(", ")})`);
    continue;
  }
  try {
    await (await engine.launch()).close();
  } catch (error) {
    missing.push(
      `${name}: cannot start:\n${error.message}\n` +
        `If the browser is not installed: npx playwright-core install ${installNames[name]}\n` +
        `If the message names a missing library: npx playwright-core install-deps ${name} (needs apt and root)`,
    );
  }
}
if (missing.length > 0) {
  console.error(missing.join("\n"));
  process.exit(1);
}
