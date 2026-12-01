// node check.mjs <browser>...: fails naming each browser that cannot start,
// with the command that installs it.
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
    const reason = String(error.message).split("\n")[0];
    missing.push(`${name}: cannot start (${reason}); to install it run: npx playwright-core install ${installNames[name]}`);
  }
}
if (missing.length > 0) {
  console.error(missing.join("\n"));
  process.exit(1);
}
