// Runs static/refresh.js against a small stand-in of the page: node --test.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = readFileSync(new URL("./static/refresh.js", import.meta.url), "utf8");
const settle = () => new Promise((resolve) => setImmediate(resolve));

function page() {
  const p = { reloads: 0, timers: [], listeners: {} };
  p.document = {
    currentScript: { dataset: { seconds: "10" } }, activeElement: null, getElementById: () => null,
    addEventListener: (type, fn) => { p.listeners[type] = fn; },
  };
  vm.runInNewContext(source, {
    document: p.document, location: { href: "/", reload: () => p.reloads++ }, AbortSignal,
    fetch: async () => ({ type: "basic", status: 200 }), setTimeout: (fn) => p.timers.push(fn),
  });
  p.tick = async () => { p.timers.shift()(); await settle(); };
  return p;
}

test("a waiting page reloads", async () => {
  const p = page();
  await p.tick();
  assert.equal(p.reloads, 1);
});

test("a form being filled in is not thrown away", async () => {
  const p = page();
  p.document.activeElement = { matches: () => true };
  await p.tick();
  assert.equal(p.reloads, 0);
  p.document.activeElement = null;
  p.listeners.input();
  await p.tick();
  assert.equal(p.reloads, 0);
});
