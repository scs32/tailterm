// Keep in sync with api.MaxAgentWorkItemContextBytes. Bounds apply to UTF-8
// serialized JSON, including every source/revision/message; never truncate
// (an oversized queue history is bounded by reference, below).
export const MAX_WORK_CONTEXT_BYTES = 512 * 1024;
const encoder = new TextEncoder();

export function serializedWorkContext(value) {
  const serialized = typeof value === "string" ? value : JSON.stringify(value);
  if (
    !serialized ||
    encoder.encode(serialized).byteLength > MAX_WORK_CONTEXT_BYTES
  )
    throw new Error(
      "This item’s complete immutable history exceeds the 512 KiB session-context limit. Starting this team is currently unsupported; no context was truncated.",
    );
  if (new TextDecoder().decode(encoder.encode(serialized)) !== serialized)
    throw new Error("Prepared work-item context must be valid UTF-8 JSON.");
  JSON.parse(serialized);
  return serialized;
}

// wi_9db258bd5c7d929e: a queue launch whose complete explicit history passes
// the limit carries a bounded bundle instead. Keep the rule, budget and
// sentence in sync with hub/internal/store/work_context.go.
export const BOUNDED_WORK_CONTEXT_RULE = "newest-first-v1";
export const BOUNDED_WORK_CONTEXT_BYTES = MAX_WORK_CONTEXT_BYTES - 64 * 1024;
export const BOUNDED_WORK_CONTEXT_READ_WITH =
  "Messages in history.messageReferences are not in this bundle. Read one in full with tt inbox --seq N when its taskId is this project's; otherwise ask the database handler.";

const byteLength = (text) => encoder.encode(text).byteLength;
async function sha256Hex(text) {
  const digest = await globalThis.crypto.subtle.digest(
    "SHA-256",
    encoder.encode(text),
  );
  return Array.from(new Uint8Array(digest), (byte) =>
    byte.toString(16).padStart(2, "0"),
  ).join("");
}

// A link carried by reference: enough to cite it and to check, against the
// hub's stored message, that it is the same text.
async function messageReference(link) {
  const message = link.message || {};
  const text = typeof message.text === "string" ? message.text : "";
  const envelope = message.envelope;
  return {
    itemRevision: link.itemRevision,
    revisionCoverage: link.revisionCoverage,
    ...(link.source !== undefined && { source: link.source }),
    ...(link.relationship !== undefined && { relationship: link.relationship }),
    taskId: message.taskId,
    seq: message.seq,
    from: message.from,
    kind: envelope?.kind || "",
    subject:
      envelope?.subject ||
      Array.from(text.split("\n", 1)[0]).slice(0, 120).join(""),
    createdAt: message.createdAt,
    textBytes: byteLength(text),
    textSha256: await sha256Hex(text),
  };
}

function boundedBundle(bundle, full, references, bounds) {
  const { revision, revisions, gaps, messages, coverage } = bundle.history;
  return {
    ...bundle,
    history: {
      revision,
      revisions,
      gaps,
      messages: messages.filter((_, index) => full.has(index)),
      messageReferences: references.filter((_, index) => !full.has(index)),
      coverage: {
        ...coverage,
        bounded: {
          ...bounds,
          fullMessageCount: full.size,
          referenceMessageCount: messages.length - full.size,
        },
      },
    },
  };
}

// Rule newest-first-v1. In full: the exact revision, every revision, every
// gap, the primary work-order link and the source link. The other links are
// ordered current-revision first, then by seq descending, and carried in full
// in that order while the bundle stays within the budget, stopping at the
// first that does not fit; the rest are carried by reference. Deterministic:
// no clock, randomness or hub reads. An unbounded-size bundle is returned
// unchanged.
export async function boundWorkContext(bundle) {
  const complete = JSON.stringify(bundle);
  const completeHistoryBytes = byteLength(complete);
  if (completeHistoryBytes <= MAX_WORK_CONTEXT_BYTES) return bundle;
  const links = bundle.history.messages;
  const order = bundle.workOrderMessage;
  const mandatory = (link) =>
    link?.source === true ||
    (link?.relationship === "primary" &&
      link?.message?.taskId === order.taskId &&
      link?.message?.seq === order.seq);
  const references = [];
  for (const link of links) references.push(await messageReference(link));
  const full = new Set();
  links.forEach((link, index) => mandatory(link) && full.add(index));
  const bounds = {
    rule: BOUNDED_WORK_CONTEXT_RULE,
    limitBytes: MAX_WORK_CONTEXT_BYTES,
    budgetBytes: BOUNDED_WORK_CONTEXT_BYTES,
    completeHistoryBytes,
    completeHistorySha256: await sha256Hex(complete),
    readWith: BOUNDED_WORK_CONTEXT_READ_WITH,
  };
  const measure = () =>
    byteLength(JSON.stringify(boundedBundle(bundle, full, references, bounds)));
  let size = measure();
  if (size > BOUNDED_WORK_CONTEXT_BYTES)
    throw new Error(
      `This item’s history is too large even for a bounded launch bundle: ${bundle.history.revisions.length} revisions, ${full.size} messages in full and ${links.length - full.size} by reference need ${size} bytes, over the ${BOUNDED_WORK_CONTEXT_BYTES}-byte budget. Starting this team is currently unsupported; no context was truncated.`,
    );
  const candidates = links
    .map((link, index) => index)
    .filter((index) => !full.has(index))
    .sort(
      (a, b) =>
        (links[a].itemRevision === bundle.itemRevision ? 0 : 1) -
          (links[b].itemRevision === bundle.itemRevision ? 0 : 1) ||
        (links[b].message?.seq || 0) - (links[a].message?.seq || 0) ||
        b - a,
    );
  // Exact incremental size: JSON arrays concatenate their elements, and the
  // reference list never empties (the bounded bundle is smaller than the
  // complete one), so only the two counts' digit widths can also change.
  const digits = (value) => String(value).length;
  for (const index of candidates) {
    const next =
      size +
      byteLength(JSON.stringify(links[index])) -
      byteLength(JSON.stringify(references[index])) +
      digits(full.size + 1) -
      digits(full.size) +
      digits(links.length - full.size - 1) -
      digits(links.length - full.size);
    if (next > BOUNDED_WORK_CONTEXT_BYTES) break;
    full.add(index);
    size = next;
  }
  const result = boundedBundle(bundle, full, references, bounds);
  if (byteLength(serializedWorkContext(result)) !== size || size > BOUNDED_WORK_CONTEXT_BYTES)
    throw new Error("The bounded work-item context was measured inconsistently.");
  return result;
}

// Match encoding/json's RawMessage compaction without parsing/re-encoding its
// numbers, escape spelling, key order or string contents. Existing frozen JSON
// can contain integers beyond JavaScript's exact numeric range.
export function compactWorkContext(value) {
  const serialized = serializedWorkContext(value);
  let quoted = false,
    escaped = false,
    result = "";
  for (const character of serialized) {
    if (quoted) {
      result += character;
      if (escaped) escaped = false;
      else if (character === "\\") escaped = true;
      else if (character === '"') quoted = false;
    } else if (character === '"') {
      quoted = true;
      result += character;
    } else if (!/[\t\r\n ]/.test(character)) result += character;
  }
  return result;
}
