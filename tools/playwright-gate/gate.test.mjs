// The gate around a stand-in for Playwright, with the real `buildtrace` built from this tree.
import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const here = import.meta.dirname, dir = mkdtempSync(join(tmpdir(), "gate-"));
execFileSync("go", ["build", "-o", join(dir, "buildtrace"), "./cmd/buildtrace"], { cwd: join(here, "../..") });
test.after(() => rmSync(dir, { recursive: true }));

function box(name) {
  const at = join(dir, name), env = { ...process.env, PATH: `${dir}:${process.env.PATH}`, BUILDTRACE_SPOOL: join(at, "spool"),
    BUILDTRACE_ADMIT_JOBS: "1", BUILDTRACE_ADMIT_RESERVE_MB: "0", BUILDTRACE_ADMIT_POLL: "100ms", BUILDTRACE_ADMITTED: "", GPU_LOCK: "" };
  const lines = () => readFileSync(join(at, "admit/holds.jsonl"), "utf8").trim().split("\n").map(l => JSON.parse(l));
  return { env, lines, state: () => JSON.parse(readFileSync(join(at, "admit/state.json"), "utf8")) };
}
function script(name, body) {
  const file = join(dir, `${name}.mjs`);
  writeFileSync(file, `import { createRequire } from "node:module";
    const pw = createRequire(import.meta.url)(${JSON.stringify(join(here, "gate.cjs"))})({ chromium: { launch: async () => ({ close: async () => console.log("closed") }) } });
    ${body}`);
  return file;
}
function fill(env) { // two places are always there for jobs that are no builds
  const held = [0, 1].map(() => spawn("sleep", ["60"]));
  for (const p of held) spawnSync("buildtrace", ["hold", "--pid", p.pid, "--need-mb", "1100"], { env });
  return () => held.forEach(p => p.kill());
}

test("a full line is a real wait, and the script's own time limit does not run during it", () => {
  const { env, lines } = box("wait"), free = fill(env);
  const file = script("wait", `const t0 = Date.now(); setTimeout(() => { console.log("OUT OF TIME"); process.exit(1); }, 1200).unref();
    const cleared = setTimeout(() => console.log("CLEARED TIMER RAN"), 1200); clearTimeout(cleared);
    const b = await pw.chromium.launch(); console.log("waited", Date.now() - t0 > 2400); await b.close();`);
  const r = spawnSync("node", [file], { env: { ...env, BROWSER_LINE: "2.5" }, encoding: "utf8" });
  free();
  assert.equal(r.stdout, "waited true\nclosed\n", r.stderr);
  assert.equal(r.status, 0);
  assert.deepEqual(lines().slice(2).map(l => l.outcome), ["late", "done"]);
});

test("the script's own time limit still ends it once the browser is open", () => {
  const { env } = box("limit");
  const r = spawnSync("node", [script("limit", `setTimeout(() => { console.log("OUT OF TIME"); process.exit(3); }, 1000).unref();
    await pw.chromium.launch(); await new Promise(r => setTimeout(r, 4000));`)], { env, encoding: "utf8" });
  assert.equal(r.status, 3);
});

test("one place for all browsers of a script, given back after the last one, and what it took is on record", () => {
  const { env, lines, state } = box("place");
  const file = script("place", `import { readFileSync } from "node:fs";
    const at = ${JSON.stringify(join(dir, "place/admit/state.json"))}, places = () => JSON.parse(readFileSync(at)).running.map(t => !!t.closed);
    const [a, b] = await Promise.all([pw.chromium.launch(), pw.chromium.launch()]);
    console.log(places()); await a.close(); await a.close(); console.log(places()); await b.close(); console.log(places());
    const c = await pw.chromium.launch(); console.log(places()); await c.close();`);
  // The stand-in takes some 15 MB, and a script known to be that small needs no place. So it says that it needs more.
  const r = spawnSync("node", [file], { env: { ...env, BROWSER_NEED_MB: "1100" }, encoding: "utf8" });
  assert.equal(r.stdout, "[ false ]\nclosed\nclosed\n[ false ]\nclosed\n[ true ]\n[ false ]\nclosed\n", r.stderr);
  assert.deepEqual(lines().map(l => l.outcome), ["fits", "done", "held", "done"]);
  const done = lines()[1];
  assert.equal(done.script, file);
  assert.ok(done.peak_mb > 5 && done.peak_mb < 1000, `node alone took ${done.peak_mb} MB`);
  assert.equal(state().running.length, 1); // pruned by the next one that looks
});

test("without buildtrace, and with the line switched off, the browser starts at once", () => {
  const file = script("off", `const b = await pw.chromium.launch(); await b.close();`);
  for (const more of [{ PATH: "/usr/bin" }, { BROWSER_LINE: "0" }]) {
    const r = spawnSync("/usr/bin/node", [file], { env: { ...box("off").env, ...more }, encoding: "utf8" });
    assert.equal(r.stdout, "closed\n", r.stderr);
  }
});
