// node run.mjs <scenario>: runs scenarios/<scenario>.mjs for the pass the Go
// test described in the file named by JELLYSCALE_BROWSER_PASS.
import { readFile } from "node:fs/promises";
import { runPass } from "./lib/pass.mjs";

const name = process.argv[2];
const config = JSON.parse(await readFile(process.env.JELLYSCALE_BROWSER_PASS, "utf8"));
const { default: scenario } = await import(`./scenarios/${name}.mjs`);
await runPass(config, scenario);
