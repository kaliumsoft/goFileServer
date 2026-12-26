"use strict";

const manager = document.querySelector("[data-file-manager]");
const statusMessage = document.querySelector("#status");
const errorMessage = document.querySelector("#file-error");
const progress = document.querySelector("#upload-progress");
const uploadInput = document.querySelector("#upload-input");
const folderInput = document.querySelector("#upload-folder-input");
const nameDialog = document.querySelector("#name-dialog");
const nameInput = document.querySelector("#item-name");
const nameError = document.querySelector("#name-error");
const deleteDialog = document.querySelector("#delete-dialog");
const deleteError = document.querySelector("#delete-error");
const moveDialog = document.querySelector("#move-dialog");
const moveDest = document.querySelector("#move-dest");
const moveError = document.querySelector("#move-error");
let selectedRow = null;
let targets = []; // rows the open move or delete dialog acts on
let deleteAll = false; // the open delete dialog acts on every item of the folder (a server job)

// Selection bookkeeping for the dialogs; the checkboxes themselves are handled in the file list block below.
const selectionKey = () => `sel:${manager.dataset.viewPath}`;
const writeSelectionClear = () => sessionStorage.removeItem(selectionKey());
const forgetSelected = path => {
  const s = JSON.parse(sessionStorage.getItem(selectionKey()) || '{"items":{},"all":false}');
  delete s.items[path];
  sessionStorage.setItem(selectionKey(), JSON.stringify(s));
};
let busy = false;

function showError(element, message) {
  element.textContent = message;
  element.hidden = false;
}

function setBusy(value, message = "") {
  busy = value;
  manager.setAttribute("aria-busy", String(value));
  manager.querySelectorAll("button").forEach(button => { button.disabled = value; });
  // The filter loads another page, which would cut off what is running.
  const filter = document.querySelector("#filter");
  filter.disabled = value;
  filter.title = value ? "Filtering reloads the page. Wait until this operation is finished." : "";
  statusMessage.textContent = message;
}

async function request(method, url, headers = {}, body) {
  let response;
  try {
    response = await fetch(url, { method, headers, body, credentials: "same-origin" });
  } catch {
    throw new Error("Connection lost. Check your connection and try again.");
  }
  if (response.ok) return;
  const reason = response.status === 403 ? (await response.text()).split(": ").slice(1).join(": ").trim() : "";
  if (reason) throw new Error(`Not allowed: ${reason}.`);
  const messages = {
    400: "The server could not accept this name or file.",
    401: "Your session expired. Refresh this page to log in again.",
    403: "You do not have permission to change this item, or the name is reserved.",
    404: "This item no longer exists. Refresh the folder.",
    405: "A file or folder with this name already exists.",
    409: "The folder changed. Refresh and try again.",
    412: "An item with this name already exists, or this item changed. Refresh and try again.",
    413: "This file is too large for the server.",
    507: "The server does not have enough storage space."
  };
  const error = new Error(messages[response.status] || `The operation failed (${response.status}). Please try again.`);
  error.status = response.status;
  throw error;
}

function childURL(name) {
  return manager.dataset.davUrl + encodeURIComponent(name);
}

function validName(name) {
  return name !== "." && name !== ".." && name.length > 0 &&
    !/[\/\\\0]/.test(name) && new TextEncoder().encode(name).length <= 255;
}

const davPath = rel => manager.dataset.davUrl + rel.split("/").map(encodeURIComponent).join("/");

function askUploadConflict(rel) {
  const dialog = document.querySelector("#upload-conflict");
  document.querySelector("#upload-conflict-path").textContent = rel;
  dialog.returnValue = "cancel";
  return new Promise(resolve => {
    dialog.addEventListener("close", () => resolve(dialog.returnValue), { once: true });
    dialog.showModal();
  });
}

// items: [{file, rel}] with rel the path under the current folder; folders are created first (an existing folder is fine).
async function uploadItems(items) {
  if (busy || items.length === 0) return;
  if (!items.every(item => item.rel.split("/").every(validName))) {
    showError(errorMessage, "A file or folder name is not allowed.");
    return;
  }
  errorMessage.hidden = true;
  progress.max = items.length;
  progress.value = 0;
  progress.hidden = false;
  setBusy(true);
  let completed = 0;
  let skipped = 0;
  let conflict;
  let currentName = "";
  try {
    const dirs = new Set();
    for (const { rel } of items) {
      const parts = rel.split("/").slice(0, -1);
      parts.forEach((_, i) => dirs.add(parts.slice(0, i + 1).join("/")));
    }
    for (const dir of [...dirs].sort((a, b) => a.split("/").length - b.split("/").length)) {
      currentName = dir;
      const response = await fetch(davPath(dir), { method: "MKCOL", credentials: "same-origin" });
      if (!response.ok && response.status !== 405) await request("MKCOL", davPath(dir));
    }
    for (const { file, rel } of items) {
      currentName = rel;
      statusMessage.textContent = `Uploading ${completed + skipped + 1} of ${items.length} (${skipped} skipped): ${rel}`;
      const url = davPath(rel);
      const headers = { "X-OC-MTime": String(Math.floor(file.lastModified / 1000)) };
      // Avoid sending large files again. Conditional PUT still protects against races.
      if (conflict === "skip" && (await fetch(url, { method: "HEAD", cache: "no-store" })).ok) {
        progress.value = completed + ++skipped;
        continue;
      }
      try {
        await request("PUT", url, conflict === "overwrite" ? headers : { ...headers, "If-None-Match": "*" }, file);
        completed++;
      } catch (error) {
        if (error.status !== 412 || conflict === "overwrite") throw error;
        conflict ??= await askUploadConflict(rel);
        if (conflict === "skip") {
          skipped++;
        } else if (conflict === "overwrite") {
          await request("PUT", url, headers, file);
          completed++;
        } else {
          if (completed) window.location.reload();
          return;
        }
      }
      progress.value = completed + skipped;
    }
    window.location.reload();
  } catch (error) {
    showError(errorMessage, `Uploaded ${completed} of ${items.length} files. Skipped ${skipped}. ${currentName}: ${error.message} Refresh to view changes.`);
  } finally {
    setBusy(false);
    progress.hidden = true;
    uploadInput.value = "";
    folderInput.value = "";
  }
}

document.querySelector("#upload-button").addEventListener("click", () => uploadInput.click());
document.querySelector("#upload-folder-button").addEventListener("click", () => folderInput.click());
uploadInput.addEventListener("change", () => uploadItems(Array.from(uploadInput.files).map(file => ({ file, rel: file.name }))));
folderInput.addEventListener("change", () => uploadItems(Array.from(folderInput.files).map(file => ({ file, rel: file.webkitRelativePath }))));

// Drag and drop: files and whole folders (webkitGetAsEntry walks the folder tree).
async function entryFiles(entry, prefix, out) {
  if (entry.isFile) {
    out.push({ file: await new Promise((resolve, reject) => entry.file(resolve, reject)), rel: prefix + entry.name });
    return;
  }
  const reader = entry.createReader();
  for (;;) {
    const batch = await new Promise((resolve, reject) => reader.readEntries(resolve, reject));
    if (batch.length === 0) break;
    for (const child of batch) await entryFiles(child, `${prefix}${entry.name}/`, out);
  }
}

const dropZone = document.querySelector(".file-panel");
["dragenter", "dragover"].forEach(type => dropZone.addEventListener(type, event => {
  if (![...event.dataTransfer.types].includes("Files")) return;
  event.preventDefault();
  dropZone.classList.add("dropping");
}));
["dragleave", "drop"].forEach(type => dropZone.addEventListener(type, () => dropZone.classList.remove("dropping")));
dropZone.addEventListener("drop", async event => {
  if (![...event.dataTransfer.types].includes("Files")) return;
  event.preventDefault();
  const entries = [...event.dataTransfer.items].map(item => item.webkitGetAsEntry?.()).filter(Boolean);
  const items = [];
  try {
    for (const entry of entries) await entryFiles(entry, "", items);
  } catch {
    showError(errorMessage, "Could not read the dropped items.");
    return;
  }
  uploadItems(items);
});

function openNameDialog(row) {
  selectedRow = row;
  nameError.hidden = true;
  document.querySelector("#name-title").textContent = row ? "Rename item" : "New folder";
  document.querySelector("#name-submit").textContent = row ? "Save name" : "Create folder";
  nameInput.value = row ? row.dataset.name : "";
  nameDialog.showModal();
  nameInput.focus();
  nameInput.select();
}

document.querySelector("#new-folder").addEventListener("click", () => openNameDialog(null));
document.querySelector("#file-list")?.addEventListener("click", event => {
  const button = event.target.closest("button[data-action]");
  if (!button || busy) return;
  const row = button.closest("[data-file]");
  if (button.dataset.action === "rename") {
    openNameDialog(row);
  } else if (button.dataset.action === "favorite") {
    toggleFavorite(row);
  } else if (button.dataset.action === "preview") {
    openPreview(row);
  } else if (button.dataset.action === "info") {
    openInfo(row);
  } else if (button.dataset.action === "share") {
    document.querySelector("#share-title").textContent = `Share “${row.dataset.name}”`;
    document.querySelector("#share-path").value = row.dataset.path;
    document.querySelector("#share-dialog").showModal();
    document.querySelector("#share-type").focus();
  } else if (button.dataset.action === "move") {
    openMoveDialog([row]);
  } else {
    openDeleteDialog([row]);
  }
});

async function openInfo(row) {
  const body = document.querySelector("#info-body");
  const show = pairs => body.replaceChildren(...pairs.flatMap(([label, value]) => {
    const term = document.createElement("dt");
    const detail = document.createElement("dd");
    term.textContent = label;
    detail.textContent = value;
    return [term, detail];
  }));
  document.querySelector("#info-title").textContent = row.dataset.name;
  show([["Loading", "…"]]);
  document.querySelector("#info-dialog").showModal();
  try {
    const response = await fetch(`${manager.dataset.infoUrl}?path=${encodeURIComponent(row.dataset.path)}`, { credentials: "same-origin" });
    if (!response.ok) throw new Error(response.status);
    show(await response.json());
  } catch {
    show([["Error", "Could not load the information."]]);
  }
}

// The Versions link opens a dialog; without JavaScript it opens the versions page.
const versionsDialog = document.querySelector("#versions-dialog");
let versionsChanged = false;
document.querySelector("#file-list")?.addEventListener("click", event => {
  const link = event.target.closest("a[data-versions]");
  if (!link) return;
  event.preventDefault();
  const row = link.closest("[data-file]");
  document.querySelector("#versions-title").textContent = `Versions of “${row.dataset.name}”`;
  document.querySelector("#versions-body").replaceChildren();
  versionsDialog.showModal();
  showVersions(row.dataset.path);
});
versionsDialog.addEventListener("close", () => { // a restore changed the file's size and time
  if (versionsChanged) window.location.reload();
});

async function showVersions(path, done = "") {
  const status = document.querySelector("#versions-status");
  const body = document.querySelector("#versions-body");
  const base = manager.dataset.versionsUrl;
  status.textContent = "Loading…";
  try {
    const response = await fetch(`${base}/list?path=${encodeURIComponent(path)}`, { credentials: "same-origin" });
    if (!response.ok) throw new Error(await response.text());
    const versions = await response.json();
    status.textContent = versions.length ? done : `${done} No older versions. A version is kept each time the file is overwritten.`.trim();
    body.replaceChildren(...versions.map(version => {
      const row = document.createElement("tr");
      const cell = text => Object.assign(document.createElement("td"), { textContent: text });
      const download = Object.assign(document.createElement("a"), { className: "button quiet", textContent: "Download", href: `${base}/download?path=${encodeURIComponent(path)}&version=${version.id}` });
      const act = (label, action, className, question) => {
        const button = Object.assign(document.createElement("button"), { type: "button", className, textContent: label });
        button.addEventListener("click", async () => {
          if (question && !window.confirm(question)) return;
          button.disabled = true;
          const reply = await fetch(`${base}/${action}`, {
            method: "POST", credentials: "same-origin", headers: { "Accept": "application/json" },
            body: new URLSearchParams({ path, version: version.id })
          });
          if (!reply.ok) {
            status.textContent = `${label} failed: ${(await reply.text()).trim()}`;
            button.disabled = false;
            return;
          }
          if (action === "restore") versionsChanged = true;
          showVersions(path, action === "restore" ? "Version restored." : "Version deleted.");
        });
        return button;
      };
      const actions = document.createElement("td");
      const remove = act("Delete", "delete", "quiet", `Delete the version of ${version.saved}? This cannot be undone.`);
      if (version.keep) Object.assign(remove, { disabled: true, title: version.keep });
      actions.append(download, act("Restore", "restore", "quiet"), remove);
      row.append(cell(version.saved), cell(version.size), actions);
      return row;
    }));
  } catch (error) {
    status.textContent = `Could not load the versions. ${error.message}`.trim();
  }
}

function openDeleteAll() {
  deleteAll = true;
  targets = [];
  deleteError.hidden = true;
  document.querySelector("#delete-description").textContent = `Delete all ${manager.dataset.total} items in this folder${manager.dataset.query ? " matching the filter" : ""} and everything inside them? They go to the trash.`;
  deleteDialog.showModal();
  deleteDialog.querySelector("[data-close]").focus();
}

function openDeleteDialog(rows) {
  deleteAll = false;
  targets = rows;
  deleteError.hidden = true;
  document.querySelector("#delete-description").textContent = rows.length > 1
    ? `Delete ${rows.length} items and everything inside any folders? They go to the trash.`
    : rows[0].dataset.directory === "true"
      ? `Delete “${rows[0].dataset.name}” and everything inside it? It goes to the trash.`
      : `Delete “${rows[0].dataset.name}”? It goes to the trash.`;
  deleteDialog.showModal();
  deleteDialog.querySelector("[data-close]").focus();
}

function openMoveDialog(rows) {
  targets = rows;
  moveError.hidden = true;
  moveWhat.textContent = rows.length === 1 ? rows[0].dataset.name : `${rows.length} items`;
  // Mounts, group folders, shares and read-only items cannot be moved, only copied.
  const blocked = rows.filter(row => row.hasAttribute("data-nomove"));
  const moveRadio = moveDialog.querySelector("[name=op][value=MOVE]");
  moveRadio.disabled = blocked.length > 0;
  moveRadio.closest("label").title = blocked.length ? `${blocked.map(row => row.dataset.name).join(", ")} cannot be moved (shared, mounted or read-only). Copy it instead.` : "";
  moveDialog.querySelector("[name=op][value=" + (blocked.length ? "COPY" : "MOVE") + "]").checked = true;
  moveDialog.showModal();
  showFolders("");
}

manager.querySelectorAll("[data-close]").forEach(button => {
  button.addEventListener("click", () => button.closest("dialog").close());
});

document.querySelector("#name-form").addEventListener("submit", async event => {
  event.preventDefault();
  if (busy) return;
  const name = nameInput.value;
  if (!validName(name)) {
    showError(nameError, "Use a name of 1–255 bytes without slashes. The names . and .. are not allowed.");
    return;
  }
  if (selectedRow && name === selectedRow.dataset.name) {
    nameDialog.close();
    return;
  }
  nameError.hidden = true;
  setBusy(true, selectedRow ? "Renaming item…" : "Creating folder…");
  try {
    if (selectedRow) {
      await request("MOVE", selectedRow.dataset.url, {
        "Destination": new URL(childURL(name), window.location.origin).href,
        "Overwrite": "F",
        "If-Match": `"${selectedRow.dataset.etag}"`
      });
    } else {
      await request("MKCOL", childURL(name));
    }
    window.location.reload();
  } catch (error) {
    showError(nameError, error.message);
  } finally {
    setBusy(false);
  }
});

document.querySelector("#delete-form").addEventListener("submit", async event => {
  event.preventDefault();
  if (busy) return;
  if (deleteAll) {
    deleteError.hidden = true;
    setBusy(true, "Starting…");
    try {
      const response = await fetch(document.querySelector("#jobs").dataset.url, {
        method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ op: "delete", all: true, dest: manager.dataset.viewPath, q: manager.dataset.query, conflict: "skip" }),
      });
      if (!response.ok) throw new Error(await response.text());
      writeSelectionClear();
      deleteDialog.close();
      window.dispatchEvent(new Event("jobs-changed")); // the header banner shows progress
    } catch (error) {
      showError(deleteError, error.message);
    } finally {
      setBusy(false);
    }
    return;
  }
  if (targets.length === 0) return;
  deleteError.hidden = true;
  setBusy(true, "Deleting…");
  let done = 0;
  try {
    for (const row of targets) {
      await request("DELETE", row.dataset.url, { "If-Match": `"${row.dataset.etag}"` });
      done++;
      forgetSelected(row.dataset.path);
    }
    window.location.reload();
  } catch (error) {
    showError(deleteError, `Deleted ${done} of ${targets.length}. ${error.message}`);
  } finally {
    setBusy(false);
  }
});

document.querySelector("#move-form").addEventListener("submit", async event => {
  event.preventDefault();
  if (busy || targets.length === 0) return;
  // A name typed in the new-folder box is used: the folder is created first and becomes the destination.
  if (!moveNewRow.hidden && moveNewName.value.trim() && !(await createPendingFolder())) return;
  const folders = normalizeDest(moveDest.value).split("/").filter(Boolean);
  if (!folders.every(validName)) {
    showError(moveError, "That folder path is not valid.");
    return;
  }
  const op = new FormData(event.target).get("op");
  moveError.hidden = true;
  setBusy(true, "Starting…");
  try {
    const response = await fetch(document.querySelector("#jobs").dataset.url, {
      method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ op: op === "COPY" ? "copy" : "move", dest: folders.join("/"), paths: targets.map(row => row.dataset.path), conflict: moveConflict.hidden ? "skip" : new FormData(event.target).get("conflict") })
    });
    if (response.status === 507) throw new Error(await response.text());
    if (!response.ok) throw new Error(`Could not start the transfer (${response.status}).`);
    moveDialog.close();
    targets.forEach(row => forgetSelected(row.dataset.path));
    window.dispatchEvent(new Event("jobs-changed")); // the header banner takes over from here
  } catch (error) {
    showError(moveError, error.message);
  } finally {
    setBusy(false);
  }
});

// Folder picker: breadcrumb bar plus the contents of the current folder over DAV. Folders open on click; files are dimmed.
const moveList = document.querySelector("#move-list");
const moveCrumbs = document.querySelector("#move-crumbs");
const moveGo = document.querySelector("#move-go");
const moveWhat = document.querySelector("#move-what");
const moveNew = document.querySelector("#move-new");
const moveNewName = document.querySelector("#move-newname");
const moveOp = () => new FormData(moveDialog.querySelector("form")).get("op");

// Accepts "Docs/2026", "/Docs/2026", "Home/Docs/2026", or a WebDAV path or URL (…/remote.php/dav/files/<user>/Docs/2026).
function normalizeDest(value) {
  value = "/" + value.trim();
  const dav = value.indexOf("/remote.php/dav/files/");
  if (dav >= 0) { // a WebDAV path or URL: drop everything up to and including the user name
    return value.slice(dav).split("/").filter(Boolean).slice(4).map(p => { try { return decodeURIComponent(p); } catch { return p; } }).join("/");
  }
  const parts = value.split("/").filter(Boolean);
  if (parts[0] === "Home") parts.shift();
  return parts.join("/");
}

function updateMoveButton() {
  const n = targets.length;
  const where = moveDest.value ? moveDest.value.split("/").pop() : "Home";
  moveGo.textContent = `${moveOp() === "COPY" ? "Copy" : "Move"} ${n > 1 ? n + " items " : ""}to ${where}`;
}

function renderCrumbs(folder) {
  const parts = folder ? folder.split("/") : [];
  const items = [];
  ["Home", ...parts].forEach((name, i) => {
    if (i) { const sep = document.createElement("span"); sep.textContent = "›"; sep.setAttribute("aria-hidden", "true"); items.push(sep); }
    const button = document.createElement("button");
    button.type = "button";
    button.className = "quiet small";
    button.textContent = name;
    if (i === parts.length) button.setAttribute("aria-current", "location");
    button.addEventListener("click", () => showFolders(parts.slice(0, i).join("/")));
    items.push(button);
  });
  moveCrumbs.replaceChildren(...items);
}

async function showFolders(folder) {
  moveDest.value = folder;
  moveNewRow.hidden = true;
  renderCrumbs(folder);
  updateMoveButton();
  const folders = [], fileItems = [];
  destNames = new Map();
  try {
    const response = await fetch(manager.dataset.davRoot + folder.split("/").filter(Boolean).map(encodeURIComponent).join("/") + (folder ? "/" : ""), {
      method: "PROPFIND", credentials: "same-origin", headers: { "Depth": "1" },
      body: '<?xml version="1.0"?><d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/></d:prop></d:propfind>'
    });
    if (response.ok || response.status === 207) {
      const xml = new DOMParser().parseFromString(await response.text(), "application/xml");
      const self = decodeURIComponent(new URL(response.url).pathname).replace(/\/+$/, "");
      for (const node of xml.getElementsByTagNameNS("DAV:", "response")) {
        const href = decodeURIComponent(node.getElementsByTagNameNS("DAV:", "href")[0].textContent).replace(/\/+$/, "");
        if (href === self) continue;
        const name = href.split("/").pop();
        const li = document.createElement("li");
        destNames.set(name, node.getElementsByTagNameNS("DAV:", "collection").length > 0);
        if (node.getElementsByTagNameNS("DAV:", "collection").length) {
          const button = document.createElement("button");
          button.type = "button";
          button.className = "quiet";
          button.textContent = `📁 ${name}`;
          button.addEventListener("click", () => showFolders(folder ? `${folder}/${name}` : name));
          li.append(button);
          folders.push(li);
        } else { // files are shown for orientation only; a destination must be a folder
          li.className = "muted";
          li.textContent = `📄 ${name}`;
          fileItems.push(li);
        }
      }
    }
  } catch { /* the pasted path still works */ }
  if (!folders.length && !fileItems.length) {
    const li = document.createElement("li");
    li.className = "muted";
    li.textContent = "This folder is empty.";
    fileItems.push(li);
  }
  moveList.replaceChildren(...folders, ...fileItems);
  showConflicts();
}

// Names already present in the folder being browsed (name -> is a folder), filled by showFolders.
let destNames = new Map();
const moveConflict = document.querySelector("#move-conflict");
function showConflicts() {
  const clashes = targets.filter(row => destNames.has(row.dataset.name));
  moveConflict.hidden = clashes.length === 0;
  if (!clashes.length) return;
  const names = clashes.slice(0, 3).map(row => row.dataset.name).join(", ") + (clashes.length > 3 ? ` and ${clashes.length - 3} more` : "");
  document.querySelector("#move-conflict-text").textContent =
    `${clashes.length} of ${targets.length} item${targets.length === 1 ? "" : "s"} already exist${clashes.length === 1 ? "s" : ""} in this folder: ${names}. What should happen to ${clashes.length === 1 ? "it" : "them"}?`;
  const noReplace = clashes.some(row => destNames.get(row.dataset.name)); // a folder is never replaced
  document.querySelector("#move-replace").hidden = noReplace;
  if (noReplace && moveConflict.querySelector("[value=replace]").checked) moveConflict.querySelector("[value=skip]").checked = true;
}

moveDest.addEventListener("keydown", event => {
  if (event.key === "Enter") { event.preventDefault(); showFolders(normalizeDest(moveDest.value)); }
});
moveDest.addEventListener("change", () => showFolders(normalizeDest(moveDest.value)));
moveDialog.querySelectorAll("[name=op]").forEach(radio => radio.addEventListener("change", updateMoveButton));

const moveNewRow = document.querySelector("#move-newrow");
moveNew.addEventListener("click", () => { moveNewRow.hidden = false; moveNewName.value = ""; moveNewName.focus(); });

// Creates the folder typed in the new-folder box inside the folder being browsed and opens it. True when it worked.
async function createPendingFolder() {
  const name = moveNewName.value.trim();
  if (!validName(name)) { showError(moveError, "Use a name of 1–255 bytes without slashes."); moveNewName.focus(); return false; }
  moveError.hidden = true;
  try {
    await request("MKCOL", manager.dataset.davRoot + moveDest.value.split("/").filter(Boolean).concat(name).map(encodeURIComponent).join("/"));
    await showFolders(moveDest.value ? `${moveDest.value}/${name}` : name);
    return true;
  } catch (error) {
    showError(moveError, error.message);
    return false;
  }
}
document.querySelector("#move-create").addEventListener("click", createPendingFolder);
moveNewName.addEventListener("keydown", event => {
  if (event.key === "Escape") { event.stopPropagation(); moveNewRow.hidden = true; return; }
  if (event.key === "Enter") { event.preventDefault(); createPendingFolder(); }
});

// Filter and sort run on the server: the folder page reloads with ?q= and ?sort=. Typing waits briefly first.
const filterInput = document.querySelector("#filter");
let filterTimer;
filterInput.addEventListener("input", () => {
  clearTimeout(filterTimer);
  filterTimer = setTimeout(() => {
    if (busy) return; // set before the operation started
    const url = new URL(window.location.href);
    const q = filterInput.value.trim();
    if (q) url.searchParams.set("q", q); else url.searchParams.delete("q");
    url.searchParams.delete("page");
    if (url.href !== window.location.href) window.location.assign(url.href);
  }, 400);
});

// Selection is kept per folder in sessionStorage, so it survives paging, sorting and reloads. Each item keeps what
// the bulk actions need: name, DAV URL, ETag, view path, folder flag and move flag. "all" means every item of the folder.
const fileList = document.querySelector("#file-list");
if (fileList) {
  const selectKey = `sel:${manager.dataset.viewPath}`;
  const readSelection = () => JSON.parse(sessionStorage.getItem(selectKey) || '{"items":{},"all":false}');
  const writeSelection = s => sessionStorage.setItem(selectKey, JSON.stringify(s));
  const rowItem = row => ({ name: row.dataset.name, url: row.dataset.url, etag: row.dataset.etag, path: row.dataset.path, directory: row.dataset.directory, nomove: row.hasAttribute("data-nomove") });
  const asTarget = item => ({ dataset: { name: item.name, url: item.url, etag: item.etag, path: item.path, directory: item.directory }, hasAttribute: attr => attr === "data-nomove" && item.nomove });
  // Every selected item, on any page, as the dialogs and zip expect them.
  const picked = () => Object.values(readSelection().items).map(asTarget);
  // notify.js adds rows without a checkbox for items still being copied here.
  const rows = () => [...fileList.tBodies[0].rows].filter(row => !row.classList.contains("pending"));
  const bulkBar = document.querySelector("#bulk-bar");
  const selectAll = document.querySelector("#select-all");
  const selectFolder = document.querySelector("#select-folder");
  const bulkDelete = document.querySelector("#bulk-delete");
  const bulkDeleteAll = document.querySelector("#bulk-delete-all");
  const total = Number(manager.dataset.total);
  const refresh = () => {
    const s = readSelection();
    const n = s.all ? total : Object.keys(s.items).length;
    bulkBar.hidden = n === 0;
    document.querySelector("#bulk-count").textContent = s.all ? `All ${total} in this folder selected` : `${n} selected`;
    bulkDelete.hidden = s.all;
    bulkDeleteAll.hidden = !s.all;
    selectFolder.hidden = s.all || total <= rows().length;
    for (const id of ["#bulk-zip", "#bulk-move"]) document.querySelector(id).disabled = s.all;
  };
  // Show the checkboxes of this page from the stored selection.
  const restore = () => {
    const s = readSelection();
    rows().forEach(row => { row.querySelector(".pick").checked = s.all || !!s.items[row.dataset.path]; });
    selectAll.checked = rows().length > 0 && rows().every(row => row.querySelector(".pick").checked);
    refresh();
  };
  // Leaving "all" turns it into an explicit list of what is checked on this page.
  const leaveAll = s => {
    if (!s.all) return;
    s.all = false;
    s.items = {};
    rows().forEach(row => { if (row.querySelector(".pick").checked) s.items[row.dataset.path] = rowItem(row); });
  };
  fileList.addEventListener("change", event => {
    const s = readSelection();
    leaveAll(s);
    if (event.target === selectAll) {
      rows().forEach(row => {
        row.querySelector(".pick").checked = selectAll.checked;
        if (selectAll.checked) s.items[row.dataset.path] = rowItem(row); else delete s.items[row.dataset.path];
      });
    } else if (event.target.classList.contains("pick")) {
      const row = event.target.closest("tr");
      if (event.target.checked) s.items[row.dataset.path] = rowItem(row); else delete s.items[row.dataset.path];
    }
    writeSelection(s);
    restore();
  });
  selectFolder.addEventListener("click", () => { writeSelection({ items: {}, all: true }); restore(); });
  bulkDelete.addEventListener("click", () => { if (!busy) openDeleteDialog(picked()); });
  bulkDeleteAll.addEventListener("click", () => { if (!busy) openDeleteAll(); });
  document.querySelector("#bulk-move").addEventListener("click", () => { if (!busy) openMoveDialog(picked()); });
  document.querySelector("#bulk-zip").addEventListener("click", () => {
    const params = new URLSearchParams({ path: manager.dataset.viewPath });
    picked().forEach(target => params.append("n", target.dataset.name));
    window.location.href = `${manager.dataset.zipUrl}?${params}`;
  });
  restore();
}

// Preview: images, text, audio and video straight from the download URL. Text is fetched (first 512 KiB) and shown with
// textContent, never as HTML. PDFs are not previewed: the download headers sandbox them (CSP), so the browser viewer stays blank.
const previewKinds = {
  image: ["png", "jpg", "jpeg", "gif", "webp", "svg", "bmp", "avif"],
  text: ["txt", "md", "log", "json", "csv", "xml", "yml", "yaml", "ini", "conf", "toml", "go", "py", "js", "ts", "css", "sh", "sql"],
  audio: ["mp3", "ogg", "wav", "m4a", "flac"],
  video: ["mp4", "webm", "mov"],
  pdf: ["pdf"]
};
const kindOf = name => {
  const ext = name.includes(".") ? name.split(".").pop().toLowerCase() : "";
  return Object.keys(previewKinds).find(kind => previewKinds[kind].includes(ext));
};
document.querySelectorAll("#file-list [data-file]").forEach(row => {
  const button = row.querySelector('[data-action="preview"]');
  if (button && kindOf(row.dataset.name)) button.hidden = false;
});

const previewDialog = document.querySelector("#preview-dialog");
const previewBody = document.querySelector("#preview-body");
let previewObjectURL = "";
previewDialog.addEventListener("close", () => { // also stops audio and video
  previewBody.replaceChildren();
  if (previewObjectURL) URL.revokeObjectURL(previewObjectURL);
  previewObjectURL = "";
});
const maxPdfPreview = 50 << 20;
async function openPreview(row) {
  const kind = kindOf(row.dataset.name);
  const url = row.dataset.url;
  document.querySelector("#preview-title").textContent = row.dataset.name;
  const download = document.querySelector("#preview-download");
  download.href = url;
  download.download = row.dataset.name;
  let element;
  if (kind === "text") {
    element = document.createElement("pre");
    try {
      const response = await fetch(url, { credentials: "same-origin", headers: { Range: "bytes=0-524287" } });
      element.textContent = response.ok ? await response.text() : "Could not load this file.";
    } catch {
      element.textContent = "Could not load this file.";
    }
  } else if (kind === "pdf") {
    // Downloads are served with a sandbox CSP that blanks the browser's PDF viewer, so the bytes are re-wrapped as a blob
    // that is explicitly typed application/pdf: the viewer renders it, and it can never be treated as HTML.
    element = document.createElement("iframe");
    element.title = row.dataset.name;
    try {
      const response = await fetch(url, { credentials: "same-origin" });
      if (!response.ok || Number(response.headers.get("Content-Length")) > maxPdfPreview) throw new Error("too big");
      previewObjectURL = URL.createObjectURL(new Blob([await response.arrayBuffer()], { type: "application/pdf" }));
      element.src = previewObjectURL;
    } catch {
      element = document.createElement("p");
      element.textContent = "This PDF is too large to preview here. Use Download.";
    }
  } else {
    element = document.createElement(kind === "image" ? "img" : kind);
    element.src = url;
    if (kind === "image") element.alt = row.dataset.name;
    else element.controls = true;
  }
  previewBody.replaceChildren(element);
  previewDialog.showModal();
}

async function toggleFavorite(row) {
  if (busy) return;
  setBusy(true);
  try {
    await request("POST", `${manager.dataset.favoriteUrl}`, { "Content-Type": "application/x-www-form-urlencoded" }, new URLSearchParams({ path: row.dataset.path }));
    window.location.reload();
  } catch (error) {
    showError(errorMessage, error.message);
  } finally {
    setBusy(false);
  }
}

// Thumbnails: small server-made JPEGs replace the generic icon of png, jpg and gif files; a failure keeps the icon.
document.querySelectorAll("#file-list [data-file]").forEach(row => {
  if (!/\.(png|jpe?g|gif)$/i.test(row.dataset.name)) return;
  const icon = row.querySelector(".file-icon");
  if (!icon) return;
  const img = new Image();
  img.className = "thumb";
  img.alt = "";
  img.src = `${manager.dataset.thumbUrl}?path=${encodeURIComponent(row.dataset.path)}`;
  img.addEventListener("load", () => icon.replaceWith(img));
});
