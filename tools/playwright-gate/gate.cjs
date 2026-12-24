// Every page script on this box starts its browser through one shared Playwright. This makes each start take a place in
// the line of heavy jobs (`buildtrace hold`), at most BROWSER_LINE seconds (30), because page scripts carry their own
// short time limits. The place is free again when the script ends. Nothing here can stop a browser from starting.
// Off: BROWSER_LINE=0. Installed by `make install-playwright-gate`.
const { spawnSync } = require("node:child_process");
const { basename } = require("node:path");
let asked = false;
function takePlace(name) {
  const wait = process.env.BROWSER_LINE ?? "30";
  if (asked || !(Number(wait) > 0)) return;
  asked = true;
  try {
    spawnSync("buildtrace", ["hold", "--pid", String(process.pid), "--tool", "browser", "--verb", `${name} ${basename(process.argv[1] || "-")}`, "--need-mb", "1200", "--max-wait", `${wait}s`],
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
