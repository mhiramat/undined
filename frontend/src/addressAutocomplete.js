/**
 * Shared recipient address autocomplete helper for UndineD email editors.
 */

import { fetchKnownAddresses } from "./api.js";

function escapeHtml(str) {
  if (str == null || str === "") return "";
  return String(str).replace(/[&<>"']/g, (m) => ({
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;",
  }[m]));
}

/**
 * Attach comma-delimited recipient address autocomplete to an <input> + dropdown element.
 */
export function setupAddressAutocomplete(inputEl, dropdownEl, { onSelect = null } = {}) {
  if (!inputEl || !dropdownEl) return;

  let activeIndex = -1;
  let items = [];
  let debounceTimer = null;

  function getCurrentToken() {
    const val = inputEl.value || "";
    const cursorPos = inputEl.selectionStart ?? val.length;
    const beforeCursor = val.substring(0, cursorPos);
    const lastComma = beforeCursor.lastIndexOf(",");
    const start = lastComma === -1 ? 0 : lastComma + 1;
    const afterCursor = val.substring(cursorPos);
    const nextComma = afterCursor.indexOf(",");
    const end = nextComma === -1 ? val.length : cursorPos + nextComma;

    const token = val.substring(start, end).trim();
    return { token, start, end };
  }

  function hideDropdown() {
    dropdownEl.style.display = "none";
    dropdownEl.innerHTML = "";
    items = [];
    activeIndex = -1;
  }

  function renderDropdown(addresses) {
    if (!addresses || addresses.length === 0) {
      hideDropdown();
      return;
    }
    items = addresses;
    activeIndex = 0;
    dropdownEl.innerHTML = addresses
      .map(
        (a, idx) => `
        <div class="composer-autocomplete-item ${idx === 0 ? "active" : ""}" data-idx="${idx}">
          <span class="comp-ac-name">${escapeHtml(a.name || a.address)}</span>
          ${a.name ? `<span class="comp-ac-addr">&lt;${escapeHtml(a.address)}&gt;</span>` : ""}
          <span class="comp-ac-freq" title="Used in ${escapeHtml(a.frequency)} email(s)">${escapeHtml(a.frequency)}x</span>
        </div>
      `
      )
      .join("");
    dropdownEl.style.display = "block";

    dropdownEl.querySelectorAll(".composer-autocomplete-item").forEach((el) => {
      el.addEventListener("mousedown", (e) => {
        e.preventDefault(); // prevent input blur
        const idx = parseInt(el.getAttribute("data-idx"), 10);
        selectItem(items[idx]);
      });
    });
  }

  function selectItem(item) {
    if (!item) return;
    const formatted = item.name ? `"${item.name}" <${item.address}>` : item.address;
    const { start, end } = getCurrentToken();
    const val = inputEl.value || "";

    const before = val.substring(0, start).trim();
    const after = val.substring(end).trim();

    let newVal = "";
    if (before.length > 0) {
      newVal = before.endsWith(",") ? `${before} ${formatted}` : `${before}, ${formatted}`;
    } else {
      newVal = formatted;
    }

    if (after.length > 0) {
      newVal = after.startsWith(",") ? `${newVal}${after}` : `${newVal}, ${after}`;
    }

    inputEl.value = newVal;
    const newPos =
      (before.length > 0 ? (before.endsWith(",") ? before.length + 1 : before.length + 2) : 0) +
      formatted.length;
    if (typeof inputEl.setSelectionRange === "function") {
      inputEl.setSelectionRange(newPos, newPos);
    }
    hideDropdown();
    if (typeof inputEl.focus === "function") {
      inputEl.focus();
    }
    if (typeof onSelect === "function") {
      onSelect(newVal);
    }
  }

  inputEl.addEventListener("input", () => {
    clearTimeout(debounceTimer);
    const { token } = getCurrentToken();
    const cleanToken = token.replace(/^[<"']+|[>"']+$/g, "").trim();
    if (cleanToken.length === 0) {
      hideDropdown();
      return;
    }

    debounceTimer = setTimeout(async () => {
      try {
        const results = await fetchKnownAddresses(cleanToken, 10);
        renderDropdown(results);
      } catch {
        hideDropdown();
      }
    }, 150);
  });

  inputEl.addEventListener("keydown", (e) => {
    if (dropdownEl.style.display === "none") return;

    if (e.key === "ArrowDown") {
      e.preventDefault();
      if (items.length > 0) {
        activeIndex = (activeIndex + 1) % items.length;
        updateActiveItem();
      }
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      if (items.length > 0) {
        activeIndex = (activeIndex - 1 + items.length) % items.length;
        updateActiveItem();
      }
    } else if (e.key === "Enter" || e.key === "Tab") {
      if (activeIndex >= 0 && activeIndex < items.length) {
        e.preventDefault();
        selectItem(items[activeIndex]);
      }
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      hideDropdown();
    }
  });

  function updateActiveItem() {
    dropdownEl.querySelectorAll(".composer-autocomplete-item").forEach((el, idx) => {
      if (idx === activeIndex) {
        el.classList.add("active");
        if (typeof el.scrollIntoView === "function") {
          el.scrollIntoView({ block: "nearest" });
        }
      } else {
        el.classList.remove("active");
      }
    });
  }

  inputEl.addEventListener("blur", () => {
    setTimeout(hideDropdown, 200);
  });
}
