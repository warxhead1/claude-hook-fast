// Every page script on this box starts its browser through one shared Playwright. This makes each start take a place in
// the line of heavy jobs (`buildtrace hold`), at most BROWSER_LINE seconds (30), because page scripts carry their own
// short time limits. When the last browsers all waited in vain, it asks for a second only, until there is room again.
// The place is free again when the script ends. Nothing here can stop a browser from starting.
// One page of the character creator takes 1.5 to 2.4 GB (measured 2026-12-25). A script that opens several states its need
// before it starts the browser: BROWSER_NEED_MB. Off: BROWSER_LINE=0. Installed by `make install-playwright-gate`.
const { spawnSync } = require("node:child_process");
const { closeSync, fstatSync, openSync, readSync } = require("node:fs");
const { homedir } = require("node:os");
const { basename, join } = require("node:path");
let asked = false;
// Did each of the last three browsers of these ten minutes start without a place?
function inVain() {
  try {
    const f = openSync(join(homedir(), "data2/buildtrace/admit", "holds.jsonl"), "r"), size = fstatSync(f).size, b = Buffer.alloc(Math.min(size, 6000));
    readSync(f, b, 0, b.length, size - b.length); closeSync(f);
    const last = b.toString().split("\n").slice(1, -1).map(l => JSON.parse(l)).filter(h => h.tool === "browser" && h.outcome !== "gpu" && Date.now() - Date.parse(h.ts) < 600000).slice(-3);
    return last.length === 3 && last.every(h => h.outcome === "late");
  } catch { return false; }
}
function takePlace(name) {
  const wait = process.env.BROWSER_LINE ?? "30";
  if (asked || !(Number(wait) > 0)) return;
  asked = true;
  const most = inVain() ? Math.min(1, wait) : wait;
  try {
    spawnSync("buildtrace", ["hold", "--pid", String(process.pid), "--tool", "browser", "--verb", `${name} ${basename(process.argv[1] || "-")}`, "--need-mb", process.env.BROWSER_NEED_MB || "1800", "--max-wait", `${most}s`],
      { stdio: ["ignore", "ignore", "inherit"], timeout: (Number(wait) + 15) * 1000 });
  } catch {}
}
module.exports = playwright => {
  for (const name of ["chromium", "firefox", "webkit"]) for (const start of ["launch", "launchServer", "launchPersistentContext"]) {
    const type = playwright[name], was = type?.[start];
    if (typeof was === "function") type[start] = function (...a) { takePlace(name); return was.apply(this, a); };
  }
  return playwright;
};
