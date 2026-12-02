import { chromium, firefox } from "playwright-core";
import { controlChannel } from "./control.mjs";
import { attachPasskeys } from "./passkeys.mjs";
import { recordBrowser, saveFailure } from "./record.mjs";

const engines = { chromium, firefox };

// The phone's screen. Playwright's Firefox has no mobile emulation (isMobile is
// refused), so there a phone is this viewport and touch, and nothing else.
const phone = { viewport: { width: 390, height: 844 }, hasTouch: true, deviceScaleFactor: 3 };
const desktop = { viewport: { width: 1280, height: 800 } };

function contextOptions(config) {
  if (config.form === "phone") {
    return { ...phone, isMobile: config.browser === "chromium" };
  }
  return desktop;
}

// runPass runs one scenario in one browser at one screen size, with the
// addresses and control channel the Go test gave it. A failure leaves the
// browser's screenshots, console and network record in config.artifacts and
// is rethrown, so the process exits non-zero.
export async function runPass(config, scenario) {
  const engine = engines[config.browser];
  if (!engine) {
    throw new Error(`no browser named ${config.browser}; the tier drives ${Object.keys(engines).join(" and ")}`);
  }
  const browser = await engine.launch();
  // The test proxy's certificate is generated for the run, so the browser is told to trust it.
  const context = await browser.newContext({ ...contextOptions(config), ignoreHTTPSErrors: true });
  const lines = recordBrowser(context);
  try {
    const page = await context.newPage();
    const passkeys = await attachPasskeys(context, page, config.browser);
    const touch = config.form === "phone";
    await scenario({
      config,
      context,
      page,
      passkeys,
      control: controlChannel(config.control),
      // A person on a phone taps; on a computer they click.
      press: (locator) => (touch ? locator.tap() : locator.click()),
    });
  } catch (error) {
    await saveFailure(config.artifacts, context, lines, error);
    throw error;
  } finally {
    await browser.close();
  }
}
