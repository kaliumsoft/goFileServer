"use strict";

// Shows only the fields the share type uses, and lists the users or groups to choose from.
document.querySelectorAll("select[data-recipients]").forEach(select => {
  const form = select.form;
  const type = form.querySelector("[name=type]");
  const label = form.querySelector(`label[for="${select.id}"]`);
  const hint = text => {
    const option = new Option(text, "");
    option.disabled = true;
    return option;
  };
  let wanted = 0;
  const load = async () => {
    const run = ++wanted;
    const kind = type.value;
    if (kind === "link") return;
    select.replaceChildren(hint("Loading…"));
    select.selectedIndex = 0;
    let options;
    try {
      const response = await fetch(`${select.dataset.recipients}?type=${encodeURIComponent(kind)}`, { credentials: "same-origin" });
      if (!response.ok) throw new Error(response.status);
      const found = await response.json();
      options = [hint(found.length ? `Choose a ${kind}` : `No ${kind === "group" ? "groups" : "other users"} yet`), ...found.map(r => new Option(r.label, r.value))];
    } catch {
      options = [hint("Could not load the list. Close and try again.")];
    }
    if (run !== wanted) return; // the type changed meanwhile
    select.replaceChildren(...options);
    select.selectedIndex = 0;
  };
  const update = () => {
    const link = type.value === "link";
    form.querySelectorAll("[data-share-for]").forEach(part => {
      const off = (part.dataset.shareFor === "link") !== link;
      part.hidden = off;
      // A hidden field must not be sent or block the form.
      part.querySelectorAll("input, select").forEach(field => { field.disabled = off; });
    });
    label.textContent = type.value === "group" ? "Group" : "User";
    load();
  };
  type.addEventListener("change", update);
  const dialog = form.closest("dialog");
  if (dialog) new MutationObserver(() => { if (dialog.open) update(); }).observe(dialog, { attributeFilter: ["open"] });
  else update();
});
