"use strict";

// Shows the unread-notification count next to the Notifications link.
const link = document.querySelector("#notif-link");
if (link) {
  fetch(link.dataset.countUrl, { credentials: "same-origin" })
    .then(response => (response.ok ? response.json() : null))
    .then(data => {
      if (data && data.n > 0) {
        const badge = document.querySelector("#notif-badge");
        badge.textContent = ` (${data.n})`;
        badge.hidden = false;
      }
    })
    .catch(() => {});
}

// Background transfers: a banner on every page that survives reloads, because the job lives on the server.
const jobsBox = document.querySelector("#jobs");
if (jobsBox) {
  const seenDone = new Set(JSON.parse(sessionStorage.getItem("jobsDone") || "[]"));
  let timer = null, sawRunning = false, reloadDue = false;
  const size = b => { const u = ["B", "KB", "MB", "GB", "TB"]; let i = 0; while (b >= 1024 && i < 4) { b /= 1024; i++; } return b.toFixed(i && b < 10 ? 1 : 0) + " " + u[i]; };
  const mergeText = j => {
    if (j.state === "running") return `Merging ${j.dest}` + (j.files > 0 ? ` · ${j.files_done} of ${j.files} files copied · ${size(j.bytes_done)} of ${size(j.bytes)}` : "…");
    if (j.state === "done") return `Merged ${j.dest}`;
    if (j.state === "cancelled") return `Merge of ${j.dest} cancelled; nothing changed`;
    return `Merge of ${j.dest} failed: ${j.error}`;
  };
  const text = j => {
    if (j.op === "merge") return mergeText(j);
    const verb = j.op === "copy" ? "Copying" : "Moving";
    const to = j.dest || "Home";
    if (j.state === "running") {
      let s = `${verb} ${j.current} → ${to} · item ${Math.min(j.done + 1, j.total)} of ${j.total}`;
      if (j.files > 0) s += ` · ${j.files_done} of ${j.files} files copied, ${j.files - j.files_done} pending · ${size(j.bytes_done)} of ${size(j.bytes)} (${Math.round(100 * j.bytes_done / Math.max(j.bytes, 1))}%)`;
      if (j.op === "move" && j.files > 0 && j.files_done >= j.files) s += " · checking before the originals are deleted";
      if (j.speed > 0) {
        s += ` · ${size(j.speed)}/s`;
        const left = (j.bytes - j.bytes_done) / j.speed;
        if (left >= 1) s += ` · about ${left < 90 ? Math.round(left) + " s" : left < 5400 ? Math.round(left / 60) + " min" : (left / 3600).toFixed(1) + " h"} left`;
      }
      return s;
    }
    if (j.state === "done") return `${j.op === "copy" ? "Copied" : "Moved"} ${j.total} item${j.total === 1 ? "" : "s"}${j.files ? " (" + j.files + " files, " + size(j.bytes) + ")" : ""}${j.skipped ? ", " + j.skipped + " skipped (already existed)" : ""} → ${to}`;
    if (j.state === "cancelled") return `${j.op === "copy" ? "Copy" : "Move"} to ${to} cancelled after ${j.done} of ${j.total} items` + (j.error ? `; ${j.error}` : "");
    return `${j.op === "copy" ? "Copy" : "Move"} to ${to} finished with problems: ${j.error}${j.skipped ? " · " + j.skipped + " skipped (already existed)" : ""}`;
  };
  const render = jobs => {
    jobsBox.replaceChildren(...jobs.map(j => {
      const row = document.createElement("div");
      row.className = "job " + j.state;
      const span = document.createElement("span");
      span.textContent = text(j);
      row.append(span);
      if (j.state === "running") {
        const stop = document.createElement("button");
        stop.type = "button";
        stop.className = "secondary small";
        stop.textContent = "Cancel";
        stop.addEventListener("click", () => { stop.disabled = true; stop.textContent = "Cancelling…"; fetch(jobsBox.dataset.url + "/" + j.id + "/cancel", { method: "POST", credentials: "same-origin" }).then(poll); });
        row.append(stop);
      } else {
        const close = document.createElement("button");
        close.type = "button";
        close.className = "quiet small";
        close.textContent = "Dismiss";
        close.addEventListener("click", () => { fetch(jobsBox.dataset.url + "/" + j.id + "/dismiss", { method: "POST", credentials: "same-origin" }).then(poll); });
        row.append(close);
      }
      return row;
    }));
    jobsBox.hidden = jobs.length === 0;
    showPending(jobs);
  };
  // On the destination folder's page: rows for the items still being copied (they only appear in the list once finished).
  const manager = document.querySelector("[data-file-manager]");
  const lastDone = {};
  // A reload would cut off what the file manager is doing, or wipe the message of a failed upload.
  const busy = () => manager?.getAttribute("aria-busy") === "true";
  const mayReload = () => !busy() && document.querySelector("#file-error")?.hidden !== false;
  const showPending = jobs => {
    if (!manager) return;
    document.querySelectorAll("tr.pending").forEach(r => r.remove());
    const body = document.querySelector("#file-list tbody");
    const here = (manager.dataset.viewPath || "").replace(/^\/+|\/+$/g, "");
    for (const j of jobs.filter(j => j.state === "running" && j.dest === here)) {
      // Show finished items, but at most every 30 s: a job of many items must not reload the page for each one.
      if (lastDone[j.id] !== undefined && j.done > lastDone[j.id] && performance.now() > 30000 && mayReload()) { window.location.reload(); return; }
      if (lastDone[j.id] === undefined) lastDone[j.id] = j.done;
      j.items.slice(j.done).forEach((name, i) => {
        const tr = document.createElement("tr");
        tr.className = "pending";
        const td = document.createElement("td");
        td.colSpan = 6;
        td.textContent = `${name} — ` + (i ? "waiting" : `${j.op === "copy" ? "copying" : "moving"}` + (j.files ? `: ${j.files_done} of ${j.files} files, ${size(j.bytes_done)} of ${size(j.bytes)}` : "…")) + " (not counted in your usage until it finishes)";
        tr.append(td);
        body.append(tr);
      });
    }
  };
  const poll = () => {
    clearTimeout(timer);
    fetch(jobsBox.dataset.url, { credentials: "same-origin" })
      .then(r => (r.ok ? r.json() : []))
      .then(jobs => {
        render(jobs);
        const running = jobs.some(j => j.state === "running");
        const fresh = jobs.filter(j => j.state !== "running" && !seenDone.has(j.id));
        fresh.forEach(j => seenDone.add(j.id));
        sessionStorage.setItem("jobsDone", JSON.stringify([...seenDone]));
        // A job that finished while this page was open (or just before it loaded) changes the file list: reload once,
        // at a later poll if the file manager is busy now.
        if (fresh.length && manager && sawRunning) reloadDue = true;
        if (reloadDue && mayReload()) { window.location.reload(); return; }
        sawRunning = sawRunning || running;
        if (running || (reloadDue && busy())) timer = setTimeout(poll, 2000);
      })
      .catch(() => { timer = setTimeout(poll, 10000); });
  };
  window.addEventListener("jobs-changed", () => { sawRunning = true; poll(); });
  poll();
}
