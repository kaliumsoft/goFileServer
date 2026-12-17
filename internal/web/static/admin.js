// Folder picker for the mount forms: <button data-browse="inputId" data-base="/prefix"> fills that input.
(function () {
  function el(tag, text, cls) {
    var e = document.createElement(tag);
    if (text) e.textContent = text;
    if (cls) e.className = cls;
    return e;
  }
  function btn(text, cls, fn) {
    var b = el("button", text, cls);
    b.type = "button";
    b.addEventListener("click", fn);
    return b;
  }
  document.querySelectorAll(".slm-delete-policy").forEach(function (form) {
    var action = form.closest("tr").querySelector('[data-label="Action"]');
    if (!action || action.textContent.trim() !== "mirror") return;
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      if (form.nextElementSibling && form.nextElementSibling.classList.contains("slm-delete-choice")) return;
      var choice = el("div", "", "slm-delete-choice");
      choice.append(el("p", "Break this mirror policy? Existing mirrored files can stay or be deleted.", "muted"));
      choice.append(btn("Break and keep mirrored files", "secondary", function () { form.submit(); }));
      choice.append(btn("Break and delete mirrored files", "danger", function () {
        [ ["delete_mirrors", "1"], ["confirm", "delete_mirrors"] ].forEach(function (item) {
          var field = document.createElement("input"); field.type = "hidden"; field.name = item[0]; field.value = item[1]; form.append(field);
        });
        form.submit();
      }));
      choice.append(btn("Cancel", "quiet", function () { choice.remove(); }));
      form.after(choice);
    });
  });
})();

(function () {
  function el(tag, text, cls) {
    var e = document.createElement(tag);
    if (text) e.textContent = text; // folder names come from the disk: never innerHTML
    if (cls) e.className = cls;
    return e;
  }
  function btn(text, cls, fn) {
    var b = el("button", text, cls);
    b.type = "button";
    b.addEventListener("click", fn);
    return b;
  }
  document.querySelectorAll("[data-browse]").forEach(function (open) {
    var input = document.getElementById(open.dataset.browse);
    var box = el("div", "", "picker");
    box.setAttribute("role", "group");
    box.setAttribute("aria-label", "Choose a server folder");
    box.hidden = true;
    open.closest(".form-grid").after(box); // full width under the fields, not inside one narrow column

    function show(path) {
      fetch(open.dataset.base + "/admin/browse?path=" + encodeURIComponent(path), { credentials: "same-origin" })
        .then(function (r) { if (!r.ok) throw new Error(); return r.json(); })
        .then(function (d) {
          box.replaceChildren();
          box.hidden = false;
          var head = el("div", "", "picker-head");
          head.append(el("strong", d.path || "Drives"));
          if (d.path) head.append(btn("Use this folder", "small", function () { input.value = d.path; box.hidden = true; input.focus(); }));
          head.append(btn("Close", "small quiet", function () { box.hidden = true; open.focus(); }));
          box.append(head);
          var list = el("ul", "", "picker-list");
          if (d.path) {
            var up = el("li");
            up.append(btn(".. (up)", "quiet", function () { show(d.parent); }));
            list.append(up);
          }
          d.dirs.forEach(function (f) {
            var li = el("li");
            li.append(btn(f.name, "quiet", function () { show(f.path); }));
            list.append(li);
          });
          if (!d.dirs.length) list.append(el("li", "No sub-folders.", "muted"));
          if (d.truncated) list.append(el("li", "Only the first 1000 folders are shown: type the path instead.", "muted"));
          box.append(list);
          var first = list.querySelector("button");
          if (first) first.focus();
        })
        .catch(function () { box.replaceChildren(el("p", "Could not read that folder.", "muted")); box.hidden = false; });
    }
    open.addEventListener("click", function () { show(input.value.trim()); });
  });
})();

(function () {
  var labels = {
    action: "Action",
    source_scope: "Source scope",
    storage_id: "Source storage ID",
    destination_storage_id: "Destination storage",
    destination_prefix: "Destination prefix",
    glob: "Filename glob",
    path_prefix: "Path prefix",
    priority: "Priority",
    minimum_copies: "Minimum verified copies",
    grace_days: "Retirement grace days"
  };
  document.querySelectorAll(".slm-controls details form:has(.slm-targets)").forEach(function (form) {
    var source = form.querySelector("[name='source_scope']");
    if (source && source.tagName !== "SELECT") {
      var select = document.createElement("select");
      select.name = "source_scope";
      [["any", "Any storage"], ["home", "Home storage"], ["storage", "Specific storage"]].forEach(function (item) {
        var option = document.createElement("option"); option.value = item[0]; option.textContent = item[1]; select.append(option);
      });
      select.value = source.value || "any";
      source.replaceWith(select);
    }
    form.querySelectorAll("select, input").forEach(function (field) {
      var name = field.name;
      if (field.closest("label") || !labels[name] || field.previousElementSibling && field.previousElementSibling.tagName === "LABEL") return;
      var label = document.createElement("label");
      label.textContent = labels[name];
      label.htmlFor = field.id || (field.id = "slm-edit-" + name + "-" + Math.random().toString(36).slice(2));
      field.before(label);
    });
  });
})();

document.querySelectorAll(".slm-targets").forEach(function (list) {
  const form = list.closest("form");
  const action = form.elements.namedItem("action");
  const copies = form.elements.namedItem("minimum_copies");
  const add = list.querySelector(".slm-add");

  function refresh() {
    const mirror = action.value === "mirror";
    const rows = list.querySelectorAll(".slm-target");
    let required = 0;
    add.hidden = !mirror;
    rows.forEach(function (row, i) {
      row.hidden = row.disabled = !mirror && i > 0;
      row.querySelector("legend").textContent = mirror ? "Destination " + (i + 1) : "Destination (unused for retire)";
      row.querySelector("[name=destination_storage_id]").required = action.value !== "retire";
      row.querySelector(".slm-role").hidden = row.querySelector(".slm-order").hidden = !mirror;
      if (row.querySelector("[name=destination_role]").value === "required") required++;
      row.querySelector("[data-move=up]").disabled = i === 0;
      row.querySelector("[data-move=down]").disabled = i === rows.length - 1;
      row.querySelector("[data-move=remove]").disabled = rows.length === 1;
    });
    copies.required = mirror;
    copies.min = mirror ? Math.max(1, required) : 1;
    copies.max = mirror ? rows.length : "";
    if (mirror) copies.value = Math.max(+copies.min, Math.min(+copies.max, +copies.value));
  }

  action.addEventListener("change", refresh);
  list.addEventListener("change", refresh);
  add.querySelector("button").addEventListener("click", function () {
    const row = list.querySelector(".slm-target").cloneNode(true);
    row.querySelector("select").value = "";
    row.querySelector("input").value = "";
    row.querySelector("[name=destination_role]").value = "secondary";
    add.before(row);
    refresh();
    row.querySelector("select").focus();
  });
  list.addEventListener("click", function (event) {
    const button = event.target.closest("[data-move]");
    if (!button) return;
    const row = button.closest("fieldset");
    switch (button.dataset.move) {
      case "up": row.previousElementSibling.before(row); break;
      case "down": row.nextElementSibling.after(row); break;
      case "remove": row.remove(); break;
    }
    refresh();
  });
  refresh();
});
