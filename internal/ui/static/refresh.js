// Reloads a waiting page only once the Hub answers, so that a restart in the
// middle does not end on an error page of the browser. Without scripts the page
// has an ordinary refresh. A form somebody is filling in is never thrown away.
"use strict";
(() => {
  const seconds = Number(document.currentScript.dataset.seconds) || 10;
  const hint = document.getElementById("obnova");
  const again = () => setTimeout(check, seconds * 1000);
  let typed = false;
  document.addEventListener("input", () => { typed = true; });
  const writing = () => typed || document.activeElement?.matches("input, textarea, select");
  const check = async () => {
    if (writing()) return again();
    try {
      // A redirect (the sign-in ran out) is an answer too.
      const response = await fetch(location.href, {
        credentials: "same-origin", redirect: "manual", signal: AbortSignal.timeout(10000),
      });
      if (response.type === "opaqueredirect" || response.status < 500) {
        if (writing()) return again();
        location.reload();
        return;
      }
    } catch {
      // Not answering yet.
    }
    if (hint) hint.textContent = "Hub se právě restartuje. Nechte stránku otevřenou, obnoví se, až bude zase dostupný.";
    again();
  };
  again();
})();
