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
  let node = target;
  while (node) {
    if (node.tagName === "DETAILS") {
      node.open = true;
    }
    node = node.parentElement;
  }
}

if (document.readyState === "loading") {
  document.addEventListener("DOMContentLoaded", openHashTarget);
} else {
  openHashTarget();
}
window.addEventListener("hashchange", openHashTarget);
