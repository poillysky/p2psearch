(function () {
  "use strict";

  /* ---------- custom select ---------- */
  const SELECT_SELECTOR = "[data-rex-select]";
  let openSelect = null;

  function closeSelect(sel, restoreFocus) {
    if (!sel) return;
    sel.classList.remove("is-open");
    const trigger = sel.querySelector(".rex-select-trigger");
    const menu = sel.querySelector(".rex-select-menu");
    if (trigger) trigger.setAttribute("aria-expanded", "false");
    if (menu) menu.hidden = true;
    if (openSelect === sel) openSelect = null;
    if (restoreFocus && trigger) trigger.focus();
  }

  function syncSelect(input) {
    if (!input) return;
    const sel = input.closest(SELECT_SELECTOR);
    if (!sel) return;
    const options = Array.from(sel.querySelectorAll(".rex-select-option"));
    if (!options.length) return;
    let label = "";
    let matched = false;
    for (const opt of options) {
      const selected = opt.dataset.value === input.value;
      opt.classList.toggle("is-selected", selected);
      opt.setAttribute("aria-selected", selected ? "true" : "false");
      if (selected) {
        matched = true;
        label = opt.dataset.label || opt.textContent.trim();
      }
    }
    if (!matched) {
      const first = options[0];
      input.value = first.dataset.value || "";
      first.classList.add("is-selected");
      first.setAttribute("aria-selected", "true");
      label = first.dataset.label || first.textContent.trim();
    }
    const valueEl = sel.querySelector(".rex-select-value");
    if (valueEl) valueEl.textContent = label;
    sel.dataset.value = input.value;
  }

  function chooseOption(sel, opt) {
    const input = sel.querySelector('input[type="hidden"]');
    if (!input || !opt) return;
    const value = opt.dataset.value;
    if (input.value !== value) {
      input.value = value;
      syncSelect(input);
      input.dispatchEvent(new Event("change", { bubbles: true }));
    }
    closeSelect(sel, true);
  }

  function openSelectMenu(sel) {
    if (openSelect && openSelect !== sel) closeSelect(openSelect, false);
    sel.classList.add("is-open");
    const trigger = sel.querySelector(".rex-select-trigger");
    const menu = sel.querySelector(".rex-select-menu");
    if (trigger) trigger.setAttribute("aria-expanded", "true");
    if (menu) menu.hidden = false;
    openSelect = sel;
    const current =
      sel.querySelector(".rex-select-option.is-selected") ||
      sel.querySelector(".rex-select-option");
    if (current) current.focus({ preventScroll: true });
  }

  function initSelect(sel) {
    const input = sel.querySelector('input[type="hidden"]');
    const trigger = sel.querySelector(".rex-select-trigger");
    const menu = sel.querySelector(".rex-select-menu");
    if (!input || !trigger || !menu) return;

    trigger.addEventListener("click", (e) => {
      e.preventDefault();
      if (openSelect === sel) closeSelect(sel, true);
      else openSelectMenu(sel);
    });
    trigger.addEventListener("keydown", (e) => {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        openSelectMenu(sel);
      }
    });
    menu.addEventListener("click", (e) => {
      const opt = e.target.closest(".rex-select-option");
      if (opt) chooseOption(sel, opt);
    });
    menu.addEventListener("keydown", (e) => {
      const opts = Array.from(menu.querySelectorAll(".rex-select-option"));
      const idx = opts.indexOf(document.activeElement);
      if (e.key === "ArrowDown") {
        e.preventDefault();
        opts[Math.min(opts.length - 1, idx + 1)]?.focus();
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        opts[Math.max(0, idx - 1)]?.focus();
      } else if (e.key === "Home") {
        e.preventDefault();
        opts[0]?.focus();
      } else if (e.key === "End") {
        e.preventDefault();
        opts[opts.length - 1]?.focus();
      } else if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        if (opts[idx]) chooseOption(sel, opts[idx]);
      } else if (e.key === "Escape") {
        e.preventDefault();
        closeSelect(sel, true);
      }
    });
    syncSelect(input);
  }

  function initSelects() {
    document.querySelectorAll(SELECT_SELECTOR).forEach(initSelect);
  }

  document.addEventListener("click", (e) => {
    if (!openSelect) return;
    if (!openSelect.contains(e.target)) closeSelect(openSelect, false);
  });

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && openSelect) closeSelect(openSelect, true);
  });

  /* ---------- custom confirm dialog ---------- */
  let confirmDialogEl = null;

  function ensureConfirmDialog() {
    if (confirmDialogEl) return confirmDialogEl;
    const dialog = document.createElement("dialog");
    dialog.className = "rex-confirm-dialog";
    dialog.innerHTML = `
      <div class="rex-confirm-body">
        <span class="rex-confirm-kicker">CONFIRM ACTION</span>
        <h2 class="rex-confirm-title"></h2>
        <p class="rex-confirm-message"></p>
      </div>
      <div class="rex-confirm-actions">
        <button type="button" class="ghost rex-confirm-cancel">取消</button>
        <button type="button" class="rex-confirm-ok">确认</button>
      </div>`;
    document.body.appendChild(dialog);
    confirmDialogEl = dialog;
    return dialog;
  }

  function confirmAction(opts = {}) {
    const dialog = ensureConfirmDialog();
    const titleEl = dialog.querySelector(".rex-confirm-title");
    const msgEl = dialog.querySelector(".rex-confirm-message");
    const okBtn = dialog.querySelector(".rex-confirm-ok");
    const cancelBtn = dialog.querySelector(".rex-confirm-cancel");
    titleEl.textContent = opts.title || "确认操作";
    msgEl.textContent = opts.message || "";
    okBtn.textContent = opts.confirmText || "确认";
    cancelBtn.textContent = opts.cancelText || "取消";
    okBtn.classList.toggle("is-danger", !!opts.danger);
    return new Promise((resolve) => {
      const finish = (val) => {
        dialog.close();
        okBtn.removeEventListener("click", onOk);
        cancelBtn.removeEventListener("click", onCancel);
        dialog.removeEventListener("cancel", onCancel);
        dialog.removeEventListener("click", onBackdrop);
        resolve(val);
      };
      const onOk = () => finish(true);
      const onCancel = (e) => {
        if (e && e.preventDefault) e.preventDefault();
        finish(false);
      };
      const onBackdrop = (e) => {
        if (e.target === dialog) finish(false);
      };
      okBtn.addEventListener("click", onOk);
      cancelBtn.addEventListener("click", onCancel);
      dialog.addEventListener("cancel", onCancel);
      dialog.addEventListener("click", onBackdrop);
      dialog.showModal();
      okBtn.focus();
    });
  }

  window.RexUI = {
    syncSelect,
    initSelects,
    confirm: confirmAction,
    setSelectValue(input, value) {
      if (!input) return;
      input.value = value;
      syncSelect(input);
    },
  };

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initSelects);
  } else {
    initSelects();
  }
})();
