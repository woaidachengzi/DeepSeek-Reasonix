// Native own-window resize, with product question navigation for reader setup.
(async () => {
  const check = (value, message) => { if (!value) throw Error(message); };
  const frame = () => new Promise(resolve => requestAnimationFrame(resolve));
  const wait = async (predicate, timeout = 10000) => {
    const deadline = performance.now() + timeout;
    do {
      const value = predicate();
      if (value) return value;
      await frame();
    } while (performance.now() < deadline);
    throw Error(`resize fixture timeout (${window.__navigationPhase})`);
  };
  const send = report => window.webkit.messageHandlers.result.postMessage(JSON.stringify(report));
  window.__navigationPhase = 'resize-topic';
  const topic = await wait(() => [...document.querySelectorAll('.project-tree__topic-main')]
    .find(element => element.textContent.includes('bench:windowed-1000t')), 30000);
  topic.click();
  const scroller = await wait(() => {
    const element = document.querySelector('.transcript');
    return element?.textContent.includes('Windowed turn 1000')
      && element.querySelector('[data-transcript-render-mode="windowed"]')
      && !document.querySelector('.transcript-navigation-overlay') && element;
  }, 30000);
  await wait(() => document.hasFocus() && document.visibilityState === 'visible');
  const rail = document.querySelector('.jump-scroll');
  check(rail, 'question rail missing');
  const writes = [];
  window.__REASONIX_TRANSCRIPT_SCROLL_WRITE__ = write => writes.push(write);
  const initial = scroller.scrollTop;
  const rect = rail.getBoundingClientRect();
  rail.dispatchEvent(new MouseEvent('mousedown', { button: 0, clientX: rect.left + rect.width / 2,
    clientY: rect.top + rect.height / 2, bubbles: true, cancelable: true }));
  document.dispatchEvent(new MouseEvent('mouseup', { button: 0, bubbles: true }));
  window.__navigationPhase = 'resize-reader';
  await wait(() => writes.some(write => write.owner === 'question-jump' && ['accepted', 'native-clamp', 'no-op'].includes(write.outcome))
    && Math.abs(scroller.scrollTop - initial) > scroller.clientHeight
    && !document.querySelector('.transcript-navigation-overlay'));

  function geometry() {
    const viewport = scroller.getBoundingClientRect();
    const blocks = [...scroller.querySelectorAll('[data-transcript-block-key]')];
    const visible = [];
    for (const block of blocks) {
      const r = block.getBoundingClientRect();
      if (r.bottom > viewport.top + 0.5 && r.top < viewport.bottom - 0.5) {
        visible.push({ key: block.dataset.transcriptBlockKey, offset: r.top - viewport.top, height: r.height });
      }
    }
    visible.sort((a, b) => a.offset - b.offset);
    const signature = [scroller.clientWidth, scroller.scrollHeight, scroller.scrollTop,
      ...visible.flatMap(block => [block.key, Math.round(block.offset * 10), Math.round(block.height * 10)])].join('|');
    return { visible, signature, mounted: blocks.length, width: scroller.clientWidth };
  }
  const times = [], transitions = [];
  let frameCount = 0, blankFrames = 0, maxMounted = 0;
  let geometryTime = 0;
  let measured;
  let active = true;
  function sample(time) {
    if (!active) return;
    const started = performance.now();
    measured = geometry();
    geometryTime += performance.now() - started;
    if (!measured.visible.length) blankFrames++;
    maxMounted = Math.max(maxMounted, measured.mounted);
    frameCount++;
    times.push(time);
    requestAnimationFrame(sample);
  }
  requestAnimationFrame(sample);
  async function stable(width) {
    let previous, repeats = 0, previousFrame = 0;
    return wait(() => {
      if (frameCount === previousFrame) return false;
      previousFrame = frameCount;
      const ready = innerWidth === width && measured?.visible.length
        && !document.querySelector('.transcript-navigation-overlay');
      repeats = ready && measured.signature === previous ? repeats + 1 : 0;
      previous = measured?.signature;
      return repeats >= 3 && measured;
    });
  }
  let before = await stable(1200);
  for (const width of [860, 1200, 860, 1200, 860, 1200]) {
    window.__navigationPhase = `resize-${width}`;
    const anchor = before.visible[0];
    const started = performance.now();
    let resizedAt;
    const onResize = () => { if (innerWidth === width) resizedAt ??= performance.now(); };
    window.addEventListener('resize', onResize);
    try {
      const reply = await window.webkit.messageHandlers.resizeFixture.postMessage(width);
      const after = await stable(width);
      const settled = performance.now();
      check(Number.isFinite(resizedAt) && Number.isFinite(reply.hostSetSizeMs) && after.width !== before.width,
        'native resize did not produce a transcript reflow');
      const anchorAfter = after.visible.find(block => block.key === anchor.key);
      const delta = anchorAfter && Math.abs(anchorAfter.offset - anchor.offset);
      transitions.push({ width, transcriptWidth: after.width, hostSetSizeMs: reply.hostSetSizeMs,
        resizeEventMs: resizedAt - started, resizeToStableMs: settled - resizedAt, landingMs: settled - started,
        anchorDeltaPx: delta ?? null, anchorBefore: anchor, anchorAfter: anchorAfter ?? null });
      before = after;
    } finally {
      window.removeEventListener('resize', onResize);
    }
  }
  active = false;
  const intervals = times.slice(1).map((value, index) => value - times[index]).sort((a, b) => a - b);
  const anchorPassed = transitions.every(({ anchorDeltaPx }) => anchorDeltaPx !== null && anchorDeltaPx <= 4);
  const focused = document.hasFocus() && document.visibilityState === 'visible';
  send({ passed: anchorPassed && focused && blankFrames === 0 && maxMounted <= 40,
    scope: 'Native own-window resize in a shared production Transcript. Includes resize command IPC and a stable-frame floor, not isolated browser layout or paint cost. Synthetic history, no physical input or model/sidecar IPC.',
    url: location.href, title: document.title, focused, transitions, anchorPassed, blankFrames, maxMounted, frameCount, geometryTime,
    rafIntervalMs: { p50: intervals[Math.floor(intervals.length * .5)], p95: intervals[Math.floor(intervals.length * .95)],
      max: intervals.at(-1), over50: intervals.filter(value => value > 50).length },
    console: window.__qaConsole ?? [], errors: window.__qaErrors ?? [] });
})().catch(error => window.webkit.messageHandlers.result.postMessage(JSON.stringify({
  passed: false, error: String(error), phase: window.__navigationPhase, stack: error.stack,
})));
