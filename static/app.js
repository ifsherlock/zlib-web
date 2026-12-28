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
    headers: body && { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (res.status === 204) return;
  if (res.status === 401 && settings) location.reload();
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
function applySettings(value) {
  settings = value;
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
  if (currentView === "settings")
    api("settings")
      .then(applySettings)
      .catch((e) => toast(message(e)));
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
function bookCard(book) {
  const el = button("", () => showBook(book), "book-card");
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
async function loadBooks(view, page = 1) {
  const params = view === "discover" ? discovery : { kind: "saved" };
  const grid = $(view + "-results");
  const more = $(view + "-more");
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
    grid.append(...result.books.map(bookCard));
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
    const download = button(
      !settings.loggedIn ? "登录" : book.downloadable ? "下载" : "暂不可下载",
      async () => {
        if (!settings.loggedIn) return login();
        download.disabled = true;
        error.textContent = "";
        try {
          await enqueue(book);
          if (grid.isConnected) dialog.close();
        } catch (e) {
          error.textContent = message(e);
        } finally {
          download.disabled = false;
        }
      },
      "primary",
    );
    download.disabled = settings.loggedIn && !book.downloadable;
    if (settings.loggedIn && book.downloadable)
      download.prepend(icon("download"));
    actions.replaceChildren(download);
  } catch (e) {
    error.textContent = message(e);
    actions.replaceChildren(button("重试", () => showBook(summary)));
  }
}

function login() {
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
function accountChanged(value) {
  applySettings(value);
  $("book-dialog").close();
  $("discover-results").replaceChildren();
  $("saved-results").replaceChildren();
  if (currentView === "discover" || currentView === "saved")
    loadBooks(currentView);
}
onSubmit("account", async () => {
  const body = $("cookie").required
    ? { cookie: $("cookie").value.trim() }
    : { email: $("email").value.trim(), password: $("account-password").value };
  accountChanged(await api("account", "POST", body));
  $("account-dialog").close();
  toast("已登录");
});
$("account-action").onclick = async () => {
  if (!settings.loggedIn) return login();
  if (!confirm("退出 Z-Library 账号？")) return;
  try {
    accountChanged(await api("account", "DELETE"));
  } catch (e) {
    toast(message(e));
  }
};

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
      if (!tasks.length) grid.append(empty("暂无下载"));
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
openApp();
