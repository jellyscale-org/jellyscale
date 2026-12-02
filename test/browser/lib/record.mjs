import { mkdir, writeFile } from "node:fs/promises";
import path from "node:path";

// recordBrowser keeps what a failed check needs: the browser's console and the
// requests it made with their answers. Nothing is judged from it.
export function recordBrowser(context) {
  const lines = { console: [], network: [] };
  context.on("console", (message) => lines.console.push(`${message.type()}: ${message.text()} (${message.location().url})`));
  context.on("weberror", (error) => lines.console.push(`page error: ${error.error()}`));
  context.on("request", (request) => lines.network.push(`> ${request.method()} ${request.url()}`));
  context.on("response", (response) => lines.network.push(`< ${response.status()} ${response.request().method()} ${response.url()}`));
  context.on("requestfailed", (request) => lines.network.push(`! ${request.method()} ${request.url()} ${request.failure()?.errorText ?? ""}`));
  return lines;
}

// saveFailure writes the record and a screenshot of every open page.
export async function saveFailure(directory, context, lines, error) {
  await mkdir(directory, { recursive: true });
  await writeFile(path.join(directory, "console.log"), lines.console.join("\n") + "\n");
  await writeFile(path.join(directory, "network.log"), lines.network.join("\n") + "\n");
  await writeFile(path.join(directory, "error.txt"), `${error?.stack ?? error}\n`);
  const pages = context.pages();
  await Promise.all(pages.map((page, index) => page.screenshot({ path: path.join(directory, `page-${index}.png`), fullPage: true }).catch(() => {})));
}
