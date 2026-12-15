const FOCUSABLE_SELECTOR = [
  "a[href]",
  "button:not([disabled])",
  "input:not([disabled])",
  "select:not([disabled])",
  "textarea:not([disabled])",
  '[tabindex]:not([tabindex="-1"])',
].join(",");

let activeModal: HTMLElement | null = null;
let modalOpener: HTMLElement | null = null;

function getFocusable(container: HTMLElement): HTMLElement[] {
  return Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter(
    (el) => !el.hasAttribute("disabled") && el.getClientRects().length > 0
  );
}

function openModal(container: HTMLElement | null): void {
  if (!container) return;

  if (!activeModal) {
    modalOpener =
      document.activeElement instanceof HTMLElement ? document.activeElement : null;
  } else if (activeModal !== container) {
    activeModal.classList.add("hidden");
    activeModal.innerHTML = "";
  }

  activeModal = container;
  container.classList.remove("hidden");

  const focusables = getFocusable(container);
  const target = focusables[0] || container;
  target.focus();
}

function deactivateModal(container: HTMLElement): void {
  if (activeModal !== container) return;
  activeModal = null;
  const opener = modalOpener;
  modalOpener = null;
  if (opener && document.contains(opener)) {
    opener.focus();
  }
}

function showModal(): void {
  openModal(document.getElementById("modal"));
}

function closeModal(): void {
  const modal = document.getElementById("modal");
  if (!modal) return;
  modal.classList.add("hidden");
  modal.innerHTML = "";
  deactivateModal(modal);
}

function showProgressModal(): void {
  openModal(document.getElementById("progress-modal"));
}

function closeProgressModal(): void {
  const modal = document.getElementById("progress-modal");
  if (!modal) return;
  modal.classList.add("hidden");
  modal.innerHTML = "";
  deactivateModal(modal);
}

function showPreviewModal(): void {
  openModal(document.getElementById("preview-modal"));
}

function closePreviewModal(): void {
  const modal = document.getElementById("preview-modal");
  if (!modal) return;
  modal.classList.add("hidden");
  modal.innerHTML = "";
  deactivateModal(modal);
}

// Trap focus inside the active modal and close it with Escape.
document.addEventListener("keydown", (e: KeyboardEvent) => {
  if (!activeModal) return;

  if (e.key === "Escape") {
    e.preventDefault();
    const id = activeModal.id;
    if (id === "modal") closeModal();
    else if (id === "progress-modal") closeProgressModal();
    else if (id === "preview-modal") closePreviewModal();
    return;
  }

  if (e.key !== "Tab") return;

  const focusables = getFocusable(activeModal);
  if (focusables.length === 0) {
    e.preventDefault();
    activeModal.focus();
    return;
  }

  const first = focusables[0];
  const last = focusables[focusables.length - 1];
  const current = document.activeElement;

  if (e.shiftKey) {
    if (current === first || !activeModal.contains(current)) {
      e.preventDefault();
      last.focus();
    }
  } else if (current === last || !activeModal.contains(current)) {
    e.preventDefault();
    first.focus();
  }
});

// Toggle admin tab active state and ARIA selection.
function initAdminTabs(): void {
  const tabs = Array.from(document.querySelectorAll<HTMLButtonElement>(".admin-tab"));
  tabs.forEach((tab) => {
    tab.addEventListener("click", () => {
      tabs.forEach((other) => {
        const selected = other === tab;
        other.classList.toggle("active", selected);
        other.setAttribute("aria-selected", selected ? "true" : "false");
      });
    });
  });
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", initAdminTabs);
} else {
  initAdminTabs();
}

// Allow htmx to swap our friendly error partial (returned with a 500 status
// and HX-Retarget: #error), and keep the #error region in sync with playlist loads.
interface HtmxBeforeSwapDetail {
  xhr?: XMLHttpRequest;
  shouldSwap?: boolean;
  isError?: boolean;
  target?: HTMLElement;
}

interface HtmxAfterSwapDetail {
  target?: HTMLElement;
}

document.addEventListener("htmx:beforeSwap", (e: Event) => {
  const detail = (e as CustomEvent<HtmxBeforeSwapDetail>).detail;
  if (!detail || !detail.xhr) return;
  if (detail.xhr.getResponseHeader("HX-Retarget") === "#error") {
    detail.shouldSwap = true;
    detail.isError = false;
  }
});

document.addEventListener("htmx:afterSwap", (e: Event) => {
  const detail = (e as CustomEvent<HtmxAfterSwapDetail>).detail;
  const target = detail && detail.target;
  if (!(target instanceof HTMLElement)) return;

  const error = document.getElementById("error");
  if (!error) return;

  if (target.id === "error") {
    error.classList.remove("hidden");
  } else if (target.id === "playlist-list") {
    error.classList.add("hidden");
    error.innerHTML = "";
  }
});

window.showModal = showModal;
window.closeModal = closeModal;
window.showProgressModal = showProgressModal;
window.closeProgressModal = closeProgressModal;
window.showPreviewModal = showPreviewModal;
window.closePreviewModal = closePreviewModal;
