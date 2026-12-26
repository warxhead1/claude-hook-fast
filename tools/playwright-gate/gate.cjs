// Every page script on this box starts its browser through one shared Playwright. This makes the first browser of a script
// take a place in the line of heavy jobs (`buildtrace hold`), and gives the place back when the last one closes.
// The wait is real, up to BROWSER_LINE seconds (600). It used to end after 30 s, and after 1 s once three scripts had waited
// in vain, so a full line stayed overfull and every page got slower. A script does not fail over its wait:
// - Its own long timers ("exit after 90 s") start again when the wait ends, so the wait does not count.
// - `buildtrace hold` sees the `timeout` command around it and lets it go while there is time left to finish.
// The line knows from the last runs of a script how much memory it takes. A script that will take more this time says so in
// BROWSER_NEED_MB. Off: BROWSER_LINE=0. Nothing here can stop a browser from starting.
// Installed by `make install-playwright-gate`, tested by `make test-playwright-gate`.
const { spawn } = require("node:child_process");
const { basename, resolve } = require("node:path");

const long = new Set(), after = globalThis.setTimeout;
globalThis.setTimeout = Object.defineProperties(function setTimeout(fn, ms, ...args) {
  if (!(ms >= 1000) || typeof fn !== "function") return after(fn, ms, ...args);
  const t = after((...a) => { long.delete(t); fn(...a); }, ms, ...args);
  for (const old of long) if (old._destroyed) long.delete(old);
  long.add(t);
  return t;
}, { [Symbol.for("nodejs.util.promisify.custom")]: Object.getOwnPropertyDescriptor(after, Symbol.for("nodejs.util.promisify.custom")) });

const script = process.argv[1] ? resolve(process.argv[1]) : "";
const line = () => Number(process.env.BROWSER_LINE ?? 600);
function buildtrace(args, seconds) {
  return new Promise(done => {
    const p = spawn("buildtrace", ["hold", "--pid", String(process.pid), "--tool", "browser", ...(script ? ["--script", script] : []), ...args],
      { stdio: ["ignore", "ignore", "inherit"], timeout: seconds * 1000 });
    p.on("error", done).on("exit", done);
  });
}

let open = 0, since = 0, place = null, ended = Promise.resolve();
function takePlace(name) {
  open++;
  if (place || !(line() > 0)) return place;
  const hold = setInterval(() => { for (const t of long) t._destroyed ? long.delete(t) : t.refresh(); }, 400);
  const need = process.env.BROWSER_NEED_MB;
  return place = ended.then(() => buildtrace(["--verb", `${name} ${basename(script || "-")}`, "--max-wait", `${line()}s`, ...(need ? ["--need-mb", need] : [])], line() + 60))
    .then(() => { clearInterval(hold); since = Date.now(); });
}
async function givePlace(name) {
  if (--open || !place) return;
  place = null;
  await (ended = buildtrace(["--verb", `${name} ${basename(script || "-")}`, "--end", "--ran", String((Date.now() - since) / 1000)], 10));
}

module.exports = playwright => {
  for (const name of ["chromium", "firefox", "webkit"]) for (const start of ["launch", "launchServer", "launchPersistentContext"]) {
    const type = playwright[name], was = type?.[start];
    if (typeof was !== "function") continue;
    type[start] = async function (...a) {
      await takePlace(name);
      let b;
      try { b = await was.apply(this, a); } catch (e) { open--; throw e; }
      const close = b.close;
      let closing = false;
      b.close = async function (...c) {
        if (!closing) { closing = true; await givePlace(name); }
        return close.apply(this, c);
      };
      return b;
    };
  }
  return playwright;
};
