"use strict";
const $ = (id) => document.getElementById(id);
const all = (selector) => document.querySelectorAll(selector);
let settings, currentView, toastTimer, polling;
let discovery = { kind: "popular" };
let generation = 0;

function node(tag, className = "", text = "") {
  const el = document.createElement(tag);
  el.className = className;
  el.textContent = text;
  return el;
}
function icon(name) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  const use = document.createElementNS(ns, "use");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true");
  use.setAttribute("href", "#i-" + name);
  svg.append(use);
  return svg;
}
function button(label, action, style = "quiet") {
  const el = node("button", style, label);
  el.type = "button";
  el.onclick = action;
  return el;
}
function toast(message) {
  clearTimeout(toastTimer);
  $("toast").textContent = message;
  $("toast").hidden = false;
  toastTimer = setTimeout(() => ($("toast").hidden = true), 3200);
}
function empty(message, label, action) {
  const el = node("div", "empty", message);
  if (label) el.append(button(label, action));
  return el;
}
async function api(path, method = "GET", body) {
  const res = await fetch("/api/" + path, {
    method,
    headers: {
      ...(body && { "Content-Type": "application/json" }),
      ...(settings && { "X-Book-Host": settings.host }),
    },
    body: JSON.stringify(body),
  });
  if (res.status === 204) return;
  if (settings && [401, 409].includes(res.status)) location.reload();
  if (!res.headers.get("Content-Type")?.includes("application/json"))
    throw new Error("服务异常，请稍后重试");
  const result = await res.json();
  if (!res.ok) {
    const error = new Error(result.error || "请求失败");
    error.status = res.status;
    throw error;
  }
  return result;
}
function message(error) {
  return error instanceof TypeError
    ? "无法连接服务器，请检查网络"
    : error.message;
}
function onSubmit(name, action) {
  const form = $(name + "-form");
  const error = $(name + "-error");
  const submit = form.querySelector("[type=submit]");
  form.onsubmit = async (event) => {
    event.preventDefault();
    if (submit.disabled) return;
    error.textContent = "";
    submit.disabled = true;
    try {
      await action();
    } catch (e) {
      error.textContent = message(e);
    } finally {
      submit.disabled = false;
    }
  };
}
function applySettings(value, accountChanged = false) {
  const hostChanged = settings && settings.host !== value.host;
  settings = value;
  if (hostChanged) {
    $("account-dialog").close();
    $("host-dialog").close();
  }
  if (hostChanged || accountChanged) {
    $("book-dialog").close();
    for (const view of Object.keys(lists)) {
      // Preserve a batch when logging in, but never carry it to another host.
      if (!hostChanged && value.loggedIn && selection?.view === view) continue;
      if (currentView === view) loadBooks(view);
      else clearList(view);
    }
  }
  $("current-folder").textContent = "/" + settings.folder;
  $("mirror").textContent = settings.host;
  $("account-label").textContent = settings.loggedIn ? "已登录" : "未登录";
  $("account-action").textContent = settings.loggedIn ? "退出登录" : "登录";
}
async function openApp() {
  $("access").hidden = false;
  try {
    applySettings(await api("settings"));
  } catch (e) {
    if (e.status !== 401) $("access-error").textContent = message(e);
    return;
  }
  $("access-form").reset();
  $("access").hidden = true;
  $("toolbar").hidden = $("workspace").hidden = false;
  navigate();
  if (currentView !== "downloads") refreshTasks();
}
onSubmit("access", async () => {
  await api("access", "POST", { password: $("access-password").value });
  await openApp();
});
$("lock").onclick = async () => {
  try {
    await api("access/logout", "POST");
    location.reload();
  } catch (e) {
    toast(message(e));
  }
};
function navigate() {
  if (!settings) return;
  endSelection();
  const hash = location.hash.slice(1);
  currentView = ["discover", "saved", "downloads", "settings"].includes(hash)
    ? hash
    : "discover";
  for (const page of all(".view"))
    page.hidden = page.id !== "view-" + currentView;
  for (const link of all("nav a")) {
    if (link.dataset.view === currentView)
      link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  }
  window.scrollTo(0, 0);
  if (currentView === "discover" && !$("discover-results").childElementCount)
    loadBooks("discover");
  if (currentView === "saved") loadBooks("saved");
  if (currentView === "downloads") refreshTasks();
  if (currentView === "settings") {
    const previous = settings;
    api("settings")
      .then((value) => {
        if (settings === previous) applySettings(value);
      })
      .catch((e) => toast(message(e)));
  }
}
window.addEventListener("hashchange", navigate);
for (const close of all(".close"))
  close.onclick = () => close.closest("dialog").close();

function cover(book) {
  const wrapper = node("span", "cover");
  wrapper.dataset.tone = [...book.id].reduce(
    (v, c) => (v + c.charCodeAt(0)) % 5,
    0,
  );
  wrapper.setAttribute("aria-hidden", "true");
  wrapper.append(node("span", "cover-fallback", book.title));
  if (book.cover) {
    const img = new Image();
    img.alt = "";
    img.loading = "lazy";
    img.referrerPolicy = "no-referrer";
    img.onerror = () => img.remove();
    img.src = book.cover;
    wrapper.append(img);
  }
  return wrapper;
}
const lists = { discover: new Map(), saved: new Map() };
let selection = null;

function appendBooks(view, books) {
  const entries = lists[view];
  for (const book of books) {
    const key = book.id + "/" + book.hash;
    if (entries.has(key)) continue;
    const card = bookCard(book);
    entries.set(key, { book, card });
    $(view + "-results").append(card);
  }
  $(view + "-select").hidden = ![...entries.values()].some(
    ({ book }) => book.downloadable,
  );
  if (selection?.view === view) renderSelection();
}

function beginSelection() {
  selection = { view: currentView, chosen: new Set(), busy: false };
  document.body.classList.add("selecting");
  $("batch-bar").hidden = false;
  renderSelection();
  $("select-all").focus({ preventScroll: true });
}

function endSelection() {
  if (!selection) return;
  for (const { card } of lists[selection.view].values()) {
    card.removeAttribute("aria-pressed");
    card.disabled = false;
  }
  selection = null;
  document.body.classList.remove("selecting");
  $("batch-bar").hidden = true;
}

function selectableBooks() {
  return [...lists[selection.view].values()]
    .map((entry) => entry.book)
    .filter((book) => book.downloadable);
}

function renderSelection() {
  const { view, chosen, busy } = selection;
  for (const { card, book } of lists[view].values()) {
    card.disabled = !book.downloadable || busy;
    card.setAttribute("aria-pressed", chosen.has(book));
  }
  $("selected-count").textContent = "已选 " + chosen.size + " 本";
  $("select-all").textContent =
    chosen.size === selectableBooks().length ? "取消全选" : "全选";
  $("batch-download").disabled = busy || !chosen.size;
  $("select-all").disabled = $("cancel-selection").disabled = busy;
}

function clickBook(book) {
  if (!selection) return showBook(book);
  if (!book.downloadable || selection.busy) return;
  const chosen = selection.chosen;
  if (chosen.has(book)) chosen.delete(book);
  else chosen.add(book);
  renderSelection();
}

for (const toggle of all(".select-books")) toggle.onclick = beginSelection;
$("select-all").onclick = () => {
  const books = selectableBooks();
  selection.chosen =
    selection.chosen.size === books.length ? new Set() : new Set(books);
  renderSelection();
};
$("cancel-selection").onclick = endSelection;
document.addEventListener("keydown", (event) => {
  if (
    event.key === "Escape" &&
    selection &&
    !selection.busy &&
    !document.querySelector("dialog[open]")
  )
    endSelection();
});

$("batch-download").onclick = () => {
  if (!selection || selection.busy || !selection.chosen.size) return;
  if (!settings.loggedIn) return login();
  if (!phone) return submitBatch(false);
  const dialog = $("destination-dialog");
  $("destination-heading").textContent = "下载 " + selection.chosen.size + " 本";
  dialog.showModal();
  dialog.onclose = () => {
    if (dialog.returnValue && selection)
      submitBatch(dialog.returnValue === "phone");
    dialog.returnValue = "";
  };
};

async function submitBatch(local) {
  const batch = selection;
  const selected = selectableBooks().filter((book) => batch.chosen.has(book));
  const books = selected
    .slice(0, settings.batchLimit)
    .map(({ id, hash, title }) => ({
      id,
      hash,
      title: Array.from(title).slice(0, 160).join(""),
    }));
  batch.busy = true;
  renderSelection();
  try {
    const result = local
      ? await sendToPhone(books)
      : await api("downloads/batch", "POST", { books });
    if (!result) return;
    // The server accepts an ordered prefix. Keep unqueued titles checked.
    for (const book of selected.slice(0, result.accepted))
      batch.chosen.delete(book);
    const parts = [];
    if (result.added) parts.push("已加入 " + result.added + " 本");
    if (result.duplicates) parts.push(result.duplicates + " 本已在队列");
    if (batch.chosen.size) {
      if (!result.accepted) parts.push("队列已满");
      parts.push(batch.chosen.size + " 本待提交");
    } else {
      if (batch === selection) endSelection();
      parts.push(local ? "手机" : "/" + result.folder);
    }
    toast(parts.join(" · "));
    if (!local) refreshTasks();
  } catch (e) {
    if (e.status === 403 && batch === selection) login();
    else toast(message(e));
  } finally {
    batch.busy = false;
    if (batch === selection) renderSelection();
  }
}

function bookCard(book) {
  const el = button("", () => clickBook(book), "book-card");
  el.append(
    cover(book),
    node("span", "book-title", book.title),
    node(
      "span",
      "book-author",
      [book.author, book.extension.toUpperCase()].filter(Boolean).join(" · "),
    ),
  );
  return el;
}
function selectDiscovery(filters) {
  discovery = filters;
  const searching = filters.kind === "search";
  $("discover-section-title").textContent = {
    search: "搜索结果",
    popular: "热门图书",
    recommended: "为你推荐",
  }[filters.kind];
  $("discover-mode").hidden = searching;
  $("clear-search").hidden = !searching;
  for (const mode of all("[data-kind]"))
    mode.setAttribute("aria-pressed", mode.dataset.kind === filters.kind);
  loadBooks("discover");
}
$("search-form").onsubmit = (event) => {
  event.preventDefault();
  const q = $("query").value.trim();
  if (q)
    selectDiscovery({
      kind: "search",
      q,
      extension: $("extension").value,
      language: $("language").value,
    });
};
$("clear-search").onclick = () => {
  $("search-form").reset();
  selectDiscovery({ kind: "popular" });
};
for (const option of all("[data-kind]"))
  option.onclick = () => selectDiscovery({ kind: option.dataset.kind });
function clearList(view) {
  if (selection?.view === view) endSelection();
  lists[view].clear();
  $(view + "-select").hidden = true;
  $(view + "-more").hidden = true;
  const grid = $(view + "-results");
  delete grid.dataset.request;
  grid.replaceChildren();
}
async function loadBooks(view, page = 1) {
  const params = view === "discover" ? discovery : { kind: "saved" };
  const grid = $(view + "-results");
  const more = $(view + "-more");
  if (page === 1) clearList(view);
  const request = String(++generation);
  grid.dataset.request = request;
  more.hidden = true;
  if (!settings.loggedIn && ["saved", "recommended"].includes(params.kind)) {
    grid.replaceChildren(empty("登录后查看", "登录", login));
    return;
  }
  if (page === 1)
    grid.replaceChildren(
      ...Array.from({ length: 10 }, () => node("div", "skeleton")),
    );
  try {
    const result = await api(
      "books?" + new URLSearchParams({ ...params, page }),
    );
    if (grid.dataset.request !== request) return;
    if (page === 1) grid.replaceChildren();
    appendBooks(view, result.books);
    if (!grid.childElementCount)
      grid.append(empty(view === "saved" ? "暂无收藏" : "没有找到图书"));
    more.hidden = !result.more;
    more.onclick = () => loadBooks(view, page + 1);
  } catch (e) {
    if (grid.dataset.request !== request) return;
    if (page === 1)
      grid.replaceChildren(empty(message(e), "重试", () => loadBooks(view)));
    else {
      more.hidden = false;
      toast(message(e));
    }
  }
}

function plainDescription(value) {
  return value
    .replace(/<(?:br|\/p|\/div)\b[^>]*>/gi, "\n")
    .replace(/<[^>]*>/g, "")
    .replace(
      /&(?:amp|lt|gt|quot|nbsp|#39);/g,
      (m) =>
        ({
          "&amp;": "&",
          "&lt;": "<",
          "&gt;": ">",
          "&quot;": '"',
          "&nbsp;": " ",
          "&#39;": "'",
        })[m],
    )
    .trim();
}
async function showBook(summary) {
  const dialog = $("book-dialog");
  const container = $("book-detail");
  const grid = node("div", "book-detail-grid");
  const info = node("div");
  const title = node("h2", "", summary.title);
  title.id = "detail-heading";
  info.append(title, node("p", "", summary.author));
  grid.append(cover(summary), info);
  const actions = node("div", "dialog-actions", "加载中…");
  const error = node("p", "form-error");
  container.replaceChildren(grid, error, actions);
  if (!dialog.open) dialog.showModal();
  try {
    const book = await api("books/" + summary.id + "/" + summary.hash);
    if (!grid.isConnected || !dialog.open) return;
    if (book.publisher) info.append(node("p", "", book.publisher));
    const chips = node("div", "chips");
    for (const text of [
      book.extension.toUpperCase(),
      book.size,
      book.year,
      book.language,
    ]) {
      if (text) chips.append(node("span", "chip", text));
    }
    info.append(chips);
    if (book.description)
      grid.after(
        node("p", "book-description", plainDescription(book.description)),
      );
    if (!settings.loggedIn) {
      actions.replaceChildren(button("登录", login, "primary"));
    } else if (!book.downloadable) {
      const disabled = button("暂不可下载", null, "primary");
      disabled.disabled = true;
      actions.replaceChildren(disabled);
    } else {
      const download = async (local) => {
        for (const action of actions.children) action.disabled = true;
        error.textContent = "";
        try {
          if (local) {
            const accepted = await sendToPhone([book]);
            if (!accepted) return;
            toast("已加入手机下载");
          } else await enqueue(book);
          if (grid.isConnected) dialog.close();
        } catch (e) {
          error.textContent = message(e);
        } finally {
          for (const action of actions.children) action.disabled = false;
        }
      };
      if (phone) {
        actions.classList.add("destinations");
        actions.replaceChildren(
          button("下载到 NAS", () => download(false)),
          button("下载到手机", () => download(true), "primary"),
        );
      } else {
        const nas = button("下载", () => download(false), "primary");
        nas.prepend(icon("download"));
        actions.replaceChildren(nas);
      }
    }
  } catch (e) {
    error.textContent = message(e);
    actions.replaceChildren(button("重试", () => showBook(summary)));
  }
}

function login() {
  $("account-host").textContent = settings.host;
  $("account-error").textContent = "";
  $("account-dialog").showModal();
}
function loginMode(cookie) {
  $("email-fields").hidden = cookie;
  $("cookie-fields").hidden = !cookie;
  $("account-password").required = $("email").required = !cookie;
  $("cookie").required = cookie;
  $("mode-password").setAttribute("aria-pressed", !cookie);
  $("mode-cookie").setAttribute("aria-pressed", cookie);
  $("account-error").textContent = "";
}
$("mode-password").onclick = () => loginMode(false);
$("mode-cookie").onclick = () => loginMode(true);
$("account-dialog").onclose = () => $("account-form").reset();
onSubmit("account", async () => {
  const body = $("cookie").required
    ? { cookie: $("cookie").value.trim() }
    : { email: $("email").value.trim(), password: $("account-password").value };
  applySettings(await api("account", "POST", body), true);
  $("account-dialog").close();
  toast("已登录");
});
$("account-action").onclick = async () => {
  if (!settings.loggedIn) return login();
  if (!confirm("退出 Z-Library 账号？")) return;
  try {
    applySettings(await api("account", "DELETE"), true);
  } catch (e) {
    toast(message(e));
  }
};

const hostDialog = $("host-dialog");
const hostList = $("host-list");
const hostClose = hostDialog.querySelector(".close");

$("pick-host").onclick = () => {
  $("host-error").textContent = "";
  hostList.replaceChildren();
  for (const host of settings.hosts) {
    const row = button(host, () => switchHost(host, row), "host-row");
    if (host === settings.host) {
      row.setAttribute("aria-current", "true");
      row.append(icon("select"));
    }
    hostList.append(row);
  }
  hostDialog.showModal();
  hostList.querySelector("[aria-current]").focus();
};

hostDialog.oncancel = (event) => {
  if (hostClose.disabled) event.preventDefault();
};

async function switchHost(host, row) {
  if (host === settings.host) return hostDialog.close();
  const status = node("span", "host-status", "检测中…");
  status.setAttribute("role", "status");
  row.append(status);
  $("host-error").textContent = "";
  hostClose.disabled = true;
  for (const item of hostList.children) item.disabled = true;
  try {
    applySettings(await api("settings/host", "PUT", { host }));
    toast("已切换至 " + host);
  } catch (e) {
    $("host-error").textContent = message(e);
  } finally {
    status.remove();
    hostClose.disabled = false;
    for (const item of hostList.children) item.disabled = false;
    if (hostDialog.open) row.focus();
  }
}

function folderRow(label, path, parent = false) {
  const row = button("", () => listFolders(path), "folder-row");
  const next = icon("next");
  next.classList.add("last");
  row.append(icon(parent ? "up" : "folder"), node("span", "", label), next);
  return row;
}
async function listFolders(path) {
  const grid = $("folders");
  $("folder-input").value = path;
  $("folder-error").textContent = "";
  const loading = node("p", "folder-message", "加载中…");
  grid.replaceChildren(loading);
  if (path)
    grid.prepend(
      folderRow("上一级", path.split("/").slice(0, -1).join("/"), true),
    );
  try {
    const children = await api(
      "folders?" + new URLSearchParams({ folder: path }),
    );
    if (!loading.isConnected) return;
    loading.remove();
    for (const name of children)
      grid.append(folderRow(name, path ? path + "/" + name : name));
    if (!children.length)
      grid.append(node("p", "folder-message", "暂无子目录"));
  } catch (e) {
    if (loading.isConnected)
      loading.replaceWith(node("p", "folder-message", message(e)));
  }
}
$("pick-folder").onclick = $("download-folder").onclick = () => {
  $("folder-dialog").showModal();
  listFolders(settings.folder);
};
onSubmit("folder", async () => {
  applySettings(
    await api("settings/folder", "PUT", {
      folder: $("folder-input").value.trim(),
    }),
  );
  $("folder-dialog").close();
  toast("已保存下载目录");
});
async function enqueue(book) {
  const task = await api("downloads", "POST", { id: book.id, hash: book.hash });
  toast("已加入下载 · /" + task.folder);
  refreshTasks();
}
function size(bytes) {
  if (bytes < 1024) return bytes + " B";
  if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + " KB";
  return (bytes / 1024 / 1024).toFixed(1) + " MB";
}
function taskRow(task) {
  const row = node("article", "task");
  const main = node("div", "task-main");
  const path = "/" + [task.folder, task.file].filter(Boolean).join("/");
  main.append(node("h2", "", task.book.title), node("p", "task-meta", path));
  if (task.error) main.append(node("p", "form-error", task.error));
  const labels = {
    queued: "排队中",
    downloading: "下载中",
    done: "已完成",
    failed: "失败",
  };
  const status = node(
    "span",
    "task-status " + task.status,
    labels[task.status],
  );
  if (task.status === "downloading") {
    const progress = node("progress");
    progress.setAttribute("aria-label", "下载进度");
    if (task.total) {
      progress.max = task.total;
      progress.value = task.bytes;
      status.textContent = Math.floor((task.bytes / task.total) * 100) + "%";
    }
    main.append(
      progress,
      node(
        "p",
        "task-meta",
        size(task.bytes) + (task.total ? " / " + size(task.total) : ""),
      ),
    );
  }
  row.append(main);
  if (task.status === "failed") {
    const retry = button("重试", async () => {
      if (!settings.loggedIn) return login();
      retry.disabled = true;
      try {
        await enqueue(task.book);
      } catch (e) {
        toast(message(e));
      } finally {
        retry.disabled = false;
      }
    });
    row.append(retry);
  } else row.append(status);
  return row;
}
let refreshID = 0;
async function refreshTasks() {
  clearTimeout(polling);
  const id = ++refreshID;
  const grid = $("downloads-results");
  try {
    const tasks = await api("downloads");
    if (id !== refreshID) return;
    const count = tasks.filter((t) =>
      ["queued", "downloading"].includes(t.status),
    ).length;
    $("download-count").hidden = !count;
    $("download-count").textContent = count;
    if (currentView === "downloads") {
      grid.replaceChildren(...tasks.map(taskRow));
      if (!tasks.length) grid.append(empty(phone ? "暂无 NAS 下载" : "暂无下载"));
    }
    if (count) polling = setTimeout(refreshTasks, 1400);
  } catch (e) {
    if (id !== refreshID) return;
    if (currentView === "downloads")
      grid.replaceChildren(empty(message(e), "重试", refreshTasks));
    else toast(message(e));
  }
}
document.addEventListener("visibilitychange", () => {
  if (!document.hidden && settings) refreshTasks();
});
// The native client sends a private message port to the NAS page only.
let phone, pendingPhone;
window.addEventListener("message", (event) => {
  if (event.data !== "zhishi-client" || !event.ports[0] || event.source) return;
  phone = event.ports[0];
  phone.onmessage = ({ data }) => {
    const reply = JSON.parse(data);
    if (reply.type === "state") {
      for (const item of all("[data-client]")) item.hidden = false;
      $("server-address").textContent = location.origin;
      $("phone-folder").textContent = reply.folder || "未选择";
      $("nas-folder-label").textContent = "NAS 下载目录";
      $("phone-status").textContent = reply.status || reply.folder || "暂无下载";
      $("download-folder").querySelector("span").textContent = "NAS 目录";
      $("lock").textContent = "锁定";
    } else if (reply.type === "download" && pendingPhone) {
      pendingPhone(reply);
      pendingPhone = null;
    } else if (reply.type === "back") {
      const dialog = document.querySelector("dialog[open]");
      if (dialog) dialog.close();
      else if (selection && !selection.busy) endSelection();
      else if (currentView && currentView !== "discover") location.hash = "discover";
      else if (discovery.kind === "search") $("clear-search").click();
      else phone.postMessage('{"type":"exit"}');
    }
  };
  phone.postMessage('{"type":"ready"}');
});
for (const action of all("button[data-command]"))
  action.onclick = () => phone.postMessage(JSON.stringify({ type: action.dataset.command }));

function sendToPhone(books) {
  return new Promise((resolve, reject) => {
    if (pendingPhone) return reject(new Error("请先完成当前操作"));
    const refs = books.map(({ id, hash }) => ({ id, hash }));
    phone.postMessage(JSON.stringify({ type: "download", host: settings.host, books: refs }));
    pendingPhone = ({ error, accepted }) => {
      if (error) reject(new Error(error));
      else resolve(accepted ? { added: accepted, accepted } : null);
    };
  });
}

openApp();
