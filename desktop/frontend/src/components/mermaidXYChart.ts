const SVG_NS = "http://www.w3.org/2000/svg";
const LABEL_GAP = 10;

export function mermaidXYChartTheme(dark: boolean) {
  const labelColor = dark ? "#b0bed1" : "#475569";
  const axisColor = dark ? "#526279" : "#a1aec0";
  return {
    backgroundColor: dark ? "#111319" : "#ffffff",
    titleColor: dark ? "#f4f5f7" : "#172437",
    xAxisLabelColor: labelColor,
    xAxisTitleColor: labelColor,
    xAxisTickColor: axisColor,
    xAxisLineColor: axisColor,
    yAxisLabelColor: labelColor,
    yAxisTitleColor: labelColor,
    yAxisTickColor: axisColor,
    yAxisLineColor: axisColor,
    plotColorPalette: dark
      ? "#7aafff, #5ad5bd, #ffa779, #c7a6ff, #f891b0, #b9d47b"
      : "#2563c8, #0b796c, #b54a20, #7946a8, #a63358, #526b22",
  };
}

function fitTitle(svg: SVGSVGElement, main: SVGGElement): void {
  const title = main.querySelector<SVGTextElement>(":scope > .chart-title > text");
  const viewBox = svg.viewBox.baseVal;
  if (!title || !title.transform.baseVal.numberOfItems || viewBox.width <= 32) return;

  // Mermaid can position a long title relative to its measured width rather
  // than the chart width. Center it on the actual viewport before it is shown.
  const position = title.transform.baseVal.getItem(0);
  position.setTranslate(viewBox.x + viewBox.width / 2, position.matrix.f);
  const fullTitle = title.getAttribute("data-reasonix-title") ?? title.textContent ?? "";
  title.setAttribute("data-reasonix-title", fullTitle);
  title.textContent = fullTitle;
  title.removeAttribute("textLength");
  title.removeAttribute("lengthAdjust");
  title.setAttribute("font-weight", "600");
  const availableWidth = viewBox.width - 32;
  if (title.getComputedTextLength() > availableWidth) {
    // Retain the font's proportions. An ellipsis and accessible full title are
    // preferable to compressing hundreds of glyphs into unreadable text.
    const glyphs = Array.from(fullTitle);
    let low = 0, high = glyphs.length;
    while (low < high) {
      const middle = Math.ceil((low + high) / 2);
      title.textContent = glyphs.slice(0, middle).join("") + "…";
      if (title.getComputedTextLength() <= availableWidth) low = middle;
      else high = middle - 1;
    }
    title.textContent = glyphs.slice(0, low).join("") + "…";
    title.setAttribute("aria-label", fullTitle);
    let tooltip = svg.querySelector<SVGTitleElement>("title.reasonix-xy-title");
    if (!tooltip) {
      tooltip = document.createElementNS(SVG_NS, "title");
      tooltip.setAttribute("class", "reasonix-xy-title");
      svg.prepend(tooltip);
    }
    tooltip.textContent = fullTitle;
  }
}

function addGrid(main: SVGGElement, dark: boolean): void {
  const plot = main.querySelector(":scope > .plot");
  const axis = main.querySelector<SVGPathElement>(":scope > .bottom-axis > .axis-line > path");
  const ticks = main.querySelectorAll<SVGPathElement>(":scope > .left-axis > .ticks > path");
  if (!plot || !axis || !ticks.length) return;

  const { x, width } = axis.getBBox();
  if (width <= 0) return;
  main.querySelectorAll(":scope > .mermaid-xy-grid").forEach(grid => grid.remove());
  const grid = document.createElementNS(SVG_NS, "path");
  grid.setAttribute("class", "mermaid-xy-grid");
  grid.setAttribute("d", Array.from(ticks, (tick) => `M ${x},${tick.getBBox().y} h ${width}`).join(" "));
  grid.setAttribute("aria-hidden", "true");
  grid.setAttribute("fill", "none");
  grid.setAttribute("stroke", dark ? "#343e50" : "#dce4ee");
  grid.setAttribute("stroke-dasharray", "3 5");
  plot.before(grid);
}

function insetEdgeLabel(label: SVGTextElement, viewBox: DOMRect): void {
  if (!label.transform.baseVal.numberOfItems) return;
  const position = label.transform.baseVal.getItem(0);
  const { e: originX, f: originY } = position.matrix;
  const bounds = label.getBBox();
  const leftOverflow = viewBox.x + 6 - originX - bounds.x;
  const rightOverflow = originX + bounds.x + bounds.width - (viewBox.x + viewBox.width - 6);
  const offset = Math.max(0, leftOverflow) - Math.max(0, rightOverflow);
  if (offset) position.setTranslate(originX + offset, originY);
}

export function prepareMermaidXYChart(svg: SVGSVGElement, dark: boolean): (() => void) | undefined {
  if (svg.getAttribute("aria-roledescription") !== "xychart") return;
  // Unknown upstream structure degrades to the native Mermaid drawing.
  svg.setAttribute("data-reasonix-xy-ready", "true");
  const main = svg.querySelector<SVGGElement>(":scope > g.main, :scope > g[data-mermaid-pan-zoom-viewport] > g.main");
  if (!main) return;

  fitTitle(svg, main);
  addGrid(main, dark);
  for (const line of main.querySelectorAll(":scope > .plot > g[class^='line-plot-'] > path")) {
    line.setAttribute("stroke-width", "2.75");
    line.setAttribute("stroke-linecap", "round");
    line.setAttribute("stroke-linejoin", "round");
  }

  const axis = main.querySelector(":scope > :is(.bottom-axis, .top-axis)");
  if (!axis) return;
  const labels = Array.from(axis.querySelectorAll<SVGTextElement>(":scope > .label > text"));
  const ticks = axis.querySelectorAll(":scope > .ticks > path");
  if (labels.length < 2) return;
  svg.removeAttribute("data-reasonix-xy-ready");
  insetEdgeLabel(labels[0], svg.viewBox.baseVal);
  insetEdgeLabel(labels[labels.length - 1], svg.viewBox.baseVal);

  return () => {
    const frame = svg.getBoundingClientRect();
    if (frame.width <= 0 || frame.height <= 0) return;
    // Hidden SVG labels still have measurable bounds. Read all positions
    // before writing visibility so resizing does not alternate layout reads and writes.
    const bounds = labels.map((label) => label.getBoundingClientRect());
    const last = bounds[bounds.length - 1];
    const reserveLast = last.left >= frame.left && last.right <= frame.right
      && bounds[0].right + LABEL_GAP <= last.left;
    let right = frame.left;
    for (const [index, box] of bounds.entries()) {
      const limit = reserveLast && index < bounds.length - 1 ? last.left - LABEL_GAP : frame.right;
      const show = box.left >= right && box.right <= limit;
      if (show) right = box.right + LABEL_GAP;
      const visibility = show ? "visible" : "hidden";
      labels[index].setAttribute("visibility", visibility);
      if (labels.length === ticks.length) ticks[index].setAttribute("visibility", visibility);
    }
    svg.setAttribute("data-reasonix-xy-ready", "true");
  };
}
