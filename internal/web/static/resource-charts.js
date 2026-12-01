for (const plot of document.querySelectorAll(".overview-chart-plot[data-points]")) {
  let points;
  try {
    points = JSON.parse(plot.dataset.points || "[]");
  } catch {
    continue;
  }
  if (!Array.isArray(points) || points.length === 0) continue;

  const line = plot.querySelector(".overview-hover-line");
  const dot = plot.querySelector(".overview-hover-dot");
  const tip = plot.querySelector(".overview-tooltip");
  if (!line || !dot || !tip) continue;

  const hide = () => {
    line.hidden = true;
    dot.hidden = true;
    tip.hidden = true;
  };

  const showAt = clientX => {
    const rect = plot.getBoundingClientRect();
    if (rect.width <= 0) return;
    const pct = Math.min(100, Math.max(0, ((clientX - rect.left) / rect.width) * 100));
    let best = points[0];
    let bestDist = Math.abs(points[0].x - pct);
    for (let i = 1; i < points.length; i++) {
      const dist = Math.abs(points[i].x - pct);
      if (dist < bestDist) {
        best = points[i];
        bestDist = dist;
      }
    }
    line.style.left = `${best.x}%`;
    dot.style.left = `${best.x}%`;
    dot.style.top = `${best.y}%`;
    tip.textContent = `${best.v} · ${best.t}`;
    line.hidden = false;
    dot.hidden = false;
    tip.hidden = false;

    const tipWidth = tip.offsetWidth;
    const anchorX = (best.x / 100) * rect.width;
    const clamped = Math.min(Math.max(anchorX, tipWidth / 2 + 4), Math.max(tipWidth / 2 + 4, rect.width - tipWidth / 2 - 4));
    tip.style.left = `${clamped}px`;
  };

  plot.addEventListener("pointermove", event => showAt(event.clientX));
  plot.addEventListener("pointerdown", event => showAt(event.clientX));
  plot.addEventListener("pointerleave", hide);
  plot.addEventListener("pointercancel", hide);
}
