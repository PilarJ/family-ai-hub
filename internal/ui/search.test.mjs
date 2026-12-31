// Runs static/search.js as it is against a small stand-in of the page, with a
// clock and answers the test controls. No dependencies: node --test.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";
import vm from "node:vm";

const source = readFileSync(new URL("./static/search.js", import.meta.url), "utf8");

class Element {
  constructor() {
    this.attributes = new Map();
    this.listeners = {};
    this.children = [];
    this.dataset = {};
    this.textContent = "";
    this.value = "";
    this.hidden = false;
  }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  setAttribute(name, value) { this.attributes.set(name, String(value)); }
  getAttribute(name) { return this.attributes.get(name) ?? null; }
  removeAttribute(name) { this.attributes.delete(name); }
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = nodes; }
  get childElementCount() { return this.children.length; }
  closest() { return this; }
  contains() { return true; }
  scrollIntoView() {}
  fire(type, props = {}) {
    const event = { target: this, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, ...props };
    for (const fn of this.listeners[type] || []) fn(event);
    return event;
  }
}

const settle = () => new Promise((resolve) => setImmediate(resolve));

function page() {
  const input = new Element(), panel = new Element(), list = new Element(), status = new Element(), save = new Element();
  panel.hidden = true;
  const found = { "input[name=q]": input, ".found": panel, "[role=listbox]": list, "[role=status]": status, "[data-save]": save };
  const form = new Element();
  form.querySelector = (selector) => found[selector];
  const timers = new Map(), requests = [], opened = [];
  let id = 0;
  vm.runInNewContext(source, {
    document: { getElementById: () => form, createElement: () => new Element() },
    location: { assign: (href) => opened.push(href) },
    setTimeout: (fn) => (timers.set(++id, fn), id),
    clearTimeout: (i) => timers.delete(i),
    AbortController, URLSearchParams,
    // An answer may come long after it was abandoned: the script must not rely
    // on the browser to reject it.
    fetch: (url, options) => new Promise((resolve) => requests.push({
      url, query: options.body.get("q"),
      answer: (body) => resolve({ ok: true, status: 200, json: async () => body }),
    })),
  });
  const p = {
    input, panel, list, status, save, requests, opened,
    type(value) { input.value = value; input.fire("input"); },
    wait() { const due = [...timers.values()]; timers.clear(); due.forEach((fn) => fn()); },
    key: (key) => input.fire("keydown", { key }),
    async answer(request, ...names) {
      request.answer({ notice: "Nalezeno: " + names.length, items: names.map((n) => ({ href: "/" + n, text: n, meta: "", when: "" })) });
      await settle();
    },
    async search(value, ...names) {
      p.type(value);
      p.wait();
      await p.answer(requests.at(-1), ...names);
    },
    click: (i) => list.fire("click", { target: list.children[i] }),
    selected: () => list.children.filter((li) => li.getAttribute("aria-selected") === "true").length,
  };
  return p;
}

test("Enter and arrows open what was found for the text in the box", async () => {
  const p = page();
  await p.search("mleko", "a", "b");
  p.key("ArrowDown");
  p.key("ArrowDown");
  assert.equal(p.key("Enter").defaultPrevented, true);
  p.click(0);
  assert.deepEqual(p.opened, ["/b", "/a"]);
});

test("Enter without a choice sends the form as before", async () => {
  const p = page();
  await p.search("mleko", "a");
  assert.equal(p.key("Enter").defaultPrevented, false);
  assert.deepEqual(p.opened, []);
});

test("Enter right after a change never opens an old result", async () => {
  const p = page();
  await p.search("mleko", "old");
  p.key("ArrowDown");
  p.type("chleb");
  assert.equal(p.input.getAttribute("aria-activedescendant"), null);
  assert.equal(p.selected(), 0);
  assert.equal(p.key("Enter").defaultPrevented, false, "the form is sent with the new text");
  p.wait(); // the request is on its way, no answer yet
  p.key("Enter");
  assert.deepEqual(p.opened, []);
});

test("an old option cannot be clicked or chosen with the arrows", async () => {
  const p = page();
  await p.search("mleko", "old");
  p.type("chleb");
  p.click(0);
  p.key("ArrowDown");
  assert.equal(p.selected(), 0);
  p.key("Enter");
  assert.deepEqual(p.opened, []);
  for (const option of p.list.children) assert.equal(option.getAttribute("aria-disabled"), "true");

  p.wait();
  await p.answer(p.requests.at(-1), "new");
  assert.equal(p.list.children[0].getAttribute("aria-disabled"), null);
  p.key("ArrowDown");
  p.key("Enter");
  assert.deepEqual(p.opened, ["/new"]);
});

test("a late answer to an earlier query is not shown", async () => {
  const p = page();
  p.type("mleko");
  p.wait();
  p.type("chleb");
  p.wait();
  await p.answer(p.requests[1], "new");
  await p.answer(p.requests[0], "old", "older");
  assert.deepEqual(p.list.children.map((li) => li.dataset.href), ["/new"]);
  assert.equal(p.status.textContent, "Nalezeno: 1");
});

test("an answer is bound to its query even without an input event", async () => {
  const p = page();
  p.type("mleko");
  p.wait();
  p.input.value = "chleb"; // autofill and the like
  await p.answer(p.requests[0], "old");
  assert.equal(p.list.childElementCount, 0);
});

test("results do not open once the text differs, input event or not", async () => {
  const p = page();
  await p.search("mleko", "old");
  p.key("ArrowDown");
  p.input.value = "chleb";
  p.key("Enter");
  p.click(0);
  assert.deepEqual(p.opened, []);
});

test("Escape before the answer leaves no old results behind", async () => {
  const p = page();
  await p.search("mleko", "old");
  p.type("chleb");
  p.key("Escape");
  assert.equal(p.panel.hidden, true);
  p.key("ArrowDown");
  assert.equal(p.list.childElementCount, 0);
  assert.equal(p.input.getAttribute("aria-expanded"), "false");
});

test("typing does not collapse the list before the next answer", async () => {
  const p = page();
  await p.search("mle", "a");
  p.type("mlek");
  assert.equal(p.panel.hidden, false);
  assert.equal(p.input.getAttribute("aria-expanded"), "true");
});

test("the answer to saving does not wipe the results of a newer query", async () => {
  const p = page();
  p.type("koupit mleko");
  p.save.fire("click");
  p.type("chleb");
  p.wait();
  await p.answer(p.requests[1], "new");
  p.requests[0].answer({ message: "Uloženo.", href: "/memories/1" });
  await settle();
  assert.equal(p.list.childElementCount, 1);
});
