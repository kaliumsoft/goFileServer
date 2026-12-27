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
    // The policy cell reads "mirror #<id>"; there is no Action cell. Unknown cell: ask.
    var cell = form.closest("tr").querySelector('[data-label="Policy"] .badge-action');
    if (cell && cell.textContent.trim().indexOf("mirror") !== 0) return;
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      if (form.nextElementSibling && form.nextElementSibling.classList.contains("slm-delete-choice")) return;
      var choice = el("div", "", "slm-delete-choice");
      choice.append(el("p", "Delete this mirror policy? You can leave the mirrored files on storage (the app then forgets them), or delete them first. A copy whose original is missing is kept.", "muted"));
      choice.append(btn("Break and keep mirrored files", "secondary", function () {
        // Same form, other endpoint: /delete becomes /keep-files. The server removes the destinations and the policy.
        form.setAttribute("action", form.getAttribute("action").replace(/\/delete$/, "/keep-files"));
        form.submit();
      }));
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

document.querySelectorAll(".slm-drain-form").forEach(function (form) {
  const source = form.querySelector('[name="source_storage_id"]');
  const target = form.querySelector('[name="target_storage_id"]');
  const button = form.querySelector("[data-drain-preview]");
  const status = form.querySelector("[data-drain-status]");
  const confirm = form.querySelector("[data-drain-confirm]");
  const summary = form.querySelector("[data-drain-summary]");
  const revision = form.querySelector('[name="policy_revision"]');
  function clear() {
    confirm.hidden = true;
    revision.value = "";
    summary.textContent = "";
  }
  source.addEventListener("change", clear);
  target.addEventListener("change", clear);
  button.addEventListener("click", function () {
    clear();
    status.textContent = "Loading preview…";
    const url = new URL(form.dataset.previewUrl, window.location.href);
    url.searchParams.set("source_storage_id", source.value);
    url.searchParams.set("target_storage_id", target.value);
    fetch(url, { credentials: "same-origin" }).then(function (response) {
      if (!response.ok) return response.text().then(function (message) { throw new Error(message); });
      return response.json();
    }).then(function (preview) {
      revision.value = preview.PolicyRevision;
      summary.textContent = "Move " + preview.Objects + " objects (" + preview.Bytes + " bytes). Confirm to start.";
      confirm.hidden = false;
      status.textContent = "Review the route and affected data before confirming.";
    }).catch(function (error) {
      status.textContent = error.message || "Could not load drain preview.";
    });
  });
  form.addEventListener("submit", function (event) {
    if (!revision.value) {
      event.preventDefault();
      status.textContent = "Preview and confirm the route first.";
    }
  });
});

document.querySelectorAll(".slm-source-migration").forEach(function (form) {
  form.addEventListener("submit", function (event) {
    if (!window.confirm("Copy source files, versions and trash into the next tier, verify them, then route this storage and future writes there? The original source stays authoritative until cutover.")) {
      event.preventDefault();
    }
  });
});

(function () {
  const states = document.querySelectorAll("[data-drain-info]");
  if (!states.length) return;
  let loading = false;
  setInterval(function () {
    if (document.hidden || loading || !Array.from(states).some(function (el) { return el.dataset.drainState === "running"; })) return;
    loading = true;
    fetch(states[0].dataset.drainsUrl, { credentials: "same-origin" }).then(function (response) {
      if (response.status === 403) { window.location.reload(); return null; }
      return response.ok ? response.json() : null;
    }).then(function (drains) {
      if (!drains) return;
      states.forEach(function (el) {
        const drain = drains[el.dataset.policyId];
        if (!drain) return;
        const badge = document.querySelector("[data-pending-count]");
        if (badge && drain.State === "done" && el.dataset.drainState !== "done") {
          badge.textContent = Number(badge.textContent) - 1;
          badge.hidden = badge.textContent === "0";
        }
        const progress = el.parentElement.querySelector("progress");
        if (progress) progress.value = drain.MovedObjects;
        el.dataset.drainState = drain.State;
        el.textContent = drain.State + " · " + drain.MovedObjects + " of " + drain.TotalObjects + " objects moved · " + drain.RemainingBytes + " bytes remaining.";
        const error = el.parentElement.querySelector("[data-drain-error]");
        const retry = el.parentElement.querySelector("[data-drain-retry]");
        error.textContent = drain.LastError;
        retry.hidden = drain.State !== "blocked";
      });
    }).catch(function () {}).then(function () { loading = false; });
  }, 5000);
})();

(function () {
  const states = document.querySelectorAll("[data-source-migration-info]");
  if (!states.length) return;
  let loading = false;
  setInterval(function () {
    if (document.hidden || loading || !Array.from(states).some(function (el) { return el.dataset.migrationState === "running" || el.dataset.migrationState === "ready"; })) return;
    loading = true;
    fetch(states[0].dataset.migrationsUrl, { credentials: "same-origin" }).then(function (response) {
      if (response.status === 403) { window.location.reload(); return null; }
      return response.ok ? response.json() : null;
    }).then(function (migrations) {
      if (!migrations) return;
      states.forEach(function (el) {
        const migration = migrations[el.dataset.policyId];
        if (!migration) return;
        el.dataset.migrationState = migration.State;
        el.textContent = "Source migration: " + migration.State + " · " + migration.CopiedObjects + " objects copied · " + migration.CopiedBytes + " bytes.";
        const error = el.parentElement.querySelector("[data-source-migration-error]");
        const retry = el.parentElement.querySelector("[data-source-migration-retry]");
        const start = el.parentElement.querySelector(".slm-source-migration");
        error.textContent = migration.LastError;
        retry.hidden = migration.State !== "blocked";
        start.hidden = !migration.CanStart;
      });
    }).catch(function () {}).then(function () { loading = false; });
  }, 5000);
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
    storage_id: "Source storage",
    destination_storage_id: "Destination storage",
    destination_prefix: "Destination prefix",
    glob: "Filename glob",
    path_prefix: "Path prefix",
    priority: "Priority",
    minimum_copies: "Minimum verified copies",
    grace_days: "Retirement grace days",
    trash_days: "Keep deleted files (days): -1 none, 0 for good"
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
    const tier = action.value === "tier";
    const multiple = mirror || tier;
    const rows = list.querySelectorAll(".slm-target");
    add.hidden = !multiple;
    rows.forEach(function (row, i) {
      row.hidden = row.disabled = !multiple && i > 0;
      row.querySelector("legend").textContent = multiple ? "Destination " + (i + 1) : "Destination";
      row.querySelector("[name=destination_storage_id]").required = multiple;
      row.querySelector(".slm-role").hidden = !mirror;
      row.querySelector(".slm-idle").hidden = !tier;
      row.querySelector(".slm-order").hidden = !multiple;
      function setMove(action, disabled, reason) {
        const button = row.querySelector("[data-move=" + action + "]");
        button.disabled = disabled;
        button.title = disabled ? reason : "";
      }
      setMove("up", i === 0, "This is the first destination.");
      setMove("down", i === rows.length - 1, "This is the last destination.");
      setMove("remove", rows.length === 1, "The policy needs at least one destination.");
    });
    copies.required = mirror;
    // No min/max here: a range derived from destinations collapses the spinner (min = max) and the server validates the value.
  }

  action.addEventListener("change", refresh);
  list.addEventListener("change", refresh);
  // Destinations saved with the policy keep their values here, so removing one can offer to delete its retained copies.
  list.querySelectorAll(".slm-target").forEach(function (row) {
    row.dataset.savedStorage = row.querySelector("[name=destination_storage_id]").value;
    row.dataset.savedPrefix = row.querySelector("[name=destination_prefix]").value;
  });

  function removeRow(row) {
    const mirror = action.value === "mirror";
    row.querySelectorAll(".slm-delete-choice").forEach(function (node) { node.remove(); });
    if (!mirror || !row.dataset.savedStorage) {
      row.remove();
      refresh();
      return;
    }
    const choice = document.createElement("div");
    choice.className = "slm-delete-choice";
    const text = document.createElement("p");
    text.className = "muted";
    text.textContent = "Remove this destination? Its retained copies can stay or be deleted.";
    choice.append(text);
    const keep = document.createElement("button");
    keep.type = "button";
    keep.textContent = "Remove and keep retained copies";
    keep.addEventListener("click", function () { row.remove(); refresh(); });
    const drop = document.createElement("button");
    drop.type = "button";
    drop.className = "danger";
    drop.textContent = "Remove and delete retained copies";
    drop.addEventListener("click", function () {
      [["cleanup_storage_id", row.dataset.savedStorage], ["cleanup_prefix", row.dataset.savedPrefix]].forEach(function (item) {
        const field = document.createElement("input");
        field.type = "hidden";
        field.name = item[0];
        field.value = item[1];
        form.append(field);
      });
      row.remove();
      refresh();
    });
    const cancel = document.createElement("button");
    cancel.type = "button";
    cancel.className = "quiet";
    cancel.textContent = "Cancel";
    cancel.addEventListener("click", function () { choice.remove(); });
    choice.append(keep, drop, cancel);
    row.querySelector(".slm-order").after(choice);
  }

  add.querySelector("button").addEventListener("click", function () {
    const row = list.querySelector(".slm-target").cloneNode(true);
    delete row.dataset.savedStorage;
    delete row.dataset.savedPrefix;
    row.querySelector("select").value = "";
    row.querySelector("[name=destination_prefix]").value = "";
    row.querySelector("[name=destination_idle_days]").value = "14";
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
      case "remove": removeRow(row); return;
    }
    refresh();
  });
  refresh();
});

// Retirement grace days mean nothing for a mirror, which never removes its source.
document.querySelectorAll("form [name=grace_days]").forEach(function (input) {
  const action = input.form.elements.namedItem("action");
  const label = input.previousElementSibling;
  function refresh() {
    const mirror = action.value === "mirror";
    (input.closest(".field") || input).hidden = mirror;
    if (label && label.tagName === "LABEL") label.hidden = mirror;
  }
  action.addEventListener("change", refresh);
  refresh();
});

// Only a mirror can restore missing files. A hidden box is not sent.
document.querySelectorAll("form [name=auto_recover]").forEach(function (input) {
  const action = input.form.elements.namedItem("action");
  function refresh() {
    input.disabled = action.value !== "mirror";
    input.closest("label").hidden = input.disabled;
  }
  action.addEventListener("change", refresh);
  refresh();
});

// The user or group name only matters when a mount is not visible to everyone.
document.querySelectorAll("form .scope-name input").forEach(function (input) {
  const scope = input.form.elements.namedItem("scope");
  const slm = input.form.elements.namedItem("slm_only");
  function refresh() {
    const everyone = scope.value === "all";
    input.closest(".field").hidden = everyone;
    input.required = !everyone && !slm.checked; // a hidden field must not block saving
  }
  scope.addEventListener("change", refresh);
  slm.addEventListener("change", refresh);
  refresh();
});

// Policy edit forms post in place: a refused save keeps the fields and shows the reason, instead of a bare error page.
(function () {
  let dirty = false;
  document.querySelectorAll(".slm-controls details form:has(.slm-targets)").forEach(function (form) {
    const submit = form.querySelector("button[type=submit]");
    const notice = document.createElement("p");
    notice.className = "error slm-save-error";
    notice.setAttribute("role", "alert");
    notice.hidden = true;
    form.prepend(notice);
    form.addEventListener("input", function () { dirty = true; });
    form.addEventListener("change", function () { dirty = true; });
    const popup = form.closest("details");
    form.querySelector(".slm-cancel").addEventListener("click", function () { popup.open = false; });
    // Closing the popup, by Cancel or by X, drops unsaved edits. A reload also brings back removed destinations.
    popup.addEventListener("toggle", function () {
      if (popup.open || !dirty) return;
      dirty = false;
      window.location.href = window.location.pathname + "?tab=slm";
    });
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      if (submit) { submit.disabled = true; submit.textContent = "Saving…"; }
      notice.hidden = true;
      // form.action is shadowed by the policy's <select name="action">: read the attribute.
      fetch(form.getAttribute("action"), {
        method: "POST",
        body: new URLSearchParams(new FormData(form)),
        credentials: "same-origin",
        headers: { "Content-Type": "application/x-www-form-urlencoded" }
      }).then(function (response) {
        if (response.ok) {
          dirty = false;
          window.location.href = response.url;
          return;
        }
        return response.text().then(function (text) { throw new Error(text.trim() || "Save failed"); });
      }).catch(function (error) {
        notice.textContent = "Not saved: " + error.message + ". Your edits are still here.";
        notice.hidden = false;
        if (submit) { submit.disabled = false; submit.textContent = "Save changes"; }
      });
    });
  });
  window.addEventListener("beforeunload", function (event) {
    if (!dirty) return;
    event.preventDefault();
    event.returnValue = "";
  });
})();

// Run job posts in place: the button shows progress, and a refusal shows its reason in the row.
(function () {
  document.querySelectorAll("form[action$='/approve']").forEach(function (form) {
    form.addEventListener("submit", function (event) {
      event.preventDefault();
      const button = form.querySelector("button[type=submit]");
      if (button) { button.disabled = true; button.textContent = "Starting…"; button.classList.add("busy"); }
      fetch(form.getAttribute("action"), {
        method: "POST",
        body: new URLSearchParams(),
        credentials: "same-origin",
        headers: { "Content-Type": "application/x-www-form-urlencoded" }
      }).then(function (response) {
        if (response.ok) { window.location.href = response.url; return; }
        return response.text().then(function (text) { throw new Error(text.trim() || "Run failed"); });
      }).catch(function (error) {
        if (button) { button.disabled = false; button.textContent = "Run job"; button.classList.remove("busy"); }
        let note = form.parentElement.querySelector(".slm-run-error");
        if (!note) {
          note = document.createElement("p");
          note.className = "error slm-run-error";
          note.setAttribute("role", "alert");
          form.before(note);
        }
        note.textContent = "Not started: " + error.message;
      });
    });
  });
})();

// Break and delete progress: refresh the counts while any policy is still deleting copies. Text only, so edits stay.
(function () {
  const cells = document.querySelectorAll(".slm-breaking");
  if (!cells.length) return;
  const api = cells[0].dataset.api;
  let wasActive = false;
  function tick() {
    fetch(api, { credentials: "same-origin" }).then(function (response) {
      return response.ok ? response.json() : null;
    }).then(function (list) {
      if (!list) return setTimeout(tick, 5000);
      let active = false;
      cells.forEach(function (cell) {
        const policy = list.find(function (p) { return String(p.ID) === cell.dataset.breakingPolicy; });
        if (policy && policy.Breaking) {
          cell.textContent = policy.Breaking;
          const running = /· [1-9]\d* pending|· [1-9]\d* running/.test(policy.Breaking);
          active = active || running;
        }
      });
      if (active) { wasActive = true; setTimeout(tick, 5000); }
      // Finished: reload for the new status and Purge button, unless a form section is open (edits would be lost).
      else if (wasActive && !document.querySelector("details[open]")) window.location.reload();
    }).catch(function () { setTimeout(tick, 5000); });
  }
  tick();
})();

// Purge removes the deleted policy's record for good.
document.querySelectorAll("form.slm-purge").forEach(function (form) {
  form.addEventListener("submit", function (event) {
    if (!window.confirm("Purge this deleted policy? Its record and job history are removed; copies are not touched.")) event.preventDefault();
  });
});

// Digest link: show the policy JSON pretty-printed in a dialog. The href still opens it in a tab without JS.
(function () {
  var dlg = document.getElementById("policy-json-dialog");
  if (!dlg || !dlg.showModal) return;
  var body = document.getElementById("policy-json-body");
  var title = document.getElementById("policy-json-title");
  document.getElementById("policy-json-close").addEventListener("click", function () { dlg.close(); });
  document.querySelectorAll("a.slm-policy-json").forEach(function (a) {
    a.addEventListener("click", function (event) {
      if (event.ctrlKey || event.metaKey || event.shiftKey || event.button !== 0) return; // keep new-tab clicks
      event.preventDefault();
      title.textContent = a.title;
      body.textContent = "Loading…";
      dlg.showModal();
      fetch(a.href, { credentials: "same-origin", headers: { Accept: "application/json" } })
        .then(function (r) { return r.ok ? r.json() : r.text().then(function (t) { throw new Error(t.trim() || "HTTP " + r.status); }); })
        .then(function (d) { body.textContent = JSON.stringify(d, null, 2); })
        .catch(function (e) { body.textContent = "Could not load policy: " + e.message; });
    });
  });
})();

// Creating jobs and rescanning mounts can take a while on large trees.
(function () {
  document.querySelectorAll("form[action$='/api/admin/slm/plans'], form[action$='/rescan']").forEach(function (form) {
    const button = form.querySelector("button[type=submit]");
    const label = button.textContent;
    form.addEventListener("submit", function () {
      button.disabled = true;
      button.textContent = form.getAttribute("action").endsWith("/rescan") ? "Rescanning…" : "Running…";
      button.title = button.textContent;
      button.classList.add("busy");
    });
    // Back navigation can restore the page as it was left.
    window.addEventListener("pageshow", function (event) {
      if (!event.persisted) return;
      button.disabled = false;
      button.textContent = label;
      button.removeAttribute("title");
      button.classList.remove("busy");
    });
  });
})();

// The Performance tab reloads its figures while the page is visible.
(function () {
  const panel = document.getElementById("perf");
  if (!panel) return;
  let loading = false;
  setInterval(function () {
    if (document.hidden || loading) return;
    loading = true;
    fetch(panel.dataset.src, { credentials: "same-origin" }).then(function (response) {
      // Signed out or no longer an admin: reload, which shows the right page.
      if (response.status === 403) { window.location.reload(); return null; }
      return response.ok ? response.text() : null;
    }).then(function (html) {
      if (html) panel.innerHTML = html;
    }).catch(function () {}).then(function () { loading = false; });
  }, 5000);
})();

// Acknowledge one or all shown Performance errors without navigating away from the list.
(function () {
  document.addEventListener("submit", function (event) {
    const form = event.target.closest("form[data-ack-perf-error]");
    if (!form) return;
    event.preventDefault();
    const button = form.querySelector("button[type=submit]");
    if (!button || button.disabled) return;
    const label = button.textContent;
    button.disabled = true;
    button.textContent = "Acknowledging…";
    fetch(form.action, {
      method: "POST",
      body: new URLSearchParams(new FormData(form)),
      credentials: "same-origin",
      headers: { "Content-Type": "application/x-www-form-urlencoded" }
    }).then(function (response) {
      if (response.status === 403) { window.location.reload(); return null; }
      if (!response.ok) return response.text().then(function (message) { throw new Error(message); });
      return response.text();
    }).then(function (html) {
      if (html === null) return; // "" means no errors are left
      const current = document.querySelector("[data-perf-errors]");
      const refreshed = new DOMParser().parseFromString(html, "text/html").querySelector("[data-perf-errors]");
      if (current && refreshed) current.replaceWith(refreshed);
      else if (current) current.remove();
      else if (refreshed) document.querySelector("#perf")?.append(refreshed);
    }).catch(function () {
      button.disabled = false;
      button.textContent = label;
    });
  });
})();

// Progress and status of running policy jobs, and of "Rescan all mounts", reload while the page is visible.
// Only those spans are replaced, so open error lists and row controls stay as they are.
(function () {
  const running = function () {
    // The server marks what is still being worked on; the mark is replaced with the badge on every reload.
    return document.querySelector("[data-job-status] [data-active]") !== null;
  };
  let loading = false;
  setInterval(function () {
    if (document.hidden || loading || !running()) return;
    loading = true;
    fetch(window.location.href, { credentials: "same-origin" }).then(function (response) {
      if (response.status === 403) { window.location.reload(); return null; }
      return response.ok ? response.text() : null;
    }).then(function (html) {
      if (!html) return;
      const fresh = new DOMParser().parseFromString(html, "text/html");
      document.querySelectorAll("[data-job-progress], [data-job-status]").forEach(function (el) {
        const key = el.hasAttribute("data-job-progress") ? "data-job-progress" : "data-job-status";
        const next = fresh.querySelector("[" + key + '="' + el.getAttribute(key) + '"]');
        if (next) el.innerHTML = next.innerHTML;
      });
    }).catch(function () {}).then(function () { loading = false; });
  }, 5000);
})();

(function () {
  const bar = document.querySelector("#tier-bar");
  if (!bar) return;
  const list = document.querySelector("#tier-page");
  const count = document.querySelector("#tier-count");
  const buttons = Array.from(bar.querySelectorAll("[data-tier-action]"));
  // Both outlive the page shown: the selected copy ids, and why the last action failed for one.
  const selected = new Set();
  const failures = new Map();
  let busy = false;
  let loads = 0;
  const picks = function () { return Array.from(list.querySelectorAll(".tier-pick")); };
  const result = function (pick) { return pick.closest("tr").querySelector("[data-tier-result]"); };
  function refresh() {
    const all = list.querySelector("#tier-select-all");
    const open = picks().filter(function (p) { return !p.disabled; });
    const n = open.filter(function (p) { return p.checked; }).length;
    all.checked = n > 0 && n === open.length;
    all.indeterminate = n > 0 && n < open.length;
    all.disabled = busy || open.length === 0;
    all.title = open.length === 0 ? "There is no tier copy on this page to select." : "Selects the tier copies on this page only.";
    buttons.forEach(function (b) {
      b.disabled = busy || selected.size === 0;
      b.title = busy ? "Wait for the running action." : selected.size === 0 ? "Select a tier copy first." : "";
    });
    if (!busy) count.textContent = selected.size + " selected";
  }
  function paint() {
    picks().forEach(function (p) {
      const id = Number(p.value);
      p.checked = selected.has(id);
      if (failures.has(id)) result(p).textContent = failures.get(id);
    });
    refresh();
  }
  // Another page replaces the list only, so the selection stays.
  function show(url) {
    const load = ++loads;
    fetch(url, { credentials: "same-origin" }).then(function (response) {
      if (!response.ok) throw new Error();
      return response.text();
    }).then(function (html) {
      if (load !== loads) return;
      const fresh = new DOMParser().parseFromString(html, "text/html");
      const next = fresh.querySelector("#tier-page");
      // Nothing quarantined any more, or signed out.
      if (!next) { window.location.assign(url); return; }
      list.replaceChildren(...next.childNodes);
      document.querySelector("#tier-range").textContent = fresh.querySelector("#tier-range").textContent;
      window.history.replaceState(null, "", url);
      paint();
      const current = list.querySelector('.pager [aria-current="page"]');
      if (current) { current.tabIndex = -1; current.focus(); }
    }).catch(function () {
      if (load === loads) count.textContent = "Could not load the page. " + selected.size + " still selected.";
    });
  }
  list.addEventListener("click", function (event) {
    const link = event.target.closest(".pager a");
    if (!link || event.button !== 0 || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    show(link.href);
  });
  list.addEventListener("change", function (event) {
    const box = event.target;
    const changed = box.id === "tier-select-all" ? picks().filter(function (p) { return !p.disabled; }) : box.matches(".tier-pick") ? [box] : [];
    changed.forEach(function (p) {
      p.checked = box.checked;
      if (box.checked) selected.add(Number(p.value)); else selected.delete(Number(p.value));
    });
    refresh();
  });
  // One request takes a limited number of ids; small batches also show progress.
  async function run(action) {
    const ids = Array.from(selected);
    if (action === "discard" && !window.confirm("Discard the tier copy of " + ids.length + " selected file(s), including those on other pages? The copy will be removed and this cannot be undone. A file that is no longer on its source storage is then lost, also for synced devices.")) return;
    busy = true;
    refresh();
    let failed = 0;
    try {
      for (let i = 0; i < ids.length; i += 50) {
        count.textContent = (action === "restore" ? "Restoring " : "Discarding ") + ids.length + " file(s), " + i + " finished…";
        const response = await fetch(bar.dataset.url + action, {
          method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
          body: JSON.stringify(ids.slice(i, i + 50))
        });
        if (!response.ok) throw new Error(await response.text());
        (await response.json()).forEach(function (r) {
          const pick = picks().find(function (p) { return Number(p.value) === r.id; });
          if (r.ok) {
            selected.delete(r.id);
            failures.delete(r.id);
          } else {
            failures.set(r.id, r.error);
            failed++;
          }
          if (!pick) return;
          result(pick).textContent = r.ok ? (action === "restore" ? "Restored." : "Discarded.") : r.error;
          if (r.ok) { pick.checked = false; pick.disabled = true; pick.title = "Done: reload to update the list."; }
        });
      }
      if (!failed) { window.location.reload(); return; }
      busy = false;
      refresh();
      count.textContent = failed + " of " + ids.length + " failed and stay selected: see the rows.";
    } catch (error) {
      busy = false;
      refresh();
      count.textContent = error.message || "The request failed. Reload to see the current list.";
    }
  }
  buttons.forEach(function (button) {
    button.addEventListener("click", function () { run(button.dataset.tierAction); });
  });
  paint();
})();
