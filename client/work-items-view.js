import { createViewRefreshPresentation } from "./view-refresh-presentation.js";
import { createWorkItemsScroll } from "./work-items-scroll.js";
import {
  loadWorkItemSearchHistory,
  workItemMatchesSearch,
} from "./work-item-search.js";

const cacheFeedback = (label = "") =>
  label === "Saved data" || label === "Saved data · refreshing"
    ? ""
    : label === "Saved data · offline"
      ? "Offline · showing cached data"
      : label;
const esc = (s) =>
  String(s ?? "").replace(
    /[&<>"']/g,
    (c) =>
      ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[
        c
      ],
  );
// Stored text as an untouched form field holds it: a textarea reads CR and
// CRLF as LF, and HTML drops one leading newline from its initial text.
const asField = (text) =>
  String(text ?? "")
    .replace(/\r\n?/g, "\n")
    .replace(/^\n/, "");
const statuses = {
  open: "Open",
  in_progress: "In progress",
  blocked: "Blocked",
  done: "Done",
  dismissed: "Dismissed",
};
const priorities = {
  low: "Low",
  normal: "Normal",
  high: "High",
  urgent: "Urgent",
};
// The hub's page limit (api.MaxLimit).
const PAGE_LIMIT = 200;
// A changes read asks for pages of at most PAGE_LIMIT items and follows the
// hub's more for at most this many pages before it yields; the next read
// continues from the cursor reached (bug wi_faa1b0c32280253c).
const FOLLOW_PAGES = 10;
// While the view is hidden, relevant notices bring its list in memory current
// at most once per this many ms (the cached client's refresh interval).
const HIDDEN_FOLLOW_MS = 20000;
// A list longer than this renders a window: the rows near the viewport, with
// spacers holding the height of the rest (bug wi_faa1b0c32280253c, k4). A full
// render of 1,089 rows from memory took 160 ms median and 241 ms max in WebKit
// (docs/measurements/tab-memory-2026-11-02.md); 500 rows fit the 100 ms
// budget, so shorter lists render whole.
const WINDOW_MIN_ROWS = 500;
// Rows are rendered this far above and below the viewport, and the window
// moves once the viewport comes within half of it.
const WINDOW_OVERSCAN_PX = 800;
// The height assumed for a row not yet rendered, until rows are measured.
const ROW_ESTIMATE_PX = 60;
// Feed events that cannot change a work-item row. Every other event, and a
// cache notice, asks the hub for the items changed since the list's cursor.
const ROW_NEUTRAL_EVENTS = new Set([
  "heartbeat",
  "message",
  "agent_added",
  "started",
  "running",
  "done",
  "needs_input",
  "closed",
  "exited",
  "retired",
  "resumed",
  "agent_cleanup",
]);
const parseCursor = (cursor) => {
  const match = /^(\d+)\.(\d+)$/.exec(cursor ?? "");
  return match ? [Number(match[1]), Number(match[2])] : null;
};
// The componentwise minimum of two "CHANGE.DISPATCH" cursors: the oldest
// point every page of a read is current from. null when either is missing.
export function minCursor(a, b) {
  const x = parseCursor(a),
    y = parseCursor(b);
  if (!x || !y) return null;
  return `${Math.min(x[0], y[0])}.${Math.min(x[1], y[1])}`;
}
// Whether cursor b is past a: no part behind and one part ahead.
const advances = (a, b) => {
  const x = parseCursor(a),
    y = parseCursor(b);
  return (
    !!x && !!y && y[0] >= x[0] && y[1] >= x[1] && (y[0] > x[0] || y[1] > x[1])
  );
};
const options = (values, selected) =>
  Object.entries(values)
    .map(
      ([id, label]) =>
        `<option value="${esc(id)}" ${id === selected ? "selected" : ""}>${esc(label)}</option>`,
    )
    .join("");

// The hub owns records. This view retains only filters and in-flight form drafts.
export function createWorkItemsView({
  kind,
  client,
  dialog,
  closeDialog,
  notice,
  configure,
  openBoard,
  draftPersistence,
  hiddenFollowMs = HIDDEN_FOLLOW_MS,
}) {
  const plural = kind === "bug" ? "Bugs" : "Features",
    singular = kind === "bug" ? "Bug" : "Feature";
  let root,
    visible = false,
    generation = 0,
    subscription,
    tasks = [],
    items = [],
    scope = "",
    state = "",
    query = "",
    loading = false,
    again = false,
    // While a first load or a filter change is still fetching later pages,
    // the rows of the pages already read are on screen (bug wi_782e0ea7627f9fca).
    morePages = false,
    // The filter whose complete list is on screen; a refresh of it keeps that
    // list until the replacement is complete.
    completeKey = "",
    // The filter of the last full render, and the reload whose first page has
    // been shown.
    renderedKey = "",
    // The filter the items in memory belong to. Rows of any other filter are
    // never rendered.
    itemsKey = "",
    shownGeneration = 0,
    // The change cursor of the complete list on screen, and whether a
    // changes read is waiting behind a read in flight.
    listCursor = null,
    followAgain = false,
    // A reload that a reset or malformed changes read asked for is
    // not followed by another changes read: the next one waits for the next
    // relevant notice, so a failing or resetting hub cannot loop.
    fallbackReload = false,
    listScheduled = false,
    // A repaint the presentation released while a read was loading. The
    // read may end without a render of its own, so its end paints it.
    heldRender = false,
    // The list in memory outlives the DOM (bug wi_faa1b0c32280253c): hiding
    // the view keeps items, their filter, cursor and the subscription, and
    // relevant notices while hidden apply changes to memory at most once per
    // hiddenFollowMs. memoryClient is the client the list was read from; a
    // different client means the data is gone and the list is read again.
    memoryClient = null,
    subscriptionClient = null,
    hiddenPending = false,
    hiddenTimer = null,
    hiddenFollowAt = 0,
    // The windowed list: the filtered rows it covers, the range rendered and
    // the scroll position the next window is computed for.
    windowed = null,
    windowRange = null,
    windowFrame = 0,
    pendingScrollTop = null,
    rowGap = null,
    pendingAnchor = null,
    // The scroller width the row heights were measured at, and the first row
    // on screen as last seen at that width.
    rowWidth = 0,
    windowAnchor = null,
    windowSize = null,
    narrativeGeneration = 0,
    searchGeneration = 0,
    searchLoading = false,
    searchMore = false;
  const searchHistory = new Map();
  // Measured row heights by item id, for the window's spacers.
  const rowHeights = new Map();
  const windowListened = new WeakSet();
  const presentation = createViewRefreshPresentation({
    render: () => {
      if (!visible) return;
      if (!loading || morePages) render();
      else heldRender = true;
    },
  });
  const project = (id) => tasks.find((t) => t.id === id);
  const filterKey = () => JSON.stringify([scope, state]);
  const itemScroll = createWorkItemsScroll({
    getContainer: () => root?.querySelector?.(".work-items-main"),
    render: () => render(),
    canRender: () => visible && (!loading || morePages),
  });
  function mount(container) {
    root = container;
    presentation.mount(container);
  }
  // Hiding stops DOM work only. A read in flight is dropped (its list and
  // cursor stay as they were) and one background read takes its place, and
  // the complete list, its cursor and the subscription stay, so notices keep
  // it current in memory and a return shows it at once. Every tab switch
  // hides every view: one already hidden keeps its background read, waiting
  // notice and timer.
  function hide() {
    const wasVisible = visible;
    itemScroll.interrupt();
    presentation.interrupt({ capture: wasVisible });
    if (!wasVisible) return;
    const unread = loading || again || followAgain;
    visible = false;
    generation++;
    searchGeneration++;
    loading = false;
    again = false;
    morePages = false;
    renderedKey = "";
    followAgain = false;
    fallbackReload = false;
    heldRender = false;
    hiddenPending = false;
    hiddenFollowAt = Date.now();
    clearTimeout(hiddenTimer);
    hiddenTimer = null;
    if (unread && memoryValid()) {
      hiddenPending = true;
      scheduleHiddenFollow();
    }
  }
  // The list in memory may be shown and followed: it was read complete for
  // the current filter, by the current client, and carries a cursor.
  function memoryValid() {
    const c = client(),
      key = filterKey();
    return Boolean(
      c &&
      c === memoryClient &&
      typeof c.listWorkItemChanges === "function" &&
      listCursor &&
      completeKey === key &&
      itemsKey === key,
    );
  }
  function forgetMemory() {
    completeKey = "";
    listCursor = null;
    memoryClient = null;
  }
  function stopSubscription() {
    subscription?.stop();
    subscription = null;
    subscriptionClient = null;
  }
  function subscribe() {
    const c = client();
    if (subscription && subscriptionClient === c) return;
    stopSubscription();
    if (!c) return;
    subscriptionClient = c;
    subscription = c.subscribe(
      "",
      (events) => {
        if (
          events?.length &&
          !events.some((event) => !ROW_NEUTRAL_EVENTS.has(event?.kind))
        )
          return;
        if (visible) void follow();
        else {
          hiddenPending = true;
          scheduleHiddenFollow();
        }
      },
      // Hidden, this view must not count as the one that heard a change.
      { onError: () => {}, background: () => !visible },
    );
  }
  // At most one background changes read per hiddenFollowMs, counted from
  // the last one or from hiding, so a burst of notices is one read.
  function scheduleHiddenFollow() {
    if (visible || hiddenTimer) return;
    hiddenTimer = setTimeout(
      () => {
        hiddenTimer = null;
        if (visible || !hiddenPending) return;
        hiddenPending = false;
        hiddenFollowAt = Date.now();
        void follow();
      },
      Math.max(0, hiddenFollowAt + hiddenFollowMs - Date.now()),
    );
  }
  async function show(taskId) {
    const previous = filterKey();
    if (taskId !== undefined) scope = taskId || "";
    if (visible && renderedKey && filterKey() !== previous) filterChanged();
    const returning = !visible;
    visible = true;
    clearTimeout(hiddenTimer);
    hiddenTimer = null;
    hiddenPending = false;
    if (subscriptionClient !== client()) stopSubscription();
    // A return to the list in memory paints it before the first await, with
    // no page reads, then one changes read brings it current.
    if (returning && root && memoryValid()) {
      render();
      // Notices while hidden dropped the changed items' search text.
      if (query.trim()) void enrichSearchHistory();
      subscribe();
      await follow();
      return;
    }
    // A return without a usable list starts clean: a background read still
    // running is dropped, and each page is shown as it arrives.
    if (returning) {
      generation++;
      loading = false;
      again = false;
      followAgain = false;
      itemsKey = "";
      forgetMemory();
    }
    // An empty root means a fresh tab switch. Paint the loading shell before
    // the first await, so the tab shows at once even with nothing cached; the
    // first render, error or no-client markup replaces it.
    if (client() && root && !root.firstElementChild) paintShell();
    await reload();
    if (visible) subscribe();
  }
  function paintShell() {
    const noun = plural.toLowerCase();
    root.innerHTML = `<div class="board mode-board work-items-view" data-view-shell aria-busy="true"><aside class="board-rail work-items-rail" aria-label="Projects"><div class="board-rail-head"><span class="eyebrow">PROJECTS</span><button type="button" title="New ${singular.toLowerCase()}" aria-label="New ${singular.toLowerCase()}" disabled>＋</button></div></aside><section class="board-thread work-items-main"><div class="board-head work-items-head${kind === "feature" ? " feature-head" : ""}"><div class="view-heading"><div class="work-items-heading"><span class="eyebrow">${scope ? "PROJECT" : "ALL PROJECTS"}</span><h2>${plural}</h2></div><div class="work-items-controls"><label class="work-items-search"><span class="sr-only">Search ${noun}</span><input type="search" value="${esc(query)}" placeholder="Search ${noun}" autocomplete="off" disabled></label><label class="work-items-project-select"><span>Project</span><select disabled><option>All projects</option></select></label><label class="work-items-status-select"><span>Status</span><select disabled><option>${esc(statuses[state] || "All statuses")}</option></select></label><button class="primary" disabled>＋ New ${singular.toLowerCase()}</button></div></div><p class="fine" role="status">Loading ${noun}…</p></div></section></div>`;
  }
  async function reload() {
    if (!visible || !root) return;
    if (loading) {
      again = true;
      return;
    }
    if (!client()) {
      itemScroll.interrupt();
      presentation.interrupt();
      root.innerHTML = `<div class="mode-empty"><span class="eyebrow">${plural.toUpperCase()}</span><h2>Connect a project hub.</h2><button data-items-configure>Configure project hub</button></div>`;
      root.querySelector("button").onclick = configure;
      return;
    }
    loading = true;
    again = false;
    followAgain = false;
    const token = ++generation;
    const readClient = client();
    const filter = { taskId: scope, status: state };
    const afterFallback = fallbackReload;
    fallbackReload = false;
    let followNext = false;
    try {
      const nextTasks = await client().listTasks(),
        next = [];
      if (!visible || token !== generation) return;
      const key = JSON.stringify([filter.taskId, filter.status]);
      // Without a complete list for this filter on screen (a first load, a
      // tab revisit or a filter change) each page is shown as it arrives.
      const progressive = completeKey !== key;
      let after = 0,
        fullPage = 0,
        cursor;
      for (;;) {
        // Followed: this view keeps its pages current by changes reads.
        const page = await client().listWorkItems(
          {
            kind,
            ...filter,
            after,
            limit: PAGE_LIMIT,
          },
          { followed: true },
        );
        if (!visible || token !== generation) return;
        next.push(...page.items);
        cursor =
          cursor === undefined
            ? parseCursor(page.cursor) && page.cursor
            : minCursor(cursor, page.cursor);
        // The hub names a next cursor on every non-empty page, so the list
        // ends at an empty page, or at a page shorter than an earlier one of
        // this read: a hub that pages below PAGE_LIMIT still reads every page.
        if (
          !page.items.length ||
          !page.next ||
          page.next <= after ||
          (fullPage && page.items.length < Math.min(PAGE_LIMIT, fullPage))
        )
          break;
        fullPage = Math.max(fullPage, page.items.length);
        after = page.next;
        // A filter change while this read pages keeps it on its own filter,
        // and none of its pages is shown; the new filter reads after it.
        if (progressive && filter.taskId === scope && filter.status === state)
          showPage(token, key, nextTasks, next, true);
      }
      if (filter.taskId !== scope || filter.status !== state) {
        again = true;
        return;
      }
      completeKey = key;
      listCursor = cursor || null;
      memoryClient = readClient;
      // Cached pages may be older than the hub: a changes read brings them
      // current, unless this reload is itself the fallback of one. A client
      // without changes reads reads pages from the hub and follows nothing.
      followNext =
        !afterFallback &&
        Boolean(listCursor) &&
        typeof client()?.listWorkItemChanges === "function";
      if (shownGeneration === token) {
        showPage(token, key, nextTasks, next, false);
        return;
      }
      morePages = false;
      tasks = nextTasks;
      items = next;
      itemsKey = key;
      searchGeneration++;
      // Work-item notifications also cover separately versioned narrative and
      // message writes. A successful hub refresh is therefore the cache
      // boundary even when the item revision itself did not change.
      searchHistory.clear();
      render();
      if (query.trim()) void enrichSearchHistory();
    } catch (error) {
      if (!visible || token !== generation) return;
      morePages = false;
      forgetMemory();
      renderedKey = "";
      itemScroll.interrupt();
      presentation.interrupt();
      root.innerHTML = `<div class="mode-empty"><span class="eyebrow">${plural.toUpperCase()}</span><h2>Hub unavailable.</h2><p class="launcher-intro" role="alert">${esc(error.message)}</p><button data-items-retry>Retry</button></div>`;
      root.querySelector("button").onclick = reload;
    } finally {
      if (token === generation) {
        loading = false;
        if (again) void reload();
        else {
          itemScroll.flush();
          if (followNext || followAgain) void follow();
        }
      }
    }
  }
  // Brings the complete list in memory current with changes reads: an item
  // still matching the status filter replaces its row or is inserted by seq,
  // and one that no longer matches leaves. The read asks for pages and
  // follows the hub's more, up to FOLLOW_PAGES; past them the next read goes
  // on from the cursor reached. A visible view repaints once, at the end; a
  // hidden one changes memory only. Without a cursor (an older hub), or on a
  // reset or malformed answer, a visible view reloads the whole list from the
  // hub, and a hidden one forgets its list so its next show reads it again. A
  // failed read keeps the list until the next notice.
  async function follow() {
    if (!root) return;
    if (loading) {
      followAgain = true;
      return;
    }
    const c = client();
    const key = filterKey();
    if (
      !c?.listWorkItemChanges ||
      !listCursor ||
      completeKey !== key ||
      itemsKey !== key ||
      c !== memoryClient
    ) {
      if (!visible) {
        forgetMemory();
        if (c !== subscriptionClient) stopSubscription();
        return;
      }
      // The reload this falls back to never follows on its own, so a client
      // without changes reads cannot alternate the two.
      if (!c?.listWorkItemChanges) fallbackReload = true;
      return reload();
    }
    loading = true;
    followAgain = false;
    const token = ++generation;
    const filter = { taskId: scope, status: state };
    let fallback = false,
      tasksChanged = false,
      itemsChanged = false;
    try {
      const read = (since) =>
        c.listWorkItemChanges({
          kind,
          taskId: filter.taskId,
          since,
          limit: PAGE_LIMIT,
        });
      const [nextTasks, first] = await Promise.all([
        c.listTasks(),
        read(listCursor),
      ]);
      if (token !== generation) return;
      // A filter change reads the new filter, which may follow as usual.
      if (filterKey() !== key) {
        again = true;
        return;
      }
      tasksChanged = JSON.stringify(nextTasks) !== JSON.stringify(tasks);
      tasks = nextTasks;
      let changes = first;
      for (let page = 1; ; page++) {
        if (
          !changes?.changes ||
          changes.reset ||
          !parseCursor(changes.cursor) ||
          !Array.isArray(changes.items) ||
          // A page that names more must move past its since, or the reads
          // would never end.
          (changes.more && !advances(listCursor, changes.cursor))
        ) {
          fallback = true;
          return;
        }
        // Each page is applied with its cursor, so a later failed page
        // keeps what the earlier ones brought.
        let next = items;
        for (const item of changes.items) {
          if (item.kind && item.kind !== kind) continue;
          if (next === items) next = items.slice();
          const at = next.findIndex((entry) => entry.id === item.id);
          const keep = !filter.status || item.status === filter.status;
          if (at >= 0) {
            if (keep) next[at] = item;
            else next.splice(at, 1);
          } else if (keep) {
            const before = next.findIndex((entry) => entry.seq > item.seq);
            next.splice(before < 0 ? next.length : before, 0, item);
          }
          // Only a changed item's search text can be out of date.
          searchHistory.delete(item.id);
        }
        if (next !== items) itemsChanged = true;
        items = next;
        listCursor = changes.cursor;
        // A hub without paged reads names no more: its answer is complete.
        if (!changes.more) break;
        if (page >= FOLLOW_PAGES) {
          followAgain = true;
          break;
        }
        changes = await read(listCursor);
        if (token !== generation) return;
        if (filterKey() !== key) {
          again = true;
          return;
        }
      }
    } catch {
      // A failed read (offline, a hub error) keeps the rows and cursor on
      // screen: the saved pages may be older than them. The next relevant
      // notice asks again.
    } finally {
      if (token === generation) {
        loading = false;
        if (visible) {
          // A filter change already shows the new filter's loading state.
          if (!fallback && !again) {
            // heldRender: a control released during this read, which found
            // no change or failed, still has its held repaint to paint.
            if (tasksChanged || heldRender) render();
            else if (itemsChanged) updateList();
            if (itemsChanged && query.trim()) void enrichSearchHistory();
          }
          if (fallback) fallbackReload = true;
          if (fallback || again) void reload();
          else if (followAgain) void follow();
          else itemScroll.flush();
        } else if (fallback) {
          // The hub cannot bring this list current: a return reads it again.
          forgetMemory();
          followAgain = false;
        } else if (followAgain) {
          followAgain = false;
          hiddenPending = true;
          scheduleHiddenFollow();
        }
      }
    }
  }
  // Shows the pages read so far. The first page of a reload starts a new
  // search cache and renders the whole view; later pages, and the last,
  // repaint only the list, at most once a frame.
  function showPage(token, key, nextTasks, next, pending) {
    const added = itemsKey !== key || next.length !== items.length;
    tasks = nextTasks;
    items = next.slice();
    itemsKey = key;
    morePages = pending;
    if (shownGeneration !== token) {
      shownGeneration = token;
      searchGeneration++;
      searchHistory.clear();
      render();
    } else if (added) scheduleList();
    // The empty page that ends a read adds no rows: only the status changes,
    // and the rows on screen (and any held control in them) stay as they are.
    else if (renderedKey === filterKey()) updateSearchResults(false, true);
    if (query.trim()) {
      searchMore = true;
      void enrichSearchHistory();
    }
  }
  function scheduleList() {
    if (listScheduled) return;
    listScheduled = true;
    const run = () => {
      listScheduled = false;
      if (visible) updateList();
    };
    if (typeof requestAnimationFrame === "function")
      requestAnimationFrame(() => setTimeout(run, 0));
    else setTimeout(run, 0);
  }
  // A filter or project change replaces the old filter's rows with the
  // loading state at once, before any read for the new filter returns.
  function filterChanged() {
    render();
    if (renderedKey !== filterKey()) updateSearchResults(true);
  }
  function updateList() {
    const key = filterKey();
    if (renderedKey !== key) return render();
    // A held scroll, or a held pointer, key or text entry, keeps this DOM;
    // its flush renders the whole view.
    const frame = itemScroll.beforeRender(key);
    if (!frame) return;
    if (!presentation.beforeRender(scope || "all")) return;
    pendingAnchor = frameAnchor(frame);
    updateSearchResults();
    presentation.afterRender(scope || "all");
    itemScroll.afterRender(frame);
    noteWindowAnchor();
  }
  // The row a repaint restores to its place, for the window to render around.
  const frameAnchor = ({ scroll }) =>
    scroll?.anchorID
      ? { id: scroll.anchorID, top: scroll.anchorOffset || 0 }
      : null;
  function render() {
    // A render, or the hold that defers it, carries any released repaint.
    heldRender = false;
    if (!visible || !root) return;
    const renderKey = filterKey();
    const itemScrollFrame = itemScroll.beforeRender(renderKey);
    if (!itemScrollFrame) return;
    const open = tasks.filter((task) => task.status === "open"),
      closed = tasks.filter((task) => task.status === "closed"),
      selectedProject = project(scope),
      syncLabel = cacheFeedback(client()?.cacheStatus?.().label),
      projectButton = (task) =>
        `<button type="button" data-board-task="${esc(task.id)}" data-items-scope="${esc(task.id)}" aria-pressed="${scope === task.id}" title="${esc(task.name)}"><span class="board-task-name">${esc(task.name)}</span><span class="fine">${esc(task.goal || (task.status === "closed" ? "Closed project" : "Open project"))}</span></button>`;
    const activeSearch = root.querySelector("[data-items-search]");
    const searchSelection =
      globalThis.document?.activeElement === activeSearch
        ? {
            start: activeSearch.selectionStart,
            end: activeSearch.selectionEnd,
            direction: activeSearch.selectionDirection,
          }
        : null;
    if (!presentation.beforeRender(scope || "all")) return;
    root.innerHTML = `<div class="board mode-board work-items-view"><aside class="board-rail work-items-rail" aria-label="Projects"><div class="board-rail-head"><span class="eyebrow">PROJECTS</span><button type="button" data-items-new-rail title="New ${singular.toLowerCase()}" aria-label="New ${singular.toLowerCase()}" ${!open.length || selectedProject?.status === "closed" ? "disabled" : ""}>＋</button></div><button type="button" data-board-task="all" data-items-scope="" aria-pressed="${!scope}"><span class="board-task-name">All projects</span><span class="fine">${open.length} open project${open.length === 1 ? "" : "s"}</span></button>${open.map(projectButton).join("")}${closed.length ? `<details class="board-closed work-items-closed" data-view-disclosure="closed" ${selectedProject?.status === "closed" ? "open" : ""}><summary>Closed · ${closed.length}</summary>${closed.map(projectButton).join("")}</details>` : ""}</aside><section class="board-thread work-items-main"><div class="board-head work-items-head${kind === "feature" ? " feature-head" : ""}"><div class="view-heading"><div class="work-items-heading"><span class="eyebrow">${selectedProject ? "PROJECT" : "ALL PROJECTS"}</span><h2>${plural} <span class="count-badge"></span></h2></div><div class="work-items-controls"><label class="work-items-search"><span class="sr-only">Search ${plural.toLowerCase()}</span><input type="search" data-items-search data-view-control="search" value="${esc(query)}" placeholder="Search ${plural.toLowerCase()}" autocomplete="off"></label><label class="work-items-project-select"><span>Project</span><select data-items-project data-view-control="project"><option value="">All projects</option>${tasks.map((t) => `<option value="${esc(t.id)}" ${scope === t.id ? "selected" : ""}>${esc(t.name)}${t.status === "closed" ? " · closed" : ""}</option>`).join("")}</select></label><label class="work-items-status-select"><span>Status</span><select data-items-status data-view-control="status"><option value="">All statuses</option>${options(statuses, state)}</select></label>${syncLabel ? `<span class="work-items-sync fine" data-work-items-sync role="status" aria-live="polite">${esc(syncLabel)}</span>` : ""}<button data-items-new class="primary" ${!open.length || selectedProject?.status === "closed" ? "disabled" : ""}>＋ New ${singular.toLowerCase()}</button></div></div><p class="fine">${esc(selectedProject?.name || "All projects")}<span class="work-items-search-status" data-items-search-status role="status" aria-live="polite"></span></p></div><div class="work-items-list"></div></section></div>`;
    presentation.afterRender(scope || "all");
    if (searchSelection) {
      const nextSearch = root.querySelector("[data-items-search]");
      nextSearch?.setSelectionRange?.(
        searchSelection.start,
        searchSelection.end,
        searchSelection.direction,
      );
    }
    root.querySelectorAll("[data-items-scope]").forEach(
      (button) =>
        (button.onclick = () => {
          scope = button.dataset.itemsScope;
          filterChanged();
          void reload();
        }),
    );
    root.querySelector("[data-items-project]").onchange = (e) => {
      presentation.commit(e.target, { flush: false });
      scope = e.target.value;
      filterChanged();
      void reload();
    };
    root.querySelector("[data-items-status]").onchange = (e) => {
      presentation.commit(e.target, { flush: false });
      state = e.target.value;
      filterChanged();
      void reload();
    };
    root.querySelector("[data-items-search]").oninput = (event) => {
      query = event.target.value;
      updateSearchResults(true);
      if (query.trim()) void enrichSearchHistory();
    };
    root.querySelector("[data-items-new]").onclick = () => edit();
    root.querySelector("[data-items-new-rail]").onclick = () => edit();
    renderedKey = renderKey;
    // The new list's window is computed for the scroll position the frame
    // restores, so the anchored row is rendered.
    pendingScrollTop = itemScrollFrame.scroll?.scrollTop ?? null;
    pendingAnchor = frameAnchor(itemScrollFrame);
    updateSearchResults();
    itemScroll.afterRender(itemScrollFrame);
    noteWindowAnchor();
  }
  const rowMarkup = (item) =>
    `<article class="work-item" data-work-item="${esc(item.id)}"><div class="work-item-copy"><button class="work-item-title" data-item-edit="${esc(item.id)}">${esc(item.title)}</button><span class="fine">${esc(project(item.taskId)?.name || item.taskId)} · ${esc(statuses[item.status])} · ${esc(priorities[item.priority])}${item.lastDispatch ? ` · Sent to ${esc(project(item.lastDispatch.targetTaskId)?.name || item.lastDispatch.targetTaskId)}` : ""}</span></div><div class="work-item-actions">${kind === "feature" ? `<button data-item-narrative="${esc(item.id)}">History &amp; report</button>` : ""}<button data-item-history="${esc(item.id)}">History · ${item.revision}</button><button data-item-message="${esc(item.id)}" ${project(item.taskId)?.status !== "open" || !["open", "blocked", "in_progress"].includes(item.status) ? "disabled" : ""}>Message</button><button data-item-send="${esc(item.id)}" ${project(item.taskId)?.status === "closed" ? "disabled" : ""}>Send to project</button></div></article>`;
  function bindRows() {
    root.querySelectorAll("[data-item-message]").forEach((button) => {
      // Refresh may replace items while a held gesture keeps this row visible.
      // Freeze the rendered context; current data is only an eligibility guard.
      const rendered = items.find(
        (entry) => entry.id === button.dataset.itemMessage,
      );
      const context = rendered && {
        id: rendered.id,
        taskId: rendered.taskId,
        revision: rendered.revision,
        title: rendered.title,
      };
      button.onclick = () => {
        const item = items.find(
          (entry) =>
            entry.id === context?.id && entry.taskId === context.taskId,
        );
        if (
          item &&
          project(item.taskId)?.status === "open" &&
          ["open", "blocked", "in_progress"].includes(item.status)
        )
          openBoard(context.taskId, { ...context });
      };
    });
    root
      .querySelectorAll("[data-item-edit]")
      .forEach(
        (b) =>
          (b.onclick = () =>
            edit(items.find((i) => i.id === b.dataset.itemEdit))),
      );
    root
      .querySelectorAll("[data-item-history]")
      .forEach(
        (b) =>
          (b.onclick = () =>
            history(items.find((i) => i.id === b.dataset.itemHistory))),
      );
    root
      .querySelectorAll("[data-item-narrative]")
      .forEach(
        (b) =>
          (b.onclick = () =>
            narrative(items.find((i) => i.id === b.dataset.itemNarrative))),
      );
    root
      .querySelectorAll("[data-item-send]")
      .forEach(
        (b) =>
          (b.onclick = () =>
            dispatch(items.find((i) => i.id === b.dataset.itemSend))),
      );
  }
  // statusOnly updates the count and status but keeps the rows on screen,
  // unless the list is empty and its empty text may need to change.
  function updateSearchResults(resetScroll = false, statusOnly = false) {
    const anchor = resetScroll ? null : pendingAnchor;
    pendingAnchor = null;
    const list = visible ? root?.querySelector(".work-items-list") : null;
    // Hidden, the root holds another view.
    if (!list) {
      pendingScrollTop = null;
      return;
    }
    // Items of another filter are never shown: until the current filter's
    // first page arrives the list shows its loading state.
    const current = itemsKey === filterKey(),
      shown = current ? items : [];
    const filtered = shown.filter((item) =>
      workItemMatchesSearch(item, query, searchHistory.get(item.id)?.text),
    );
    const badge = root.querySelector(".count-badge");
    if (badge) badge.textContent = current ? String(filtered.length) : "";
    const pending =
      query.trim() && shown.some((item) => !searchHistory.has(item.id));
    const unavailable = shown.filter(
      (item) => searchHistory.get(item.id)?.error,
    ).length;
    const loadingMore = !current
      ? ` · Loading ${plural.toLowerCase()}…`
      : morePages
        ? ` · Loading more ${plural.toLowerCase()}…`
        : "";
    const status = root.querySelector("[data-items-search-status]");
    if (status)
      status.textContent =
        (query.trim() && current
          ? ` · ${pending ? "Searching current records and history…" : `${filtered.length} match${filtered.length === 1 ? "" : "es"}${morePages ? " so far" : ""}${unavailable ? ` · history unavailable for ${unavailable}` : ""}`}`
          : "") + loadingMore;
    if (
      statusOnly &&
      filtered.length &&
      list.querySelector("[data-work-item]")
    ) {
      pendingScrollTop = null;
      return;
    }
    if (resetScroll) pendingScrollTop = 0;
    if (filtered.length > WINDOW_MIN_ROWS) {
      windowed = filtered;
      renderWindow(list, anchor);
    } else {
      windowed = null;
      windowRange = null;
      pendingScrollTop = null;
      list.innerHTML = filtered.length
        ? filtered.map(rowMarkup).join("")
        : `<p class="work-items-empty fine">${!current ? `Loading ${plural.toLowerCase()}…` : pending ? `Searching ${plural.toLowerCase()} history…` : morePages ? `Loading more ${plural.toLowerCase()}…` : `No ${plural.toLowerCase()} match this search and the selected filters.`}</p>`;
    }
    bindRows();
    if (resetScroll) root.querySelector(".work-items-main").scrollTop = 0;
    noteWindowAnchor();
  }
  // Renders the rows of the windowed list near the viewport, between spacers
  // that keep the full list's height: the list scrolls, searches and anchors
  // as a whole one, and only the rows near the viewport are in the DOM. An
  // anchor names the row, and its place on screen, to render around instead
  // of the scroll position.
  function renderWindow(list, anchor = null) {
    const main = root.querySelector(".work-items-main"),
      rows = windowed,
      n = rows.length;
    const measure = () =>
      list.querySelectorAll("[data-work-item]").forEach((row) => {
        rowHeights.set(
          row.dataset.workItem,
          row.getBoundingClientRect().height,
        );
      });
    // Heights and the gap hold for one width only.
    if (main && main.clientWidth !== rowWidth) {
      rowWidth = main.clientWidth;
      rowGap = null;
      rowHeights.clear();
      measure();
    }
    if (rowGap === null)
      rowGap = parseFloat(getComputedStyle(list).rowGap) || 0;
    let measured = 0,
      measuredCount = 0;
    for (const height of rowHeights.values()) {
      measured += height;
      measuredCount++;
    }
    const estimate = measuredCount ? measured / measuredCount : ROW_ESTIMATE_PX;
    let scrollTop = pendingScrollTop ?? main?.scrollTop ?? 0;
    pendingScrollTop = null;
    // The list's top in the scroller's content, whatever its scroll now.
    const listTop = main
      ? list.getBoundingClientRect().top -
        main.getBoundingClientRect().top +
        main.scrollTop
      : 0;
    // at[i] is where row i starts in the full list, gaps included.
    const at = new Float64Array(n + 1);
    for (let i = 0; i < n; i++)
      at[i + 1] = at[i] + (rowHeights.get(rows[i].id) ?? estimate) + rowGap;
    const anchored = anchor
      ? rows.findIndex((item) => item.id === anchor.id)
      : -1;
    if (anchored >= 0) scrollTop = listTop + at[anchored] - anchor.top;
    const viewTop = scrollTop - listTop - WINDOW_OVERSCAN_PX,
      viewBottom =
        scrollTop - listTop + (main?.clientHeight || 0) + WINDOW_OVERSCAN_PX;
    let start = 0;
    while (start < n - 1 && at[start + 1] <= viewTop) start++;
    let end = start + 1;
    while (end < n && at[end] < viewBottom) end++;
    // In the grid each spacer has a gap after or before it, as a row does.
    const spacer = (height) =>
      `<div class="work-items-spacer" aria-hidden="true" style="height:${Math.max(0, height)}px"></div>`;
    list.innerHTML =
      (start ? spacer(at[start] - rowGap) : "") +
      rows.slice(start, end).map(rowMarkup).join("") +
      (end < n ? spacer(at[n] - at[end] - rowGap) : "");
    measure();
    windowRange = { start, end, n, listTop, from: at[start], to: at[end] };
    if (main && !windowListened.has(main)) {
      windowListened.add(main);
      main.addEventListener("scroll", onWindowScroll, { passive: true });
      windowSize?.disconnect();
      if (typeof ResizeObserver === "function") {
        windowSize = new ResizeObserver(checkWindow);
        windowSize.observe(main);
      }
    }
  }
  function onWindowScroll() {
    if (windowFrame || !windowed) return;
    const frame =
      typeof requestAnimationFrame === "function"
        ? requestAnimationFrame
        : (run) => setTimeout(run, 0);
    windowFrame = frame(() => {
      windowFrame = 0;
      checkWindow();
    });
  }
  // Remembers the first row on screen and its place, for the next redraw.
  // None is on screen after a jump past the rendered rows.
  function noteWindowAnchor() {
    windowAnchor = null;
    const main = windowed && root.querySelector(".work-items-main");
    if (!main) return;
    const bounds = main.getBoundingClientRect();
    for (const row of main.querySelectorAll("[data-work-item]")) {
      const rect = row.getBoundingClientRect();
      if (rect.bottom <= bounds.top) continue;
      if (rect.top < bounds.bottom)
        windowAnchor = {
          id: row.dataset.workItem,
          top: rect.top - bounds.top,
          height: rect.height,
        };
      return;
    }
  }
  // Moves the window when the viewport nears its edge, at most once a frame,
  // or when the scroller's width changed. The first visible row keeps its
  // place on screen, and a focused row control keeps focus while its row is
  // still rendered.
  function checkWindow() {
    if (!visible || !windowed || !windowRange) return;
    const main = root.querySelector(".work-items-main"),
      list = root.querySelector(".work-items-list");
    if (!main?.clientWidth || !list) return;
    // After a width change the rows have already moved, so the row last seen
    // first at the old width is the one to keep.
    const resized = main.clientWidth !== rowWidth;
    if (!resized) {
      noteWindowAnchor();
      const viewTop = main.scrollTop - windowRange.listTop,
        viewBottom = viewTop + main.clientHeight,
        margin = WINDOW_OVERSCAN_PX / 2;
      if (
        (windowRange.start === 0 || viewTop - margin >= windowRange.from) &&
        (windowRange.end === windowRange.n ||
          viewBottom + margin <= windowRange.to)
      )
        return;
    }
    const active = document.activeElement,
      focused = list.contains(active) ? active : null,
      focusedID = focused?.closest("[data-work-item]")?.dataset.workItem,
      control = [...(focused?.attributes || [])].find((attribute) =>
        attribute.name.startsWith("data-item-"),
      )?.name;
    renderWindow(list, windowAnchor);
    bindRows();
    if (focusedID && control)
      list
        .querySelector(
          `[data-work-item="${CSS.escape(focusedID)}"] [${control}]`,
        )
        ?.focus({ preventScroll: true });
    const rect =
      windowAnchor &&
      list
        .querySelector(`[data-work-item="${CSS.escape(windowAnchor.id)}"]`)
        ?.getBoundingClientRect();
    if (rect) {
      // A row cut by the top edge stays cut at the same part of its height.
      const { top, height } = windowAnchor,
        delta =
          rect.top -
          main.getBoundingClientRect().top -
          (top < 0 ? (top * rect.height) / height : top);
      if (Math.abs(delta) > 0.5) main.scrollTop += delta;
    }
    noteWindowAnchor();
  }
  async function enrichSearchHistory() {
    if (searchLoading) return;
    searchLoading = true;
    searchMore = false;
    const token = searchGeneration;
    const pending = items.filter((item) => {
      const cached = searchHistory.get(item.id);
      return cached?.revision !== item.revision || Boolean(cached.error);
    });
    let cursor = 0;
    const worker = async () => {
      while (cursor < pending.length && token === searchGeneration) {
        const item = pending[cursor++];
        try {
          const result = await loadWorkItemSearchHistory(client(), item);
          if (token !== searchGeneration) return;
          searchHistory.set(item.id, {
            revision: item.revision,
            text: result.text,
            error: result.unavailable.join("; "),
          });
        } catch (error) {
          if (token !== searchGeneration) return;
          searchHistory.set(item.id, {
            revision: item.revision,
            text: "",
            error: error.message,
          });
        }
        updateSearchResults();
      }
    };
    try {
      await Promise.all(
        Array.from({ length: Math.min(4, pending.length) }, worker),
      );
      if (token === searchGeneration) updateSearchResults();
    } finally {
      searchLoading = false;
      // A new search cache, or a page that arrived during this pass.
      if (
        query.trim() &&
        (token !== searchGeneration || searchMore) &&
        items.some((item) => !searchHistory.has(item.id))
      )
        void enrichSearchHistory();
    }
  }
  const memoryDrafts = new Map();
  const drafts = draftPersistence || {
    load: async (_, id) => structuredClone(memoryDrafts.get(id) || null),
    save: async (draft) => memoryDrafts.set(draft.id, structuredClone(draft)),
    remove: async (_, id) => memoryDrafts.delete(id),
  };
  async function draftScope() {
    const value = JSON.stringify([client()?.base || "", client()?.token || ""]),
      bytes = await crypto.subtle.digest(
        "SHA-256",
        new TextEncoder().encode(value),
      );
    return [...new Uint8Array(bytes)]
      .map((byte) => byte.toString(16).padStart(2, "0"))
      .join("");
  }
  async function edit(item) {
    const readonly = item && project(item.taskId)?.status === "closed";
    const credentialScope = await draftScope(),
      draftID = `${kind}:${item?.taskId || scope || "all"}:${item?.id || "new"}`,
      saved = readonly
        ? null
        : await drafts.load(credentialScope, draftID).catch(() => null),
      savedValues = saved?.values || {};
    dialog(
      item ? singular : `New ${singular.toLowerCase()}`,
      `<form id="work-item-form"><label>Project<select id="work-item-project" ${item ? "disabled" : ""}>${tasks
        .filter((t) => t.status === "open" || t.id === item?.taskId)
        .map(
          (t) =>
            `<option value="${esc(t.id)}" ${t.id === (savedValues.taskId || item?.taskId || scope) ? "selected" : ""}>${esc(t.name)}</option>`,
        )
        .join(
          "",
        )}</select></label><label>Title<input id="work-item-title" required maxlength="120" value="${esc(savedValues.title ?? item?.title ?? "")}" ${readonly ? "disabled" : ""}></label><label>Description<textarea id="work-item-description" rows="5" maxlength="8192" ${readonly ? "disabled" : ""}>${esc(savedValues.description ?? item?.description ?? "")}</textarea></label><div class="work-item-fields"><label>Status<select id="work-item-status" ${!item || readonly ? "disabled" : ""}>${options(statuses, savedValues.status || item?.status || "open")}</select></label><label>Priority<select id="work-item-priority" ${readonly ? "disabled" : ""}>${options(priorities, savedValues.priority || item?.priority || "normal")}</select></label></div>${item && !readonly ? `<label id="work-item-scope-change-field" class="remember-password" ${savedValues.scopeChange ? "" : "hidden"}><input type="checkbox" id="work-item-scope-change" ${savedValues.scopeChange ? "checked" : ""}> Deliberate scope change: saving the title or description invalidates the pending release</label>` : ""}<p id="work-item-error" class="fine" role="status">${readonly ? "This project is closed. Its records are read-only." : saved ? "Recovered unsent changes from this encrypted workspace." : ""}</p><div class="dialog-actions">${readonly ? "" : '<button type="button" data-item-discard>Discard draft</button><button type="submit" class="primary">Save</button>'}${item && !readonly ? '<button type="button" data-item-dispatch>Send to project</button>' : ""}</div></form>`,
    );
    const form = document.querySelector("#work-item-form"),
      error = form.querySelector("#work-item-error");
    let pending = false,
      key = saved?.requestId || crypto.randomUUID(),
      intent = saved?.intent || null;
    const values = () => ({
      taskId: item?.taskId || form.querySelector("#work-item-project").value,
      title: form.querySelector("#work-item-title").value,
      description: form.querySelector("#work-item-description").value,
      status: form.querySelector("#work-item-status").value,
      priority: form.querySelector("#work-item-priority").value,
      scopeChange: !!form.querySelector("#work-item-scope-change")?.checked,
    });
    const persist = () =>
      drafts.save({
        scope: credentialScope,
        id: draftID,
        requestId: key,
        intent,
        values: values(),
        updatedAt: new Date().toISOString(),
      });
    if (!readonly)
      form
        .querySelectorAll("input,textarea,select")
        .forEach((control) =>
          control.addEventListener(
            "input",
            () => void persist().catch(() => {}),
          ),
        );
    form
      .querySelector("[data-item-discard]")
      ?.addEventListener("click", async () => {
        await drafts.remove(credentialScope, draftID).catch(() => {});
        if (form.isConnected) closeDialog();
      });
    form
      .querySelector("[data-item-dispatch]")
      ?.addEventListener("click", () => dispatch(item));
    form.onsubmit = async (event) => {
      event.preventDefault();
      if (pending || readonly) return;
      const taskId =
        item?.taskId || form.querySelector("#work-item-project").value;
      const body = {
        title: form.querySelector("#work-item-title").value.trim(),
        description: form.querySelector("#work-item-description").value,
        priority: form.querySelector("#work-item-priority").value,
      };
      if (!taskId || !body.title) {
        error.textContent = "Choose a project and enter a title.";
        return;
      }
      const status = form.querySelector("#work-item-status").value,
        scopeChange = values().scopeChange;
      const payload = JSON.stringify({
        taskId,
        ...body,
        ...(item ? { status, scopeChange } : {}),
      });
      // The saved payload, not the request, identifies a replay: an edit sends
      // only the fields that differ from the item the form opened with.
      if (
        intent &&
        (intent.payload !== payload || (!item && intent.request?.kind !== kind))
      ) {
        key = crypto.randomUUID();
        intent = null;
      }
      if (
        !intent ||
        intent.taskId !== taskId ||
        intent.itemId !== (item?.id || "") ||
        intent.request?.requestId !== key
      ) {
        intent = null;
        let request = { ...body, kind, requestId: key };
        if (item) {
          const changed = {
            ...(body.title !== asField(item.title)
              ? { title: body.title }
              : {}),
            ...(body.description !== asField(item.description)
              ? { description: body.description }
              : {}),
            ...(status !== item.status ? { status } : {}),
            ...(body.priority !== item.priority
              ? { priority: body.priority }
              : {}),
          };
          if (!Object.keys(changed).length) {
            error.textContent = "No changes to save.";
            return;
          }
          if (scopeChange && ("title" in changed || "description" in changed))
            changed.scopeChange = true;
          request = {
            ...changed,
            expectedRevision: item.revision,
            requestId: key,
          };
        }
        intent = { taskId, itemId: item?.id || "", request, payload };
      }
      await persist().catch(() => {});
      pending = true;
      form.querySelectorAll("button").forEach((b) => (b.disabled = true));
      error.textContent = "Saving…";
      try {
        if (item)
          await client().createWorkItemUpdate(
            intent.taskId,
            intent.itemId,
            intent.request,
          );
        else await client().createWorkItem(intent.taskId, intent.request);
        await drafts.remove(credentialScope, draftID).catch(() => {});
        if (form.isConnected) closeDialog();
        notice(`${singular} saved.`);
        await reload();
      } catch (e) {
        if (e.status === 409) {
          key = crypto.randomUUID();
          intent = null;
          await persist().catch(() => {});
        }
        const awaitsRelease =
          e.status === 409 &&
          String(e.message).includes("accepted candidate awaits release");
        if (awaitsRelease)
          form
            .querySelector("#work-item-scope-change-field")
            ?.removeAttribute("hidden");
        if (form.isConnected)
          error.textContent = awaitsRelease
            ? "This item's accepted candidate awaits release. A title or description change would invalidate that release. Save status or priority alone, or tick Deliberate scope change and save again."
            : e.status === 409
              ? `${e.message} Reopen this item to load its latest version; your text is retained here.`
              : e.message;
      } finally {
        pending = false;
        form.querySelectorAll("button").forEach((b) => (b.disabled = false));
      }
    };
    if (!readonly) form.querySelector("#work-item-title").focus();
  }
  async function history(item) {
    if (!item) return;
    dialog(
      `${singular} history`,
      `<section class="work-item-history" aria-live="polite"><p class="fine">Loading exact revisions…</p></section>`,
    );
    const panel = document.querySelector(".work-item-history");
    try {
      const revisions = [],
        gaps = [];
      let after = 0;
      do {
        const page = await client().listWorkItemRevisions(
          item.taskId,
          item.id,
          { after, limit: 32 },
        );
        revisions.push(...page.revisions);
        if (!page.nextAfter) {
          after = 0;
          break;
        }
        after = page.nextAfter;
      } while (panel.isConnected);
      let gapAfter = 0;
      do {
        const page = await client().listWorkItemHistoryGaps(
          item.taskId,
          item.id,
          { after: gapAfter, limit: 32 },
        );
        gaps.push(...page.gaps);
        if (!page.nextAfter) break;
        gapAfter = page.nextAfter;
      } while (panel.isConnected);
      if (!panel.isConnected) return;
      panel.innerHTML = `<div class="work-item-history-layout"><nav aria-label="Revisions">${revisions
        .slice()
        .reverse()
        .map(
          (r) =>
            `<button type="button" data-history-revision="${r.revision}" aria-pressed="false"><strong>v${r.revision}</strong><span>${esc(r.changeKind)} · ${esc(r.updatedAt)}</span></button>`,
        )
        .join(
          "",
        )}</nav><div data-history-detail></div></div>${gaps.length ? `<details class="work-item-history-gaps"><summary>History gaps · ${gaps.length}</summary>${gaps.map((gap) => `<p><strong>v${gap.firstRevision}${gap.lastRevision === gap.firstRevision ? "" : `–${gap.lastRevision}`}</strong> ${esc(gap.reasonCode)}${gap.detail ? ` · ${esc(gap.detail)}` : ""}</p>`).join("")}</details>` : ""}`;
      let selection = 0;
      const show = async (revision) => {
        const selectedAt = ++selection;
        const selected = revisions.find((entry) => entry.revision === revision);
        if (!selected || !panel.isConnected) return;
        panel
          .querySelectorAll("[data-history-revision]")
          .forEach((button) =>
            button.setAttribute(
              "aria-pressed",
              String(Number(button.dataset.historyRevision) === revision),
            ),
          );
        const detail = panel.querySelector("[data-history-detail]");
        detail.dataset.historyDetailRevision = String(revision);
        detail.innerHTML = `<span class="eyebrow">REVISION ${revision}</span><h3>${esc(selected.title)}</h3><p class="fine">${esc(statuses[selected.status] || selected.status)} · ${esc(priorities[selected.priority] || selected.priority)} · ${esc(selected.provenance)}</p><pre>${esc(selected.description)}</pre><p class="fine" data-history-messages>Loading linked messages…</p>`;
        try {
          const links = [];
          let after = 0;
          do {
            const page = await client().listWorkItemMessages(
              item.taskId,
              item.id,
              { revision, after, limit: 64 },
            );
            if (
              selectedAt !== selection ||
              !detail.isConnected ||
              detail.dataset.historyDetailRevision !== String(revision)
            )
              return;
            links.push(...page.links);
            if (!page.nextAfter) break;
            if (page.nextAfter <= after)
              throw new Error("Linked-message cursor did not advance.");
            after = page.nextAfter;
          } while (true);
          if (
            selectedAt !== selection ||
            !detail.isConnected ||
            detail.dataset.historyDetailRevision !== String(revision)
          )
            return;
          detail.querySelector("[data-history-messages]").outerHTML =
            links.length
              ? `<div class="work-item-history-messages"><span class="eyebrow">EXPLICIT MESSAGES</span>${links.map((link) => `<button type="button" data-history-message-task="${esc(link.message.taskId)}"><strong>#${link.message.seq}</strong> ${esc(link.message.text)}<span>${esc(link.revisionCoverage)}${link.source ? " · source" : ""}</span></button>`).join("")}</div>`
              : `<p class="fine">No messages were explicitly linked to this revision.</p>`;
          detail
            .querySelectorAll("[data-history-message-task]")
            .forEach(
              (button) =>
                (button.onclick = () =>
                  openBoard(button.dataset.historyMessageTask)),
            );
        } catch (error) {
          if (
            selectedAt === selection &&
            detail.isConnected &&
            detail.dataset.historyDetailRevision === String(revision)
          )
            detail.querySelector("[data-history-messages]").textContent =
              error.message;
        }
      };
      panel
        .querySelectorAll("[data-history-revision]")
        .forEach(
          (button) =>
            (button.onclick = () =>
              void show(Number(button.dataset.historyRevision))),
        );
      if (revisions.length) await show(revisions.at(-1).revision);
    } catch (error) {
      if (panel.isConnected)
        panel.innerHTML = `<p class="fine" role="alert">${esc(error.message)}</p>`;
    }
  }
  const allPages = async (load, field) => {
    const values = [],
      seen = new Set();
    let cursor = "";
    do {
      const page = await load(cursor);
      values.push(...(page[field] || []));
      cursor = page.nextCursor || page.cursor || "";
      if (cursor && seen.has(cursor))
        throw new Error("Narrative cursor did not advance.");
      if (cursor) seen.add(cursor);
    } while (cursor);
    return values;
  };
  const reportSection = (label, value) =>
    `<section><h4>${esc(label)}</h4><pre>${esc(value)}</pre></section>`;
  const actorLabel = (actor) =>
    actor?.agentId ||
    actor?.user ||
    actor?.node ||
    actor?.caller?.user ||
    actor?.caller?.node ||
    "unattributed";
  const referenceLabel = (ref) =>
    `${ref.label || ref.kind}${ref.taskId ? ` · ${ref.taskId}` : ""}${ref.messageSeq ? ` #${ref.messageSeq}` : ""}${ref.sourceId ? ` · ${ref.sourceId}` : ""}${ref.artifactId ? ` · ${ref.artifactId}` : ""}${ref.revision || ref.version ? ` v${ref.revision || ref.version}` : ""}${ref.locator ? ` · ${ref.locator}` : ""}`;
  const reportMarkup = (report) =>
    report
      ? `<p class="fine">${esc(report.reportId)} v${report.version} · scope ${report.scopeRevision} · SHA-256 ${esc(report.digest)} · submitted by ${esc(actorLabel(report.createdBy))}</p>${reportSection("Requested outcome", report.sections.requestedOutcome)}${reportSection("Delivered work or audit findings", report.sections.deliveredWork)}${reportSection("Verification and scope", report.sections.verification)}${reportSection("Limitations", report.sections.limitations)}${reportSection("Remaining work", report.sections.remainingWork)}<h4>References</h4><ul>${report.references.map((ref) => `<li>${esc(referenceLabel(ref))}</li>`).join("")}</ul>`
      : "";
  async function narrative(item, updateLocation = true) {
    if (!item || kind !== "feature") return;
    if (updateLocation && globalThis.history?.replaceState)
      globalThis.history.replaceState(
        null,
        "",
        `#feature-history/${encodeURIComponent(item.taskId)}/${encodeURIComponent(item.id)}`,
      );
    dialog(
      "Feature history & report",
      `<section class="feature-narrative" aria-live="polite"><p class="fine">Loading durable report and linked history…</p></section>`,
    );
    const panel = document.querySelector(".feature-narrative"),
      selectedAt = ++narrativeGeneration;
    try {
      const [
        overview,
        revisions,
        messages,
        artifacts,
        links,
        coverage,
        reports,
        timeline,
      ] = await Promise.all([
        client().getNarrativeOverview(item.taskId, item.id),
        (async () => {
          const out = [];
          let after = 0;
          do {
            const page = await client().listWorkItemRevisions(
              item.taskId,
              item.id,
              { after, limit: 64 },
            );
            out.push(...page.revisions);
            if (!page.nextAfter) break;
            after = page.nextAfter;
          } while (true);
          return out;
        })(),
        (async () => {
          const out = [];
          let after = 0;
          do {
            const page = await client().listWorkItemMessages(
              item.taskId,
              item.id,
              { after, limit: 64 },
            );
            out.push(...page.links);
            if (!page.nextAfter) break;
            after = page.nextAfter;
          } while (true);
          return out;
        })(),
        allPages(
          (cursor) =>
            client().listNarrativeArtifacts(item.taskId, item.id, {
              cursor,
              limit: 64,
            }),
          "artifacts",
        ),
        allPages(
          (cursor) =>
            client().listNarrativeLinks(item.taskId, item.id, {
              cursor,
              limit: 64,
            }),
          "links",
        ),
        allPages(
          (cursor) =>
            client().listNarrativeCoverage(item.taskId, item.id, {
              cursor,
              limit: 64,
            }),
          "coverage",
        ),
        allPages(
          (cursor) =>
            client().listNarrativeReports(item.taskId, item.id, {
              cursor,
              limit: 64,
            }),
          "reports",
        ),
        allPages(
          (cursor) =>
            client().listNarrativeTimeline(item.taskId, item.id, {
              cursor,
              limit: 64,
            }),
          "entries",
        ),
      ]);
      if (!panel.isConnected || selectedAt !== narrativeGeneration) return;
      const latestLinks = new Map();
      for (const link of links) latestLinks.set(link.linkId, link);
      const currentLinks = [...latestLinks.values()].filter(
        (link) => link.action !== "retract",
      );
      const seenMessages = new Set(messages.map((entry) => entry.message.seq));
      const linkedMessages = [];
      if (client().listMessages)
        for (const link of currentLinks) {
          if (
            ["message", "decision-request", "decision-answer"].includes(
              link.target?.kind,
            ) &&
            !seenMessages.has(link.target.messageSeq)
          ) {
            const found = await client().listMessages(link.target.taskId, {
              after: link.target.messageSeq - 1,
              limit: 1,
            });
            if (found[0]?.seq === link.target.messageSeq) {
              linkedMessages.push({
                message: found[0],
                revisionCoverage: "explicit narrative link",
              });
              seenMessages.add(found[0].seq);
            }
          }
        }
      if (!panel.isConnected || selectedAt !== narrativeGeneration) return;
      const reportPin = overview.latestReport;
      const report = reportPin
        ? await client().getNarrativeReportVersion(
            item.taskId,
            item.id,
            reportPin.reportId,
            reportPin.version,
          )
        : null;
      if (!panel.isConnected || selectedAt !== narrativeGeneration) return;
      const coverageRows = [...coverage, ...(overview.defaultGaps || [])];
      const chronology = [
        ...revisions.map((value) => ({
          at: value.updatedAt,
          label: `Feature revision ${value.revision}`,
          detail: `${value.changeKind} · ${value.provenance} · revised by ${actorLabel(value.updatedBy)}`,
          text: value.description,
        })),
        ...[...messages, ...linkedMessages].map((value) => ({
          at: value.message.createdAt,
          label: `${value.message.decisionRequest ? "Decision request" : value.message.decisionAnswer ? "Decision answer" : "Board message"} #${value.message.seq}`,
          detail: `${value.revisionCoverage}${value.source ? " · original source" : ""} · from ${actorLabel(value.message.from)}${value.message.decisionAnswer?.optionId ? ` · answer ${value.message.decisionAnswer.optionId}` : ""}`,
          text: value.message.text,
        })),
        ...timeline.map((value) => ({
          at: value.sourceTime || value.createdAt,
          label: `${value.kind} ${value.objectId} v${value.version}`,
          detail: [value.source, value.relationship, value.captureState]
            .filter(Boolean)
            .join(" · "),
          text: "",
        })),
      ].sort((a, b) => String(a.at).localeCompare(String(b.at)));
      panel.innerHTML = `<header><span class="eyebrow">DURABLE FEATURE NARRATIVE</span><h3>${esc(overview.item.title)}</h3><p class="fine">${esc(statuses[overview.item.status] || overview.item.status)} · scope ${overview.item.scopeRevision} · ${overview.history.complete ? "retained work-item history complete" : "work-item history has gaps"}</p></header>
        <section class="feature-report"><span class="eyebrow">FINAL REPORT</span>${overview.completionReport ? `<p class="feature-completion-pin"><strong>Completion pin:</strong> ${esc(overview.completionReport.reportId)} v${overview.completionReport.version} · scope ${overview.completionReport.scopeRevision} · SHA-256 ${esc(overview.completionReport.digest)}</p>` : ""}${overview.completionReport && overview.latestReport && (overview.completionReport.reportId !== overview.latestReport.reportId || overview.completionReport.version !== overview.latestReport.version) ? '<p class="feature-gap">Showing the latest corrected report below. The exact report used for completion remains pinned and available in report history.</p>' : ""}${reports.length ? `<nav class="feature-report-versions" aria-label="Report versions">${reports.map((entry) => `<button type="button" data-report-id="${esc(entry.reportId)}" data-report-version="${entry.version}" aria-pressed="${entry.reportId === report?.reportId && entry.version === report?.version}">${entry.reportId === overview.completionReport?.reportId && entry.version === overview.completionReport?.version ? "Completion · " : ""}${entry.reportId === overview.latestReport?.reportId && entry.version === overview.latestReport?.version ? "Latest · " : ""}${esc(entry.reportId)} v${entry.version}</button>`).join("")}</nav><div data-feature-report-detail>${reportMarkup(report)}</div>` : `<p class="feature-gap" role="status">${overview.legacyReportMissing ? "Legacy completed feature: its retained description is available below, but no dedicated report was imported." : "No dedicated feature report has been stored."}</p>`}</section>
        <section><span class="eyebrow">SOURCE COVERAGE</span><div class="feature-coverage">${coverageRows.length ? coverageRows.map((entry) => `<article><strong>${esc(entry.source || "unspecified source")}</strong><span>${esc(entry.captureState)} · ${esc(entry.assessment || "unverified")}${entry.unknownExtent ? " · extent unknown" : ""}${entry.asOf ? ` · as of ${esc(entry.asOf)}` : ""}</span><p>${esc(entry.scope)}</p><p class="fine">Declared by ${esc(actorLabel(entry.createdBy))}; assessment attributed to ${esc(actorLabel(entry.assessmentBy))}.</p>${entry.assessmentText ? `<p>${esc(entry.assessmentText)}</p>` : ""}${entry.capturedIds?.length ? `<p class="fine">Captured IDs: ${esc(entry.capturedIds.join("; "))}</p>` : ""}${entry.evidenceReferences?.length ? `<p class="fine">Assessment evidence: ${entry.evidenceReferences.map((ref) => esc(referenceLabel(ref))).join("; ")}</p>` : '<p class="feature-gap">No exact evidence versions support an execution assessment.</p>'}${entry.knownGaps?.length ? `<p class="feature-gap">Gaps: ${esc(entry.knownGaps.join("; "))}</p>` : ""}</article>`).join("") : '<p class="feature-gap">No coverage declarations were submitted.</p>'}</div></section>
        <section><span class="eyebrow">ARTIFACTS & LINKS</span>${artifacts.length ? `<div class="feature-artifacts">${artifacts.map((artifact) => `<button type="button" data-narrative-artifact="${esc(artifact.artifactId)}" data-version="${artifact.latest.version}"><strong>${esc(artifact.latest.title)}</strong><span>${esc(artifact.namespace)} · ${esc(artifact.latest.captureState)} · v${artifact.latest.version}</span><span>original ${esc(actorLabel(artifact.latest.originalAuthor))} · ingested ${esc(actorLabel(artifact.latest.ingestedBy))}</span></button>`).join("")}</div>` : '<p class="fine">No submitted external or supporting artifacts.</p>'}<p class="fine">${currentLinks.length} current explicit link${currentLinks.length === 1 ? "" : "s"}; ${links.length} immutable link event${links.length === 1 ? "" : "s"} retained.</p>${links.length ? `<div class="feature-link-history">${links.map((link) => `<article class="${link.action === "retract" ? "is-retracted" : ""}"><strong>${esc(link.action)} · ${esc(link.relationship)}</strong><span>${esc(referenceLabel(link.target))} · feature scope ${link.featureRevision || "unknown"}</span><span>by ${esc(actorLabel(link.createdBy))}${link.reason ? ` · ${esc(link.reason)}` : ""}</span></article>`).join("")}</div>` : ""}<div data-narrative-artifact-detail></div></section>
        <section><span class="eyebrow">CHRONOLOGY</span><div class="feature-chronology">${chronology.map((entry) => `<article><time>${esc(entry.at)}</time><strong>${esc(entry.label)}</strong><span>${esc(entry.detail)}</span>${entry.text ? `<pre>${esc(entry.text)}</pre>` : ""}</article>`).join("")}</div></section>`;
      panel.querySelectorAll("[data-report-id]").forEach((button) => {
        button.onclick = async () => {
          const reportAt = ++narrativeGeneration,
            detail = panel.querySelector("[data-feature-report-detail]");
          detail.innerHTML = '<p class="fine">Loading exact report…</p>';
          try {
            const selectedReport = await client().getNarrativeReportVersion(
              item.taskId,
              item.id,
              button.dataset.reportId,
              Number(button.dataset.reportVersion),
            );
            if (!detail.isConnected || reportAt !== narrativeGeneration) return;
            panel
              .querySelectorAll("[data-report-id]")
              .forEach((choice) =>
                choice.setAttribute(
                  "aria-pressed",
                  String(
                    choice.dataset.reportId === selectedReport.reportId &&
                      Number(choice.dataset.reportVersion) ===
                        selectedReport.version,
                  ),
                ),
              );
            detail.innerHTML = reportMarkup(selectedReport);
          } catch (error) {
            if (detail.isConnected && reportAt === narrativeGeneration)
              detail.innerHTML = `<p role="alert">${esc(error.message)}</p>`;
          }
        };
      });
      panel.querySelectorAll("[data-narrative-artifact]").forEach((button) => {
        button.onclick = async () => {
          const detail = panel.querySelector(
              "[data-narrative-artifact-detail]",
            ),
            requestAt = ++narrativeGeneration;
          detail.innerHTML = '<p class="fine">Loading artifact versions…</p>';
          try {
            const versions = await allPages(
              (cursor) =>
                client().listNarrativeArtifactVersions(
                  item.taskId,
                  item.id,
                  button.dataset.narrativeArtifact,
                  { cursor, limit: 64 },
                ),
              "versions",
            );
            if (!detail.isConnected || requestAt !== narrativeGeneration)
              return;
            detail.innerHTML = `<nav class="feature-artifact-versions" aria-label="Artifact versions">${versions.map((version) => `<button type="button" data-artifact-version="${version.version}">v${version.version}${version.supersedesVersion ? ` · corrects v${version.supersedesVersion}` : ""}</button>`).join("")}</nav><article class="feature-artifact-detail"></article>`;
            const showVersion = async (version) => {
              const versionAt = ++narrativeGeneration,
                body = detail.querySelector(".feature-artifact-detail");
              body.innerHTML =
                '<p class="fine">Loading exact artifact content…</p>';
              try {
                const artifact = await client().getNarrativeArtifactVersion(
                  item.taskId,
                  item.id,
                  button.dataset.narrativeArtifact,
                  version,
                );
                if (!body.isConnected || versionAt !== narrativeGeneration)
                  return;
                detail
                  .querySelectorAll("[data-artifact-version]")
                  .forEach((choice) =>
                    choice.setAttribute(
                      "aria-pressed",
                      String(
                        Number(choice.dataset.artifactVersion) === version,
                      ),
                    ),
                  );
                body.innerHTML = `<h4>${esc(artifact.title)}</h4><p class="fine">${esc(artifact.provenance)} · ${esc(artifact.availability)}${artifact.sourceTime ? ` · source time ${esc(artifact.sourceTime)}` : ""}${artifact.contentDigest ? ` · SHA-256 ${esc(artifact.contentDigest)}` : ""}</p><p class="fine">Original author: ${esc(actorLabel(artifact.originalAuthor))}; ingested by: ${esc(actorLabel(artifact.ingestedBy))} at ${esc(artifact.ingestedAt)}.</p>${artifact.content ? `<pre>${esc(artifact.content)}</pre>` : `<p>${artifact.locator ? `Durable reference: ${esc(artifact.locator)}` : "Content was not ingested."}</p>`}`;
              } catch (error) {
                if (body.isConnected && versionAt === narrativeGeneration)
                  body.innerHTML = `<p role="alert">${esc(error.message)}</p>`;
              }
            };
            detail
              .querySelectorAll("[data-artifact-version]")
              .forEach(
                (choice) =>
                  (choice.onclick = () =>
                    showVersion(Number(choice.dataset.artifactVersion))),
              );
            await showVersion(Number(button.dataset.version));
          } catch (error) {
            if (detail.isConnected && requestAt === narrativeGeneration)
              detail.innerHTML = `<p role="alert">${esc(error.message)}</p>`;
          }
        };
      });
    } catch (error) {
      if (panel.isConnected && selectedAt === narrativeGeneration)
        panel.innerHTML = `<p class="fine" role="alert">${esc(error.message)}</p>`;
    }
  }
  function dispatch(item) {
    if (!item || project(item.taskId)?.status === "closed") return;
    dialog(
      "Send to project",
      `<form id="work-item-dispatch"><p>${esc(item.title)}</p><label>Project<select id="work-item-target">${tasks
        .filter((t) => t.status === "open")
        .map(
          (t) =>
            `<option value="${esc(t.id)}" ${t.id === item.taskId ? "selected" : ""}>${esc(t.name)}${t.orchestrator ? " · " + esc(t.orchestrator) : " · no orchestrator"}</option>`,
        )
        .join(
          "",
        )}</select></label><p class="fine">Send this revision for deliberate project review. On a Queue-capable hub it is enqueued atomically; it never starts an agent. The item stays in ${esc(project(item.taskId)?.name || item.taskId)}.</p><p id="work-item-dispatch-status" class="fine" role="status"></p><div class="dialog-actions"><button type="submit" class="primary">Send to project</button></div></form>`,
    );
    const form = document.querySelector("#work-item-dispatch"),
      button = form.querySelector("button"),
      target = form.querySelector("select"),
      status = form.querySelector("[role=status]");
    let key = crypto.randomUUID();
    target.onchange = () => {
      key = crypto.randomUUID();
    };
    form.onsubmit = async (e) => {
      e.preventDefault();
      if (button.disabled) return;
      button.disabled = true;
      target.disabled = true;
      status.textContent = "Sending…";
      try {
        const result = await client().dispatchWorkItem(item.taskId, item.id, {
          revision: item.revision,
          targetTaskId: target.value,
          requestId: key,
        });
        if (form.isConnected) {
          const targetName =
            project(result.dispatch.targetTaskId)?.name ||
            result.dispatch.targetTaskId;
          closeDialog();
          notice(
            result.queue
              ? `${singular} enqueued for ${targetName} · Queue cycle ${result.queue.entry.cycle} · notice #${result.dispatch.messageSeq}.`
              : `${singular} sent using a legacy hub · Queue support was not confirmed · board message #${result.dispatch.messageSeq}.`,
          );
        }
        await reload();
      } catch (error) {
        if (form.isConnected) {
          status.textContent = error.message;
          target.disabled = false;
        }
      } finally {
        button.disabled = false;
      }
    };
  }
  return {
    mount,
    show,
    hide,
    reload,
    openNarrative: (id, updateLocation = true) =>
      narrative(
        items.find((item) => item.id === id),
        updateLocation,
      ),
  };
}
