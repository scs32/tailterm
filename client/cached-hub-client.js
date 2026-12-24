import { HubError } from "./hub-client.js";

// The page size of the hub client's subscribe loop. A full page means more
// retained events are waiting behind it.
const FEED_PAGE = 100;
// A full page that no next page follows within this long asks the hub whether
// the catch-up is over: its backlog may have ended exactly on a page boundary.
const CATCH_UP_QUIET_MS = 250;
// Unchanged data is saved again only after this long, to keep its age and
// eviction order current without a full encrypted save on every refresh.
const RESAVE_MS = 10 * 60 * 1000;

// Feed event kinds that change work items. They can affect the cross-project
// work-item lists and the project's own work-item and queue reads, never its
// detail or roster.
const WORK_ITEM_EVENTS = new Set([
  "work_item_created",
  "work_item_updated",
  "work_item_dispatched",
  "review_follow_up_fixed",
  "review_follow_up_closed",
  "review_finding_folded",
  "fold_candidates_skipped",
]);
// Agent lifecycle kinds. With task_* kinds they can affect the projects list
// and every read of their own project.
const AGENT_EVENTS = new Set([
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

// staleScope returns which read paths (by URL pathname) one feed event can
// affect. An unknown kind or an event without a project marks every path.
export function staleScope(event) {
  const kind = event?.kind;
  if (kind === "heartbeat") return () => false;
  const task = event?.taskId;
  if (!task || typeof task !== "string") return () => true;
  const inTask = (id) => (pathname) =>
    pathname === `/v1/tasks/${id}` || pathname.startsWith(`/v1/tasks/${id}/`);
  const own = inTask(task);
  if (WORK_ITEM_EVENTS.has(kind)) {
    const target = event.data?.targetTaskId;
    const targetPaths =
      kind === "work_item_dispatched" && typeof target === "string" && target
        ? inTask(target)
        : () => false;
    return (pathname) =>
      pathname === "/v1/work-items" ||
      pathname.startsWith("/v1/work-items/") ||
      pathname === `/v1/tasks/${task}/work-items` ||
      pathname.startsWith(`/v1/tasks/${task}/work-items/`) ||
      pathname === `/v1/tasks/${task}/queue` ||
      pathname.startsWith(`/v1/tasks/${task}/queue/`) ||
      targetPaths(pathname);
  }
  if (kind === "message") return own;
  if (
    AGENT_EVENTS.has(kind) ||
    (typeof kind === "string" && kind.startsWith("task_"))
  )
    return (pathname) => pathname === "/v1/tasks" || own(pathname);
  return () => true;
}

// mergeAgents applies an agents changes read to a saved roster: changed agents
// replace theirs in place, new ones append in response order, removed ids go.
export function mergeAgents(previous, changed = [], removed = []) {
  const gone = new Set(removed);
  const byId = new Map(changed.map((agent) => [agent.id, agent]));
  const merged = [];
  for (const agent of previous) {
    if (gone.has(agent.id)) continue;
    if (byId.has(agent.id)) {
      merged.push(byId.get(agent.id));
      byId.delete(agent.id);
    } else merged.push(agent);
  }
  for (const agent of changed)
    if (byId.has(agent.id) && !gone.has(agent.id)) merged.push(agent);
  return merged;
}

// Cache only presentation reads. The underlying client remains authoritative
// for terminal reconciliation, launches, cleanup and every mutation.
export function createCachedHubClient({
  client,
  cache,
  online = () => true,
  now = Date.now,
  refreshMs = 20000,
}) {
  let disposed = false,
    saved = false,
    failed = false,
    cacheFailed = false;
  let authenticationError = null,
    notification = null,
    revision = 0;
  // Each listener with its background check: a hidden view keeps its
  // subscription, but no one sees what it hears.
  const listeners = new Map(),
    pending = new Map(),
    pendingRevisions = new Map(),
    checked = new Map();
  const auditJobs = new Map(),
    auditEpochs = new Map(),
    auditMemory = new Map(),
    auditSaveQueues = new Map();
  const optionalFailures = new Map(),
    staleOptionalPaths = new Set();
  let optionalAuthenticationError = null;
  // Reads whose failure degrades only their own panel, never the whole client:
  // the owner reads, and decisions, whose views handle a failed read.
  const optionalRead = (path) => {
    const url = new URL(path, client.base);
    return (
      url.pathname.endsWith("/delegation-windows") ||
      url.pathname.endsWith("/decisions") ||
      ((url.pathname.includes("/usage") ||
        url.pathname.endsWith("/obligations")) &&
        (url.pathname.includes("/usage") ||
          url.searchParams.get("owner") === "1"))
    );
  };
  // A dirty path waits for the network on its next read: a confirmed write
  // changed it. A stale path serves its saved entry at once and refreshes in
  // the background: a feed event says something changed somewhere.
  const paths = new Set(),
    dirty = new Set(),
    stale = new Set(),
    touched = new Map(),
    stops = new Set(),
    feeds = new Map();
  // A followed read is kept current by its caller through changes-since
  // reads. While its saved data carries a cursor, feed events, the refresh
  // timer and connection refreshes leave it alone; without a cursor (an older
  // hub) it refreshes as any other read.
  const followed = new Set(),
    cursorPaths = new Set();
  const selfFollowed = (path) => followed.has(path) && cursorPaths.has(path);
  const noteCursor = (path, data) => {
    if (data && typeof data.cursor === "string" && data.cursor)
      cursorPaths.add(path);
    else cursorPaths.delete(path);
  };
  let staleGeneration = 0;
  const deferred = new Set();
  let capabilityMemo = null,
    capabilityRead = null,
    capabilityChecked = 0,
    capabilityGeneration = 0;
  // A view can paint a saved entry and subscribe only after its other reads.
  // A change to an entry served while no view listened, landing before any
  // view subscribes, reaches the next view that does instead of no one.
  const unlistened = new Set();
  let unheard = false;
  const attended = () =>
    [...listeners.values()].some((background) => !background?.());
  const scope = crypto.subtle
    .digest(
      "SHA-256",
      new TextEncoder().encode(JSON.stringify([client.base, client.token])),
    )
    .then((bytes) =>
      [...new Uint8Array(bytes)]
        .map((b) => b.toString(16).padStart(2, "0"))
        .join(""),
    );
  const status = () => ({
    label: authenticationError
      ? "Hub sign-in required"
      : saved
        ? !online() || failed
          ? "Saved data · offline"
          : staleOptionalPaths.size
            ? "Saved data · stale"
            : pending.size
              ? "Saved data · refreshing"
              : "Saved data"
        : cacheFailed
          ? "Local cache unavailable"
          : !online()
            ? "Offline · no saved data"
            : pending.size
              ? "Loading…"
              : "",
  });
  let previousStatus = "";
  function notify(changed = false) {
    if (disposed) return;
    // These two routine cache states are intentionally absent from every
    // view. Their transitions must not make subscribers reload visible DOM.
    const current = status().label;
    const label =
      current === "Saved data" || current === "Saved data · refreshing"
        ? ""
        : current;
    if (!changed && label === previousStatus) return;
    previousStatus = label;
    if (notification !== null) return;
    notification = setTimeout(() => {
      notification = null;
      if (!disposed) for (const listener of listeners.keys()) listener();
    }, 0);
  }
  async function stored(path) {
    try {
      return await cache.get(await scope, path);
    } catch {
      cacheFailed = true;
      return null;
    }
  }
  function unwrap(entry) {
    if (entry.value.error)
      throw new HubError(entry.value.error.status, entry.value.error.message);
    return structuredClone(entry.value.data);
  }
  function refresh(path) {
    if (disposed) return Promise.reject(new Error("Workspace is locked."));
    // A refresh that began before a confirmed write may return pre-write data,
    // so a later read waits for it and then asks the hub again.
    if (pending.has(path))
      return pendingRevisions.get(path) === revision
        ? pending.get(path)
        : pending
            .get(path)
            .catch(() => {})
            .then(() => refresh(path));
    if (!online()) {
      failed = true;
      notify();
      return Promise.reject(
        new HubError(
          0,
          "Offline. Connect to load data that has not been saved on this browser.",
        ),
      );
    }
    checked.set(path, now());
    const requestedRevision = revision;
    const staleAtStart = staleGeneration;
    let again = false;
    const optionalAuthAtStart = optionalAuthenticationError;
    const checkOptionalAuthentication = () => {
      if (
        optionalAuthenticationError &&
        optionalAuthenticationError !== optionalAuthAtStart
      )
        throw optionalAuthenticationError;
    };
    const work = (async () => {
      let old;
      try {
        old = await stored(path);
        if (disposed) throw new Error("Workspace is locked.");
        const url = new URL(path, client.base);
        const previousMessages = old?.value.data?.messages;
        const incremental =
          /\/messages$/.test(url.pathname) &&
          url.searchParams.get("latest") === "1" &&
          previousMessages?.length;
        const limit = Math.max(
          1,
          Math.min(1000, Number(url.searchParams.get("limit")) || 50),
        );
        // A saved roster with a cursor asks for the agents changed since it.
        const previousRoster = old?.value.data;
        const rosterCursor =
          /^\/v1\/tasks\/[^/]+\/agents$/.test(url.pathname) &&
          !url.search &&
          Array.isArray(previousRoster?.agents) &&
          typeof previousRoster.cursor === "string" &&
          previousRoster.cursor;
        let data, rosterChanged;
        if (rosterCursor) {
          url.searchParams.set("since", rosterCursor);
          const delta = await client.request(url.pathname + url.search, {
            timeoutMs: 15000,
          });
          if (
            delta?.changes &&
            typeof delta.cursor === "string" &&
            Array.isArray(delta.agents)
          ) {
            const removed = delta.removed || [];
            rosterChanged =
              delta.agents.length > 0 ||
              removed.length > 0 ||
              delta.cursor !== rosterCursor;
            data = rosterChanged
              ? {
                  agents: mergeAgents(
                    previousRoster.agents,
                    delta.agents,
                    removed,
                  ),
                  cursor: delta.cursor,
                }
              : previousRoster;
          } else {
            // A reset, or a hub that ignored since, sends the whole roster.
            data = { agents: delta.agents, cursor: delta.cursor };
            if (typeof data.cursor !== "string") delete data.cursor;
          }
        } else if (incremental) {
          url.searchParams.delete("latest");
          url.searchParams.set("after", previousMessages.at(-1).seq);
          data = await client.request(url.pathname + url.search, {
            timeoutMs: 15000,
          });
          // Messages are immutable. Small deltas avoid downloading the entire
          // visible conversation on every new message over a slow connection.
          if (data.messages.length < limit)
            data = {
              ...data,
              messages: [...previousMessages, ...data.messages].slice(-limit),
            };
          else data = await client.request(path, { timeoutMs: 15000 });
        } else data = await client.request(path, { timeoutMs: 15000 });
        // Resolved before the checks below, so nothing runs between them and
        // the bookkeeping after them.
        const key = await scope;
        if (disposed) throw new Error("Workspace is locked.");
        // A concurrent ordinary success must not erase an authentication
        // rejection from the newly independent owner read. A later explicit
        // connection refresh can still recover using the existing auth path.
        checkOptionalAuthentication();
        if (requestedRevision !== revision) {
          checked.delete(path);
          notify(true);
          return data;
        }
        const changed =
          rosterChanged ??
          JSON.stringify(old?.value.data) !== JSON.stringify(data);
        noteCursor(path, data);
        // The caller gets the data without waiting for the encrypted save.
        // The cache takes the entry into memory before put returns, and
        // refuses it once the vault locks or this client is disposed.
        if (changed || !old || !(now() - old.savedAt < RESAVE_MS))
          cache.put(key, path, { data }).then(
            (retained) => {
              if (disposed || !retained || saved) return;
              saved = true;
              notify();
            },
            () => {
              if (disposed) return;
              cacheFailed = true;
              notify();
            },
          );
        const recoveredOptional = optionalFailures.delete(path);
        staleOptionalPaths.delete(path);
        failed = false;
        authenticationError = null;
        optionalAuthenticationError = null;
        dirty.delete(path);
        // An event during the request may not be in this response.
        if (staleGeneration === staleAtStart) stale.delete(path);
        else again = true;
        if (recoveredOptional || changed) notify(true);
        if (changed && unlistened.has(path) && !attended()) unheard = true;
        return data;
      } catch (error) {
        if (disposed) throw error;
        if (error.status === 401 || error.status === 403) {
          authenticationError = error;
          if (optionalRead(path)) optionalAuthenticationError = error;
          await cache.clear(await scope).catch(() => {});
          saved = false;
          staleOptionalPaths.clear();
        } else if (error.status === 404 || error.status === 410) {
          await cache
            .put(await scope, path, {
              error: { status: error.status, message: error.message },
            })
            .catch(() => {});
          dirty.delete(path);
          staleOptionalPaths.delete(path);
        } else if (!optionalRead(path)) failed = true;
        else if (old && !old.value.error) staleOptionalPaths.add(path);
        // An unsupported/transient optional read must not flip ordinary cached
        // views offline or trigger an endless read -> failure -> reload loop.
        if (optionalRead(path) && ![401, 403].includes(error.status)) {
          const newlyUnavailable = !optionalFailures.has(path);
          optionalFailures.set(path, error);
          notify(newlyUnavailable);
        } else notify(true);
        throw error;
      } finally {
        pending.delete(path);
        pendingRevisions.delete(path);
        notify();
        if (again && !disposed && now() - touched.get(path) < refreshMs * 2)
          void refresh(path).catch(() => {});
      }
    })();
    pending.set(path, work);
    pendingRevisions.set(path, requestedRevision);
    notify();
    return work;
  }
  // A background refresh of a served entry starts after the next frame, so
  // its response, parsing and save never land between the view's render and
  // its paint. The timeout covers documents that are not painting.
  function refreshAfterPaint(path) {
    if (deferred.has(path) || pending.has(path)) return;
    deferred.add(path);
    let started = false;
    const start = () => {
      if (started) return;
      started = true;
      clearTimeout(fallback);
      deferred.delete(path);
      if (!disposed) void refresh(path).catch(() => {});
    };
    const painting = typeof requestAnimationFrame === "function";
    const fallback = setTimeout(start, painting ? 250 : 0);
    if (painting) requestAnimationFrame(() => setTimeout(start, 0));
  }
  async function read(path) {
    if (disposed) throw new Error("Workspace is locked.");
    paths.add(path);
    touched.set(path, now());
    const entry = await stored(path);
    if (disposed) throw new Error("Workspace is locked.");
    if (authenticationError) throw authenticationError;
    if (
      optionalFailures.has(path) &&
      (!entry || entry.value.error) &&
      now() - (checked.get(path) || 0) < refreshMs
    )
      throw optionalFailures.get(path);
    if (entry && !entry.value.error) noteCursor(path, entry.value.data);
    if (
      entry &&
      (!dirty.has(path) ||
        // A transient optional failure leaves presentation data usable while
        // its bounded background retry runs, including after invalidation.
        staleOptionalPaths.has(path) ||
        (failed && now() - (checked.get(path) || 0) < refreshMs))
    ) {
      saved = true;
      if (!attended()) unlistened.add(path);
      // A followed read refreshes once per client session; its caller
      // keeps it current after that.
      if (
        !checked.has(path) ||
        (!selfFollowed(path) &&
          ((stale.has(path) && !failed) ||
            now() - checked.get(path) >= refreshMs))
      )
        refreshAfterPaint(path);
      notify();
      return unwrap(entry);
    }
    try {
      return await refresh(path);
    } catch (error) {
      if (entry && !authenticationError && ![404, 410].includes(error.status)) {
        saved = true;
        notify();
        return unwrap(entry);
      }
      throw error;
    }
  }
  function invalidate() {
    revision++;
    capabilityGeneration++;
    capabilityMemo = null;
    capabilityRead = null;
    for (const task of new Set([...auditEpochs.keys(), ...auditMemory.keys()]))
      auditEpochs.set(task, (auditEpochs.get(task) || 0) + 1);
    // A failure before the write must not keep serving pre-write data; one
    // after it does, through the refresh it makes.
    for (const path of paths) {
      dirty.add(path);
      checked.delete(path);
      staleOptionalPaths.delete(path);
    }
    notify(true);
  }
  // A feed page marks stale only the reads its events can affect.
  function markStale(events) {
    staleGeneration++;
    for (const task of new Set([...auditEpochs.keys(), ...auditMemory.keys()]))
      auditEpochs.set(task, (auditEpochs.get(task) || 0) + 1);
    const scopes = events.map(staleScope);
    for (const path of paths) {
      if (selfFollowed(path)) continue;
      const pathname = new URL(path, client.base).pathname;
      if (scopes.some((affects) => affects(pathname))) stale.add(path);
    }
  }
  // One hub feed per project for the life of this client. Views attach and
  // detach; a later view resumes from the kept cursor instead of replaying
  // every retained event. The initial catch-up marks reads stale once, at its
  // end: its first short page, a quiet full page that the hub confirms no
  // event follows, or a feed error. A slow next page alone never ends it.
  // After that every page marks reads stale. Views ignore event payloads, so
  // they hear only the last page of the catch-up.
  function sharedFeed(task, after = 0) {
    if (feeds.has(task)) return feeds.get(task);
    const shared = { views: new Set(), quiet: null };
    let changes = [],
      caughtUp = false,
      last = null;
    const flush = () => {
      clearTimeout(shared.quiet);
      shared.quiet = null;
      caughtUp = true;
      if (disposed) return;
      if (changes.length) markStale(changes);
      changes = [];
      const [events, cursor] = last;
      for (const view of shared.views)
        Promise.resolve()
          .then(() => view.onEvents(events, cursor))
          .catch(view.onError);
    };
    // One read without waiting: no event after the cursor means caught up.
    // A failed probe ends the catch-up rather than hold reads fresh forever.
    const probe = () => {
      shared.quiet = null;
      const cursor = last[1];
      const current = () => !disposed && !caughtUp && last[1] === cursor;
      if (!client.events) return flush();
      client.events(task, { after: cursor, limit: 1 }).then(
        (list) => {
          if (current() && !list?.events?.length) flush();
        },
        () => {
          if (current()) flush();
        },
      );
    };
    shared.feed = client.subscribe(
      task,
      (events, cursor) => {
        // Kept until the catch-up ends, so its stale marks cover every page.
        for (const event of events)
          if (event?.kind !== "heartbeat") changes.push(event);
        last = [events, cursor];
        clearTimeout(shared.quiet);
        if (!caughtUp && events.length >= FEED_PAGE)
          shared.quiet = setTimeout(probe, CATCH_UP_QUIET_MS);
        else flush();
      },
      {
        after,
        onError: (error) => {
          failed = true;
          notify();
          for (const view of shared.views) view.onError(error);
          // A failing feed ends a catch-up still waiting for its next page,
          // as a failed probe does, rather than hold reads fresh forever.
          if (!caughtUp && last) flush();
        },
      },
    );
    feeds.set(task, shared);
    return shared;
  }
  // An invalidation drops the memo and any read already in flight, so the
  // next caller asks the hub again.
  function readCapabilities() {
    capabilityRead ||= (async () => {
      const generation = capabilityGeneration;
      capabilityChecked = now();
      try {
        const value = await client.capabilities();
        if (!disposed && generation === capabilityGeneration)
          capabilityMemo = structuredClone(value);
        return value;
      } catch (error) {
        if (generation === capabilityGeneration) capabilityMemo = null;
        throw error;
      } finally {
        if (generation === capabilityGeneration) capabilityRead = null;
      }
    })();
    return capabilityRead;
  }
  function invalidateDecisions(task) {
    revision++;
    const prefix = `/v1/tasks/${task}/decisions`;
    for (const path of paths)
      if (new URL(path, client.base).pathname === prefix) {
        dirty.add(path);
        checked.delete(path);
        staleOptionalPaths.delete(path);
      }
    notify(true);
  }
  async function refreshDecisions(task) {
    invalidateDecisions(task);
    const prefix = `/v1/tasks/${task}/decisions`;
    const targets = [...paths].filter(
      (path) => new URL(path, client.base).pathname === prefix,
    );
    await Promise.all(
      targets.map(async (path) => {
        await pending.get(path)?.catch(() => {});
        if (dirty.has(path)) await refresh(path);
      }),
    );
  }
  const stopMutation = client.onMutation?.(invalidate);
  const query = (params = {}) => {
    const values = Object.entries(params).filter(
      ([, value]) => value !== undefined && value !== null && value !== "",
    );
    const q = new URLSearchParams(
      values.map(([key, value]) => [key, String(value)]),
    ).toString();
    return q ? "?" + q : "";
  };
  const auditKey = (task) => `/v1/tasks/${task}/message-audit/overlay`;
  async function auditOverlay(task) {
    if (auditMemory.has(task)) return structuredClone(auditMemory.get(task));
    const entry = await stored(auditKey(task));
    const value = entry?.value?.data;
    if (
      value?.version === 1 &&
      value.taskId === task &&
      value.records &&
      typeof value.records === "object"
    ) {
      auditMemory.set(task, value);
      saved = true;
      return structuredClone(value);
    }
    return { version: 1, taskId: task, checkpoint: "", records: {} };
  }
  async function saveAuditOverlay(task, value, epoch) {
    const previous = auditSaveQueues.get(task) || Promise.resolve();
    const save = previous
      .catch(() => {})
      .then(async () => {
        if (disposed) throw new Error("Workspace is locked.");
        if (auditEpochs.get(task) !== epoch) return false;
        const before = await auditOverlay(task);
        if (disposed) throw new Error("Workspace is locked.");
        if (auditEpochs.get(task) !== epoch) return false;
        const retained = await cache.put(await scope, auditKey(task), {
          data: value,
        });
        if (!retained)
          throw new Error(
            "The current audit overlay exceeds the encrypted 4 MiB cache bound.",
          );
        if (disposed) throw new Error("Workspace is locked.");
        if (auditEpochs.get(task) !== epoch) {
          // The complete write is serialized with all other audit saves. Restore
          // the last accepted projection before allowing a newer epoch to save.
          await cache.put(await scope, auditKey(task), { data: before });
          return false;
        }
        auditMemory.set(task, structuredClone(value));
        saved = true;
        return true;
      });
    auditSaveQueues.set(task, save);
    try {
      return await save;
    } finally {
      if (auditSaveQueues.get(task) === save) auditSaveQueues.delete(task);
    }
  }
  async function refreshAuditOverlay(task) {
    if (disposed) throw new Error("Workspace is locked.");
    const current = auditJobs.get(task);
    if (current && current.epoch === auditEpochs.get(task))
      return current.promise;
    const epoch = (auditEpochs.get(task) || 0) + 1;
    auditEpochs.set(task, epoch);
    let job;
    job = (async () => {
      let next = await auditOverlay(task);
      if (!online()) {
        failed = true;
        return next;
      }
      const records = structuredClone(next.records);
      let cursor = "";
      for (;;) {
        const page = await client.listMessageAuditChanges(task, {
          ...(cursor ? { cursor } : { checkpoint: next.checkpoint }),
          limit: 64,
        });
        for (const event of page.events || []) {
          const key = String(event.message.seq);
          records[key] = {
            ...records[key],
            message: event.message,
            current: event.after,
          };
        }
        if (page.nextCursor) {
          cursor = page.nextCursor;
          continue;
        }
        if (!page.checkpoint)
          throw new Error(
            "Audit feed ended without a completely-applied checkpoint.",
          );
        next = {
          version: 1,
          taskId: task,
          checkpoint: page.checkpoint,
          records,
          savedAt: now(),
        };
        if (!(await saveAuditOverlay(task, next, epoch)))
          return auditOverlay(task);
        failed = false;
        return next;
      }
    })()
      .catch((error) => {
        failed = true;
        notify(true);
        throw error;
      })
      .finally(() => {
        if (auditJobs.get(task)?.promise === job) auditJobs.delete(task);
      });
    auditJobs.set(task, { epoch, promise: job });
    return job;
  }
  async function loadMessageAudits(task, messages = []) {
    let overlay = await auditOverlay(task);
    if (online()) {
      try {
        overlay = await refreshAuditOverlay(task);
      } catch {
        // A complete prior checkpoint remains usable and truthfully stale.
      }
    }
    // Feed events carry the changing projection, not immutable creation
    // context. Bootstrap every visible record without an original so the UI
    // never invents an unclassified origin or loses an exact order reference.
    const missing = messages.filter(
      (message) => !overlay.records[String(message.seq)]?.original,
    );
    if (missing.length && online()) {
      const epoch = (auditEpochs.get(task) || 0) + 1;
      auditEpochs.set(task, epoch);
      const records = structuredClone(overlay.records);
      try {
        for (let start = 0; start < missing.length; start += 16) {
          const batch = await Promise.all(
            missing
              .slice(start, start + 16)
              .map((message) => client.getMessageAudit(task, message.seq)),
          );
          for (const record of batch)
            records[String(record.message.seq)] = record;
        }
        overlay = { ...overlay, records, savedAt: now() };
        if (!(await saveAuditOverlay(task, overlay, epoch)))
          overlay = await auditOverlay(task);
      } catch (error) {
        if (disposed) throw error;
        overlay = await auditOverlay(task);
        if (disposed) throw new Error("Workspace is locked.");
        failed = true;
        notify(true);
      }
    }
    return structuredClone(overlay.records);
  }
  return {
    ...client,
    cacheStatus: status,
    getUsage: (task, filters = {}) =>
      read(`/v1/tasks/${task}/usage` + query(filters)),
    getUsagePrices: (task) => read(`/v1/tasks/${task}/usage/prices`),
    setUsagePrices: async (task, body) => {
      const result = await client.setUsagePrices(task, body);
      invalidate();
      return result;
    },
    // Capability negotiation must reflect the connected hub. Persisting a 404
    // would strand this client on the legacy path after a hub upgrade, while
    // serving stale success offline could expose controls the hub cannot honor.
    // So the last answer is kept in memory for this client only: returned at
    // once while online and refreshed in the background, dropped on any
    // failure and on dispose.
    capabilities: async () => {
      if (disposed) throw new Error("Workspace is locked.");
      if (!online() || !capabilityMemo) return readCapabilities();
      if (now() - capabilityChecked >= refreshMs)
        void readCapabilities().catch(() => {});
      return structuredClone(capabilityMemo);
    },
    listOwnerObligations: async (task, params = {}) =>
      (
        await read(
          `/v1/tasks/${task}/obligations` +
            query({ owner: 1, open: 1, ...params }),
        )
      ).obligations,
    answerOwnerObligation: async (task, id, body) => {
      const result = await client.answerOwnerObligation(task, id, body);
      invalidate();
      return result;
    },
    listDelegationWindows: async (task) =>
      (await read(`/v1/tasks/${task}/delegation-windows`)).windows,
    openDelegationWindow: async (task, body) => {
      const result = await client.openDelegationWindow(task, body);
      invalidate();
      return result;
    },
    closeDelegationWindow: async (task, id, body) => {
      const result = await client.closeDelegationWindow(task, id, body);
      invalidate();
      return result;
    },
    listTasks: async () => (await read("/v1/tasks")).tasks,
    // The detail leaves its roster to the agents read, which refreshes by
    // changes since a cursor. An older hub ignores agents=none and its detail
    // still carries the roster, which passes through.
    getTask: async (id) => {
      const detail = await read(`/v1/tasks/${id}?agents=none`);
      if (!detail?.agentsOmitted) return detail;
      const { agentsOmitted: _omitted, ...rest } = detail;
      return { ...rest, agents: (await read(`/v1/tasks/${id}/agents`)).agents };
    },
    listAgents: async (id) => (await read(`/v1/tasks/${id}/agents`)).agents,
    getAgent: (task, id) => read(`/v1/tasks/${task}/agents/${id}`),
    listMessages: async (task, params) =>
      (await read(`/v1/tasks/${task}/messages` + query(params))).messages,
    getMessageAudit: (task, seq) =>
      read(`/v1/tasks/${task}/message-audit/messages/${seq}`),
    listMessageAuditHistory: (task, seq, params) =>
      read(
        `/v1/tasks/${task}/message-audit/messages/${seq}/history` +
          query(params),
      ),
    loadMessageAudits,
    refreshMessageAuditOverlay: refreshAuditOverlay,
    listDecisions: (task, params) =>
      read(`/v1/tasks/${task}/decisions` + query(params)),
    listInterventions: (task, params) =>
      read(`/v1/tasks/${task}/interventions` + query(params)),
    handlerABReport: (task) => read(`/v1/tasks/${task}/handler-ab/report`),
    // {followed: true} says the caller keeps this page current by
    // listWorkItemChanges, so feed events and timers leave it alone.
    listWorkItems: (params, { followed: follow = false } = {}) => {
      const path = "/v1/work-items" + query(params);
      if (follow) followed.add(path);
      return read(path);
    },
    // An uncached changes-since read. A reset, or an answer that is not a
    // changes answer (a hub that ignored since), marks every work-items read
    // dirty, so the caller's full reload waits for the network. A paged
    // answer (limit, more) is an ordinary changes answer: the caller reads
    // on from its cursor.
    listWorkItemChanges: async (params) => {
      if (disposed) throw new Error("Workspace is locked.");
      const data = await client.request("/v1/work-items" + query(params), {
        timeoutMs: 15000,
      });
      if (data?.reset || !data?.changes) {
        revision++;
        for (const path of paths)
          if (new URL(path, client.base).pathname === "/v1/work-items") {
            dirty.add(path);
            checked.delete(path);
          }
      }
      return data;
    },
    getWorkItem: (task, id) => read(`/v1/tasks/${task}/work-items/${id}`),
    listWorkItemRevisions: (task, id, params) =>
      read(`/v1/tasks/${task}/work-items/${id}/revisions` + query(params)),
    getWorkItemRevision: (task, id, revision) =>
      read(`/v1/tasks/${task}/work-items/${id}/revisions/${revision}`),
    listWorkItemHistoryGaps: (task, id, params) =>
      read(`/v1/tasks/${task}/work-items/${id}/history-gaps` + query(params)),
    listWorkItemMessages: (task, id, params) =>
      read(`/v1/tasks/${task}/work-items/${id}/messages` + query(params)),
    getNarrativeOverview: (task, id, params = {}) =>
      read(`/v1/tasks/${task}/work-items/${id}/narrative` + query(params)),
    listNarrativeTimeline: (task, id, params) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/timeline` + query(params),
      ),
    listNarrativeArtifacts: (task, id, params) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/artifacts` +
          query(params),
      ),
    listNarrativeArtifactVersions: (task, id, artifact, params) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/artifacts/${encodeURIComponent(artifact)}/versions` +
          query(params),
      ),
    getNarrativeArtifactVersion: (task, id, artifact, version) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/artifacts/${encodeURIComponent(artifact)}/versions/${version}`,
      ),
    listNarrativeLinks: (task, id, params) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/links` + query(params),
      ),
    listNarrativeCoverage: (task, id, params) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/coverage` + query(params),
      ),
    listNarrativeReports: (task, id, params) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/reports` + query(params),
      ),
    getNarrativeReportVersion: (task, id, report, version) =>
      read(
        `/v1/tasks/${task}/work-items/${id}/narrative/reports/${encodeURIComponent(report)}/versions/${version}`,
      ),
    listQueue: (task, params = {}) =>
      read(`/v1/tasks/${task}/queue` + query(params)),
    getQueueEntry: (task, entry) =>
      read(`/v1/tasks/${task}/queue/${encodeURIComponent(entry)}`),
    listQueueHistory: (task, entry, params = {}) =>
      read(
        `/v1/tasks/${task}/queue/${encodeURIComponent(entry)}/history` +
          query(params),
      ),
    listQueueChanges: (task, params = {}) =>
      read(`/v1/tasks/${task}/queue/changes` + query(params)),
    invalidate,
    invalidateDecisions,
    refreshDecisions,
    refreshConnection() {
      if (disposed) return;
      failed = !online();
      const work = [];
      if (online())
        for (const path of paths)
          if (now() - touched.get(path) < refreshMs * 2 && !selfFollowed(path))
            work.push(refresh(path));
      notify();
      return Promise.allSettled(work);
    },
    subscribe(task, onEvents, options = {}) {
      const changed = () => {
        Promise.resolve()
          .then(() => onEvents([], 0))
          .catch(options.onError || (() => {}));
      };
      listeners.set(changed, options.background);
      if (!options.background?.()) {
        unlistened.clear();
        if (unheard) {
          unheard = false;
          changed();
        }
      }
      const view = { onEvents, onError: options.onError || (() => {}) };
      const shared = sharedFeed(task, options.after);
      shared.views.add(view);
      const timer = setInterval(() => {
        if (online())
          for (const path of paths)
            if (
              now() - touched.get(path) < refreshMs * 2 &&
              !selfFollowed(path) &&
              (!checked.has(path) || now() - checked.get(path) >= refreshMs)
            )
              void refresh(path).catch(() => {});
      }, refreshMs);
      const stop = () => {
        listeners.delete(changed);
        shared.views.delete(view);
        clearInterval(timer);
        stops.delete(stop);
      };
      stops.add(stop);
      return { stop, cursor: shared.feed.cursor };
    },
    dispose() {
      disposed = true;
      for (const task of auditEpochs.keys())
        auditEpochs.set(task, (auditEpochs.get(task) || 0) + 1);
      for (const stop of stops) stop();
      for (const shared of feeds.values()) {
        shared.feed.stop();
        clearTimeout(shared.quiet);
      }
      feeds.clear();
      capabilityMemo = null;
      listeners.clear();
      clearTimeout(notification);
      stopMutation?.();
      cache.dispose?.();
    },
  };
}
