function openHashTarget() {
  const raw = window.location.hash.slice(1);
  if (!raw) return;
  let id;
  try {
    id = decodeURIComponent(raw);
  } catch {
    id = raw;
  }
  const target = document.getElementById(id);
  if (!target) return;
  let opened = false;
  let node = target;
  while (node) {
    if (node.tagName === "DETAILS" && !node.open) {
      node.open = true;
      opened = true;
    }
    node = node.parentElement;
  }
  if (opened) {
    target.scrollIntoView({ block: "nearest" });
  }
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", openHashTarget);
} else {
  openHashTarget();
}
window.addEventListener("hashchange", openHashTarget);
