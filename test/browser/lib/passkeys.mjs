// A passkey with no person at the browser. Chromium has a virtual authenticator
// of its own, reached over the DevTools protocol; Playwright's Firefox has none,
// so there Playwright's own credentials answer the page's WebAuthn calls.

// attachPasskeys installs the authenticator for the page and returns what a
// scenario asks of it: the credentials it holds, and how many assertions it has
// signed, which is how a scenario tells that the provider asked for the passkey.
export async function attachPasskeys(context, page, browserName) {
  if (browserName === "chromium") {
    return attachVirtualAuthenticator(context, page);
  }
  return attachPlaywrightCredentials(context);
}

async function attachVirtualAuthenticator(context, page) {
  const session = await context.newCDPSession(page);
  await session.send("WebAuthn.enable", { enableUI: false });
  const { authenticatorId } = await session.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2",
      ctap2Version: "ctap2_1",
      transport: "internal",
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  });
  const credentials = async () => (await session.send("WebAuthn.getCredentials", { authenticatorId })).credentials;
  return passkeysOf(credentials);
}

async function attachPlaywrightCredentials(context) {
  await context.credentials.install();
  return passkeysOf(() => context.credentials.get());
}

function passkeysOf(credentials) {
  return {
    credentials,
    // The signature counter rises by one for each assertion the authenticator signs.
    assertions: async () => (await credentials()).reduce((total, credential) => total + credential.signCount, 0),
  };
}
