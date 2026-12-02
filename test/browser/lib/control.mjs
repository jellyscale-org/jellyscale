// The control channel: a scenario asks the Go test to change the server's or
// the provider's state between two browser steps, and waits for it to be done.
export function controlChannel(address) {
  return async function control(step, args = {}) {
    const response = await fetch(`${address}/${step}`, { method: "POST", body: JSON.stringify(args) });
    const text = await response.text();
    if (!response.ok) {
      throw new Error(`control step ${step} failed: ${text}`);
    }
    return text === "" ? null : JSON.parse(text);
  };
}
