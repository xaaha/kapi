import { h, icon, root } from "../../static/core.js";
import { download, exportName, pageMenu } from "../../static/page-menu.js";
import { openSavePicker } from "../../static/save-dialog.js";
import { base } from "./pages.js";

const UNDO_MS = 10000;

async function post(path) {
  let res;
  try {
    res = await fetch(`${root}api/notebook/${path}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" });
  } catch {
    return { ok: false, error: "Could not reach kapi. Check that the daemon is running." };
  }
  const data = await res.json().catch(() => ({}));
  return { ok: res.ok, data, error: data.error || `HTTP ${res.status}` };
}

export async function deletePage(id, title, note) {
  const res = await post(`pages/${id}/delete`);
  if (res.ok) note.deleted({ id, title, kept: res.data.keptImages === true });
  else note.failed(`Could not delete ${title}: ${res.error}`);
  return res.ok;
}

export function undoNote() {
  const text = h("span", { class: "nb-undo-text" });
  const undo = h("button", { type: "button", class: "nb-undo-button", text: "Undo" });
  const dot = h("span", { class: "nb-undo-dot", "aria-hidden": "true", text: "\u00b7" });
  const el = h("div", { class: "nb-undo", role: "status", hidden: "" }, text, dot, undo);
  let shown = null;
  let timer = 0;

  const hide = () => {
    clearTimeout(timer);
    shown = null;
    el.hidden = true;
  };
  const show = (message, page, error = !page) => {
    clearTimeout(timer);
    shown = page;
    text.textContent = message;
    undo.hidden = !page;
    dot.hidden = !page;
    el.hidden = false;
    el.toggleAttribute("data-error", error);
    timer = setTimeout(hide, UNDO_MS);
  };
  undo.addEventListener("click", async () => {
    if (!shown) return;
    const page = shown;
    undo.disabled = true;
    const res = await post(`pages/${page.id}/restore`);
    undo.disabled = false;
    if (res.ok) hide();
    else show(`Could not bring back ${page.title}: ${res.error}`, null);
  });

  return {
    el,
    deleted: (page) => show(page.kept ? `Deleted ${page.title}. Its images stay, since another note uses them` : `Deleted ${page.title}`, page),
    failed: (message) => show(message, null),
    info: (message) => show(message, null, false),
  };
}

const SUBMENU_ROOM = 220;

async function send(id, path) {
  try {
    const res = await fetch(`${root}p/${id}/${path}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" });
    const data = await res.json().catch(() => ({}));
    return res.ok ? null : data.error || `HTTP ${res.status}`;
  } catch {
    return "Could not reach kapi. Check that the daemon is running.";
  }
}

async function exportPage(page, format, note) {
  let res;
  try {
    res = await fetch(`${root}p/${page.id}/export/${format}`);
  } catch {
    return note.failed("Could not reach kapi. Check that the daemon is running.");
  }
  if (!res.ok) return note.failed(`Could not export ${page.title}: ${(await res.text()).trim()}`);
  const blob = await res.blob();
  download(blob, exportName(base(page.path), format, blob.type));
}

export function cardMenu(note) {
  let open = null;
  const latest = new Map();
  const act = (run) => () => run(open);
  const menu = pageMenu({
    actions: {
      exportFile: (format) => exportPage(open.page, format, note),
      print: act(({ page }) => window.open(`${root}p/${page.id}/?print=1`, "_blank")),
      save: act(({ page, title }) => openSavePicker({
        name: base(page.path),
        save: async (folder) => {
          let res;
          try {
            res = await fetch(`${root}p/${page.id}/save`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ folder }) });
          } catch {
            return "Could not reach kapi.";
          }
          const data = await res.json().catch(() => ({}));
          if (!res.ok) return data.error || `kapi could not save the page (HTTP ${res.status}).`;
          note.info(`Saved ${title}`);
          return null;
        },
      })),
      unsave: act(async ({ page, title }) => {
        const error = await send(page.id, "unsave");
        if (error) note.failed(`Could not unsave ${title}: ${error}`);
        else note.info(`Unsaved ${title}. It is temporary again.`);
      }),
      copyPath: act(({ page }) => navigator.clipboard.writeText(page.path).then(() => note.info("Copied the page path"), () => note.failed("Could not copy the page path"))),
      end: act(async ({ page, title }) => {
        const error = await send(page.id, "end");
        if (error) note.failed(`Could not end ${title}: ${error}`);
      }),
      remove: async () => {
        const { page, title } = open;
        const done = deletePage(page.id, title, note);
        menu.close(false);
        await done;
      },
      title: () => open.title,
    },
  });
  menu.el.classList.add("nb-card-menu");

  const anchor = () => open && document.querySelector(`.nb-card-menu-button[data-page="${CSS.escape(open.page.id)}"]`);

  function place() {
    const button = anchor();
    if (!button) return menu.close(false);
    const r = button.getBoundingClientRect();
    const width = menu.el.offsetWidth;
    const left = Math.max(8, Math.min(r.right - width, innerWidth - width - 8));
    menu.el.style.top = `${r.bottom + 4}px`;
    menu.el.style.left = `${left}px`;
    menu.el.toggleAttribute("data-submenu-right", left < SUBMENU_ROOM);
  }

  function sync() {
    const page = latest.get(open.page.id) ?? open.page;
    open.page = page;
    menu.set({ path: page.path, saved: Boolean(page.saved), ended: page.state === "ended", missing: Boolean(page.missing) });
  }

  function show(page, title) {
    if (menu.isOpen() && open?.page.id === page.id) return menu.close(true);
    menu.close(false);
    open = { page, title };
    sync();
    menu.open(anchor);
    place();
  }

  addEventListener("resize", () => menu.isOpen() && place());
  addEventListener("scroll", () => menu.isOpen() && place(), true);

  return {
    el: menu.el,
    button(page, title) {
      latest.set(page.id, page);
      if (open?.page.id === page.id) open.title = title;
      const expanded = menu.isOpen() && open?.page.id === page.id;
      const button = h("button", { type: "button", class: "nb-card-menu-button", "data-page": page.id, "data-key": `menu\n${page.id}`, "aria-label": `Actions for ${title}`, title: "Actions", "aria-haspopup": "menu", "aria-expanded": String(expanded) }, icon("dots"));
      button.addEventListener("click", () => show(page, title));
      return button;
    },
    redrawn() {
      if (!menu.isOpen()) return;
      sync();
      place();
    },
  };
}
