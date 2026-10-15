export function arrangeModels(list, draft, draw) {
  const picks = [...list.querySelectorAll(".mchip.on")];
  if (picks.length < 2) return;
  const visible = new Set(picks.map((c) => c.dataset.modelId));

  const reorder = (chip, to) => {
    const from = picks.indexOf(chip);
    if (to === from || to < 0 || to >= picks.length) return;
    const next = picks.map((c) => c.dataset.modelId);
    next.splice(to, 0, ...next.splice(from, 1));
    // The filter can hide a pick between two that moved. Keep its slot.
    let index = 0;
    draft.chosen = draft.chosen.map((id) => visible.has(id) ? next[index++] : id);
    draw(true);
    list.querySelector(`[data-model-id="${CSS.escape(chip.dataset.modelId)}"]`)?.focus();
  };
  const hint = t("Drag to reorder · Alt+arrow keys to move");
  for (const chip of picks) {
    chip.classList.add("mchip-sortable");
    chip.title += (chip.title ? "\n" : "") + hint;
    chip.setAttribute("aria-description", hint);
    chip.onkeydown = (e) => {
      const step = { ArrowLeft: -1, ArrowUp: -1, ArrowRight: 1, ArrowDown: 1 }[e.key];
      if (!e.altKey || !step) return;
      e.preventDefault();
      reorder(chip, picks.indexOf(chip) + step);
    };
    const grip = el("span", "mchip-grip");
    grip.setAttribute("aria-hidden", "true");
    chip.append(grip);
    chip.onpointerdown = (e) => {
      // A new primary press ends the click suppression from a cancelled drag.
      if (e.button === 0 && e.isPrimary !== false) delete chip.dataset.dragged;
      if (e.pointerType !== "touch" || e.target === grip) dragModel(e, chip, list, picks, (to) => reorder(chip, to));
    };
  }
}

function dragModel(e, chip, list, picks, commit) {
  if (e.button !== 0 || e.isPrimary === false || list.classList.contains("sorting-models")) return;
  const { clientX: x0, clientY: y0, pointerId: pointer } = e, t0 = performance.now();
  const { scroll, speedAt } = dragScroll(list.scrollHeight > list.clientHeight ? chip : list);
  let x = x0, y = y0, target, after, frame = 0, time = 0, farthest = 0, dragging = false;

  const mark = () => {
    target?.removeAttribute("data-model-drop");
    // Pointer capture sends the events to the dragged chip. Hit-test the
    // rendered list to find where the pointer actually is.
    const hit = document.elementFromPoint(x, y);
    target = hit?.closest(".mchip-sortable");
    if (!target || !list.contains(target) || target === chip) {
      target = null;
      return;
    }
    const rect = target.getBoundingClientRect();
    after = x >= rect.left + rect.width / 2;
    target.dataset.modelDrop = after ? "after" : "before";
  };
  const paint = (now) => {
    frame = 0;
    if (!chip.isConnected) return finish(false);
    const speed = speedAt(y);
    if (speed) scroll.scrollTop += speed * Math.min(32, time ? now - time : 16) * .6;
    mark();
    time = now;
    if (speed) frame = requestAnimationFrame(paint);
  };
  const move = (ev) => {
    if (ev.pointerId !== pointer) return;
    if (!chip.isConnected) return finish(false);
    x = ev.clientX;
    y = ev.clientY;
    farthest = Math.max(farthest, Math.hypot(x - x0, y - y0));
    if (!dragging) {
      if (farthest < 4) return;
      dragging = true;
      chip.dataset.dragged = "1";
      list.classList.add("sorting-models");
      getSelection()?.removeAllRanges();
      chip.setPointerCapture(pointer);
    }
    ev.preventDefault();
    if (!frame) frame = requestAnimationFrame(paint);
  };
  const finish = (save, ev) => {
    if (ev?.pointerId != null && ev.pointerId !== pointer) return;
    off();
    cancelAnimationFrame(frame);
    if (!dragging) return;
    if (chip.hasPointerCapture(pointer)) chip.releasePointerCapture(pointer);
    if (save && farthest < 12 && tapLike(t0, x0, y0, ev)) { save = false; delete chip.dataset.dragged; }
    if (save && chip.isConnected) { x = ev.clientX; y = ev.clientY; mark(); }
    target?.removeAttribute("data-model-drop");
    list.classList.remove("sorting-models");
    if (save && chip.isConnected && target) {
      const from = picks.indexOf(chip), at = picks.indexOf(target);
      commit(at + Number(after) - Number(from < at));
    }
  };
  const off = dragListen(chip, move, finish);
}
