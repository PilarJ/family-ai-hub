// Search while typing. Without this script the form sends an ordinary request.
// Everything from the server goes into the page as text, never as markup.
"use strict";
(() => {
  const form = document.getElementById("najit");
  if (!form) return;
  const input = form.querySelector("input[name=q]");
  const panel = form.querySelector(".found");
  const list = form.querySelector("[role=listbox]");
  const status = form.querySelector("[role=status]");
  const save = form.querySelector("[data-save]");
  let timer = 0;
  let pending = null; // the AbortController of the running search
  let active = -1;
  let shown = null; // the text the listed options were found for

  // An option may be chosen only while the box still holds its query.
  const current = () => shown !== null && shown === input.value;

  const show = (open) => {
    panel.hidden = !open;
    input.setAttribute("aria-expanded", String(open && list.childElementCount > 0));
    if (!open) mark(-1);
  };

  const mark = (next) => {
    active = next;
    [...list.children].forEach((li, i) => li.setAttribute("aria-selected", String(i === next)));
    if (next < 0) {
      input.removeAttribute("aria-activedescendant");
      return;
    }
    input.setAttribute("aria-activedescendant", list.children[next].id);
    list.children[next].scrollIntoView({ block: "nearest" });
  };

  const say = (text, href, label) => {
    status.textContent = text;
    if (!href) return;
    const link = document.createElement("a");
    link.href = href;
    link.textContent = label;
    status.append(" ", link);
  };

  const line = (className, text) => {
    const span = document.createElement("span");
    span.className = className;
    span.textContent = text;
    return span;
  };

  // stale marks the options as belonging to an earlier text. They stay in the
  // list until the next answer, so that it does not collapse on every letter.
  const stale = () => {
    shown = null;
    mark(-1);
    for (const li of list.children) li.setAttribute("aria-disabled", "true");
  };

  const fill = (items, query = null) => {
    mark(-1);
    shown = query;
    list.replaceChildren(...items.map((item, i) => {
      const li = document.createElement("li");
      li.id = "najit-" + i;
      li.setAttribute("role", "option");
      li.setAttribute("aria-selected", "false");
      li.dataset.href = item.href;
      li.append(line("excerpt", item.text), line("meta", item.meta), line("meta", item.when));
      return li;
    }));
  };

  // send posts a form and returns the answer, or null after telling what is wrong.
  const send = async (url, fields, signal) => {
    let response;
    try {
      response = await fetch(url, {
        method: "POST", body: new URLSearchParams(fields), headers: { Accept: "application/json" },
        credentials: "same-origin", redirect: "error", signal,
      });
    } catch (error) {
      if (error.name !== "AbortError") say("Hub teď neodpovídá. Zkontrolujte připojení a zkuste to znovu.");
      return null;
    }
    const answer = await response.json().catch(() => null);
    if (signal && signal.aborted) return null;
    if (response.status === 401) {
      say("Přihlášení vypršelo.", "/oauth/login?return_to=%2Fmemories", "Přihlásit se znovu");
      return null;
    }
    if (!response.ok || !answer) {
      say((answer && answer.error) || "Nepovedlo se to. Zkuste to za chvíli.");
      return null;
    }
    return answer;
  };

  const run = async () => {
    const q = input.value;
    const controller = new AbortController();
    pending = controller;
    const answer = await send("/search", { q }, controller.signal);
    if (pending !== controller) return; // a newer query is on the way
    pending = null;
    if (q !== input.value) return; // changed without an input event
    if (!answer) {
      fill([]);
    } else {
      fill(answer.items, q);
      say(answer.notice);
    }
    show(true);
  };

  const cancel = () => {
    clearTimeout(timer);
    if (pending) pending.abort();
    pending = null;
  };

  input.addEventListener("input", () => {
    cancel();
    stale();
    if (save) save.disabled = false;
    if (input.value.trim() === "") {
      fill([]);
      say("");
      show(false);
      return;
    }
    timer = setTimeout(run, 150);
  });

  input.addEventListener("keydown", (event) => {
    const count = list.childElementCount;
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      if (panel.hidden) {
        if (input.value.trim() !== "") show(true);
        return;
      }
      if (count === 0 || !current()) return;
      const step = event.key === "ArrowDown" ? 1 : -1;
      mark(active < 0 ? (step > 0 ? 0 : count - 1) : (active + step + count) % count);
    } else if (event.key === "Enter") {
      if (!panel.hidden && active >= 0 && current()) {
        event.preventDefault();
        location.assign(list.children[active].dataset.href);
      }
    } else if (event.key === "Escape") {
      event.preventDefault();
      if (!panel.hidden) {
        cancel();
        show(false);
        if (!current()) { // their answer is not coming any more
          fill([]);
          say("");
        }
      } else {
        input.value = "";
        fill([]);
        say("");
      }
    }
  });

  list.addEventListener("click", (event) => {
    const option = event.target.closest("[role=option]");
    if (option && current()) location.assign(option.dataset.href);
  });

  // Keep the focus in the box while an option is pressed.
  list.addEventListener("mousedown", (event) => event.preventDefault());

  form.addEventListener("focusout", (event) => {
    if (!form.contains(event.relatedTarget)) show(false);
  });
  input.addEventListener("focus", () => {
    if (input.value.trim() !== "" && status.textContent !== "") show(true);
  });

  if (save) {
    save.addEventListener("click", async () => {
      cancel();
      save.disabled = true;
      const text = input.value;
      const answer = await send("/search/save", { text });
      if (answer) {
        if (input.value === text) fill([]); // not a newer query's results
        say(answer.message, answer.href, "Otevřít poznámku");
      } else {
        save.disabled = false;
      }
      show(true);
    });
  }
})();
