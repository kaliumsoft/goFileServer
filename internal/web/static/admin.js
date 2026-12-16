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
  document.querySelectorAll(".slm-table code").forEach(function (match) {
    if (match.textContent.trim() === "prefix:") match.textContent = "All";
  });

  var labels = {
    action: "Action",
    source_scope: "Source scope",
    storage_id: "Source storage ID",
    destination_storage_id: "Destination storage ID",
    glob: "Filename glob",
    path_prefix: "Path prefix",
    priority: "Priority",
    minimum_copies: "Minimum verified copies",
    grace_days: "Retirement grace days"
  };
  var storageOptions = document.querySelectorAll("#slmd option");
  document.querySelectorAll(".slm-controls details form").forEach(function (form) {
    ["storage_id", "destination_storage_id"].forEach(function (name) {
      var old = form.querySelector("[name='" + name + "']");
      if (!old || !storageOptions.length) return;
      var select = document.createElement("select");
      select.name = name;
      Array.from(storageOptions).forEach(function (option) { select.append(option.cloneNode(true)); });
      select.value = old.value;
      old.replaceWith(select);
    });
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
      if (!labels[name] || field.previousElementSibling && field.previousElementSibling.tagName === "LABEL") return;
      var label = document.createElement("label");
      label.textContent = labels[name];
      label.htmlFor = field.id || (field.id = "slm-edit-" + name + "-" + Math.random().toString(36).slice(2));
      field.before(label);
    });
  });
})();
