import { confirmStep } from "./confirm.js";
import { h, icon, shortcuts } from "./core.js";

const SUBMENU_DELAY_MS = 300;

export const exportName = (name, format, type) =>
  format === "html" ? name : name.replace(/\.html?$/i, "") + (type === "application/zip" ? ".zip" : ".md");

export function download(blob, name) {
  const url = URL.createObjectURL(blob);
  const link = h("a", { href: url, download: name, hidden: true });
  document.body.append(link);
  link.click();
  link.remove();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

const menuItems = (within) => [...within.querySelectorAll(':scope > :is([role="menuitem"], [role="menuitemradio"]):not([hidden]), :scope > [role="none"]:not([hidden]) > [role="menuitem"]:not([hidden]), :scope > [role="group"] > [role="menuitemradio"]')];

export function pageMenu({ actions, theme = null }) {
  let ended = false;
  let anchor = () => null;
  let openSub = null;
  let hoverOpened = false;
  let submenuTimer = 0;
  const submenus = [];

  const entry = ({ id, glyph, label, run }) => {
    const button = h("button", { type: "button", role: "menuitem", tabindex: "-1", "data-menu": id }, icon(glyph), h("span", { class: "kapi-menu-label", text: label }));
    button.addEventListener("click", () => {
      close(true);
      run();
    });
    return button;
  };
  const group = (id, glyph, label, items) => {
    const button = h("button", { type: "button", role: "menuitem", tabindex: "-1", "data-menu": id, "aria-haspopup": "menu", "aria-expanded": "false" },
      icon(glyph), h("span", { class: "kapi-menu-label", text: label }), h("span", { class: "kapi-menu-caret" }, icon("caret")));
    const list = h("div", { class: "kapi-submenu", role: "menu", "aria-label": label, hidden: true }, ...items);
    const el = h("div", { class: "kapi-menu-group", role: "none" }, button, list);
    const sub = { button, list, el };
    submenus.push(sub);
    return sub;
  };

  const exports = group("export", "download", "Export", [
    entry({ id: "html", glyph: "download", label: "HTML", run: () => actions.exportFile("html") }),
    entry({ id: "markdown", glyph: "download", label: "Markdown", run: () => actions.exportFile("markdown") }),
    entry({ id: "pdf", glyph: "printer", label: "PDF", run: actions.print }),
  ]);
  const themes = theme && group("theme", "theme", "Theme", theme(() => close(true)));
  const save = entry({ id: "save", glyph: "bookmark", label: "Save to library…", run: actions.save });
  const unsave = entry({ id: "unsave", glyph: "bookmark", label: "Unsave", run: actions.unsave });
  const pathDetail = h("code", { class: "kapi-menu-detail" });
  const copy = entry({ id: "copy", glyph: "copy", label: "Copy path", run: actions.copyPath });
  copy.append(pathDetail);
  const end = entry({ id: "end", glyph: "stop", label: "End session", run: actions.end });
  const remove = confirmStep({
    label: () => (ended ? "Delete page" : "End and delete"),
    question: () => `Delete ${actions.title()}?`,
    menu: true,
    run: actions.remove,
    onChange: (on) => (end.hidden = on || ended),
  });
  const session = group("session", "stop", "End session", [end, remove.el]);
  const el = h("div", { class: "kapi-menu", role: "menu", "aria-label": "Page", hidden: true },
    exports.el, ...(themes ? [themes.el] : []), save, unsave, copy, session.el);

  function openSubmenu(sub, focusFirst) {
    if (openSub !== sub) closeSubmenu(false);
    openSub = sub;
    sub.list.hidden = false;
    sub.button.setAttribute("aria-expanded", "true");
    if (focusFirst) menuItems(sub.list)[0].focus();
  }

  function closeSubmenu(refocus) {
    hoverOpened = false;
    clearTimeout(submenuTimer);
    if (!openSub) return;
    if (openSub === session) remove.disarm();
    const sub = openSub;
    openSub = null;
    sub.list.hidden = true;
    sub.button.setAttribute("aria-expanded", "false");
    if (refocus) sub.button.focus();
  }

  function open(trigger) {
    if (!el.hidden) close(false);
    anchor = trigger;
    el.hidden = false;
    anchor()?.setAttribute("aria-expanded", "true");
    menuItems(el)[0].focus();
  }

  function close(refocus) {
    if (el.hidden) return;
    closeSubmenu(false);
    el.hidden = true;
    const button = anchor();
    button?.setAttribute("aria-expanded", "false");
    if (refocus) button?.focus();
  }

  function set({ path, saved, ended: over, missing = false }) {
    ended = over || missing;
    pathDetail.title = path;
    pathDetail.textContent = `‎${path}`;
    exports.el.hidden = missing;
    save.hidden = saved || missing;
    unsave.hidden = !saved || missing;
    end.hidden = ended || remove.confirming();
    session.button.querySelector(".kapi-menu-label").textContent = ended ? "Delete" : "End session";
    remove.refresh();
  }

  for (const sub of submenus) {
    sub.button.addEventListener("click", () => {
      if (hoverOpened && openSub === sub) hoverOpened = false;
      else if (openSub !== sub) openSubmenu(sub, false);
      else closeSubmenu(true);
    });
    const hoverOpen = () => {
      openSubmenu(sub, false);
      hoverOpened = true;
    };
    sub.el.addEventListener("pointerenter", (e) => {
      if (e.pointerType !== "mouse") return;
      clearTimeout(submenuTimer);
      if (openSub === sub) return;
      if (openSub) submenuTimer = setTimeout(hoverOpen, SUBMENU_DELAY_MS);
      else hoverOpen();
    });
    sub.el.addEventListener("pointerleave", (e) => {
      if (e.pointerType !== "mouse" || !openSub || remove.confirming()) return;
      clearTimeout(submenuTimer);
      submenuTimer = setTimeout(() => closeSubmenu(openSub.list.contains(document.activeElement)), SUBMENU_DELAY_MS);
    });
  }
  el.addEventListener("keydown", (e) => {
    if (!shortcuts.is("menuLeave", e)) e.stopPropagation();
    const inSubmenu = !!openSub && openSub.list.contains(e.target);
    const items = menuItems(inSubmenu ? openSub.list : el);
    const opener = submenus.find((sub) => sub.button === e.target);
    const at = items.indexOf(document.activeElement);
    const to = shortcuts.is("menuNext", e) ? at + 1 : shortcuts.is("menuPrevious", e) ? at - 1 : shortcuts.is("menuFirst", e) ? 0 : shortcuts.is("menuLast", e) ? items.length - 1 : undefined;
    if (to !== undefined) {
      e.preventDefault();
      if (!inSubmenu) closeSubmenu(false);
      items[(to + items.length) % items.length].focus();
    } else if (opener && shortcuts.is("menuOpen", e)) {
      e.preventDefault();
      openSubmenu(opener, true);
    } else if (inSubmenu && shortcuts.is("menuBack", e)) {
      e.preventDefault();
      closeSubmenu(true);
    } else if (shortcuts.is("dismiss", e)) {
      e.preventDefault();
      close(true);
    } else if (shortcuts.is("menuLeave", e)) close(false);
  });
  document.addEventListener("pointerdown", (e) => {
    if (!el.hidden && !el.contains(e.target) && !anchor()?.contains(e.target)) close(false);
  }, true);

  return {
    el,
    open,
    close,
    set,
    isOpen: () => !el.hidden,
    deleting: () => remove.busy(),
  };
}
