import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { spawn, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { createServer } from "node:http";
import { fileURLToPath } from "node:url";
import { dirname, resolve } from "node:path";
import { exampleTeam } from "../client/team-examples.js";
import { teamLaunchPlan } from "../client/team-launch-plan.js";
import { MAX_AGENT_PROMPT_BYTES } from "../shared/tmux-command.js";
import {
  BOUNDED_WORK_CONTEXT_BYTES,
  MAX_WORK_CONTEXT_BYTES,
} from "../shared/work-context.js";
import { prepareWorkItemContext } from "../client/work-item-context.js";
import { createHubClient } from "../client/hub-client.js";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const task = "tsk_1111111111111111",
  item = "wi_2222222222222222";
// The prepared context carries the exact item revision, including its kind.
const contextFor = (kind) => ({
  version: 1,
  itemTaskId: task,
  itemId: item,
  itemRevision: 1,
  workOrderMessage: { taskId: task, seq: 7 },
  history: kind === undefined ? {} : { revision: { kind } },
});
const routingFor = (context) => ({
  workItemTaskId: task,
  workItemId: item,
  workItemRevision: 1,
  workOrderTaskId: task,
  workOrderMessageSeq: 7,
  workContextBundle: context,
});
const context = contextFor("feature"),
  routing = routingFor(context);
const handler = {
  role: "database_handler",
  name: "existing-handler",
  status: "running",
};

const source = readFileSync(
  resolve(root, "hub/internal/teamplan/plan.mjs"),
  "utf8",
);
const uiPlan = (context, template = "planned") =>
  teamLaunchPlan({
    team: exampleTeam(template),
    servers: [{ id: "local", name: "fixture" }],
    mainServerId: "local",
    projectFolders: { local: root },
    itemRouting: routingFor(context),
    handler,
  });
const cliPlan = (context, template = "planned") =>
  spawnSync(process.execPath, ["--input-type=module", "-e", source], {
    input: JSON.stringify({
      hub: "http://localhost",
      task,
      item,
      revision: 1,
      order: 7,
      template,
      cwd: root,
      host: "fixture",
      handler,
      workContextBundle: context,
    }),
    encoding: "utf8",
  });

test("CLI embedded planner and TailOS resolve identical complete member fields", () => {
  const ui = uiPlan(context);
  const cli = cliPlan(context);
  assert.equal(cli.status, 0, cli.stderr);
  const resolved = JSON.parse(cli.stdout);
  assert.deepEqual(resolved.plan, ui);
  assert.deepEqual(resolved.itemRouting, routing);
  assert.deepEqual(
    ui.map((entry) => entry.fields.reasoning),
    ["medium", "high", "high", "high", "high", "high"],
  );
  assert.deepEqual(
    ui.map((entry) => entry.fields.name),
    [
      "lead-22222222",
      "planner-22222222",
      "plan-reviewer-22222222",
      "builder-22222222",
      "verifier-22222222",
      "reviewer-22222222",
    ],
  );
  assert.ok(ui.every((entry) => !entry.fields.name.startsWith("database-")));
});

// wi_ade4aa60c5d9b55e: a feature adds a plan reviewer in its own session;
// wi_5688dd291b5f6455 runs it on the planner's model, Claude Opus 5.6.
test("a feature launch adds an Opus 5.6 plan reviewer beside the Opus planner", () => {
  const fields = Object.fromEntries(
    uiPlan(context).map(({ fields }) => [fields.name, fields]),
  );
  const reviewer = fields["plan-reviewer-22222222"];
  assert.deepEqual(
    [reviewer.runtime, reviewer.run, reviewer.model, reviewer.reasoning, reviewer.role],
    ["claude", "claude", "claude-opus-5-6", "high", "Plan review"],
  );
  const planner = fields["planner-22222222"];
  assert.deepEqual(
    [planner.runtime, planner.model],
    ["claude", "claude-opus-5-6"],
  );
});

// wi_5688dd291b5f6455: the swarm workers ran on Codex before the owner paused
// OpenAI models in shipped templates.
test("a swarm launch starts four Opus 5.6 workers on Claude Code in TailOS and the embedded planner", () => {
  const ui = uiPlan(context, "swarm");
  const cli = cliPlan(context, "swarm");
  assert.equal(cli.status, 0, cli.stderr);
  assert.deepEqual(JSON.parse(cli.stdout).plan, ui);
  const workers = ui
    .map(({ fields }) => fields)
    .filter(({ name }) => /^worker\d-/.test(name));
  assert.deepEqual(
    workers.map((w) => [w.runtime, w.run, w.model, w.reasoning]),
    Array(4).fill(["claude", "claude", "claude-opus-5-6", ""]),
  );
});

test("a bug launch has five members and no plan reviewer in TailOS and the CLI", () => {
  const bug = contextFor("bug");
  const ui = uiPlan(bug);
  const cli = cliPlan(bug);
  assert.equal(cli.status, 0, cli.stderr);
  assert.deepEqual(JSON.parse(cli.stdout).plan, ui);
  assert.deepEqual(
    ui.map((entry) => entry.fields.name),
    [
      "lead-22222222",
      "planner-22222222",
      "builder-22222222",
      "verifier-22222222",
      "reviewer-22222222",
    ],
  );
  assert.ok(ui.every((entry) => entry.fields.role !== "Plan review"));
});

test("a launch context without the item kind is refused", () => {
  assert.throws(() => uiPlan(contextFor(undefined)), /kind is missing/);
  assert.throws(() => uiPlan(contextFor("task")), /kind is missing/);
  const cli = cliPlan(contextFor(undefined));
  assert.notEqual(cli.status, 0);
  assert.match(cli.stderr, /kind is missing/);
});

test("shared planner requires the existing database handler", () => {
  assert.throws(
    () =>
      teamLaunchPlan({
        team: exampleTeam("planned"),
        servers: [{ id: "local" }],
        mainServerId: "local",
        itemRouting: routing,
      }),
    /Set up database handler/,
  );
});

// wi_f8d48780626165cc: the queue-only small-change lane launches its lead,
// builder and reviewer, lead first; the lead is also the distinct verifier.
test("a small-change launch has three members, lead first, in TailOS and the CLI", () => {
  const bug = contextFor("bug");
  const ui = uiPlan(bug, "small");
  const cli = cliPlan(bug, "small");
  assert.equal(cli.status, 0, cli.stderr);
  assert.deepEqual(JSON.parse(cli.stdout).plan, ui);
  assert.deepEqual(
    ui.map((entry) => entry.fields.name),
    ["lead-22222222", "builder-22222222", "reviewer-22222222"],
  );
  assert.ok(
    ui.every(
      (entry) =>
        !/^(planner|plan-reviewer|verifier|database)-/.test(entry.fields.name),
    ),
  );
  const lead = ui[0].fields.prompt;
  assert.ok(lead.startsWith("Role: Small-change lead and verifier\n\n"));
  assert.ok(Buffer.byteLength(lead) <= MAX_AGENT_PROMPT_BYTES, `small lead prompt is ${Buffer.byteLength(lead)} bytes`);
  for (const sentence of [
    "run tt ack SEQ before you start",
    "run tt withdraw SEQ --reason TEXT",
    "Never ask through an interactive terminal prompt: ask the owner with tt ask, a teammate with tt send --kind question.",
    "inventory useful long-lived services",
    "node scripts/verify-matrix.mjs run PLAN_JSON EXTERNAL_LOG_DIRECTORY",
    "(1) freeze the verification plan naming you as verifier, (2) import your matrix receipt, (3) save done and accept the queue entry",
    "--work-item ID --work-item-revision N --work-order-message SEQ",
    "never widen: ask the owner with tt ask to requeue the item as Planned delivery",
    "run tt close --team",
    "Send no Start, plan or assignment gate REQUESTs",
  ])
    assert.ok(lead.includes(sentence), `small lead lacks ${sentence}`);
  assert.doesNotMatch(lead, /For each live Start, plan or assignment gate/);
  assert.doesNotMatch(lead, /Ask planner for a plan/);
  // A feature is refused at queue admission; the planner itself only needs
  // the kind, so it still resolves the same three seats.
  assert.equal(uiPlan(context, "small").length, 3);
});

// wi_9db258bd5c7d929e: the queue runner prepares the work context itself
// through the embedded plan.mjs. These tests serve a synthetic item from an
// in-process fake hub (never a live item) and run plan.mjs asynchronously,
// because spawnSync would block the event loop the fake hub answers on.
const hubTask = "tsk_3333333333333333",
  hubItem = "wi_4444444444444444";
const sha256 = (value) => createHash("sha256").update(value).digest("hex");
const syntheticRevision = (revision) => ({
  itemId: hubItem,
  taskId: hubTask,
  kind: "bug",
  title: `Synthetic revision ${revision}`,
  description: `Revision ${revision} scope: 中文 <>&"'\\ text.`,
  status: "open",
  priority: "high",
  itemSeq: 9,
  revision,
  scopeRevision: revision,
  createdAt: "2026-11-01T00:00:00Z",
  updatedAt: `2026-11-0${revision}T00:00:00Z`,
  attributionKind: "shared_workspace_claim",
  changeKind: revision === 1 ? "created" : "updated",
  provenance: "native",
});
const syntheticLink = (seq, itemRevision, text, extra = {}) => ({
  itemRevision,
  revisionCoverage: "verified",
  ...extra,
  message: {
    seq,
    taskId: hubTask,
    from: { agentId: "agt_5555555555555555", node: "fixture", user: "owner" },
    text,
    ...(extra.relationship && {
      workItems: [
        { itemTaskId: hubTask, itemId: hubItem, itemRevision, relationship: "primary" },
      ],
    }),
    envelope: { kind: "notice", subject: `Synthetic message ${seq}` },
    createdAt: `2026-11-02T00:${String(seq % 60).padStart(2, "0")}:00Z`,
  },
});
// The order is seq 20 at revision 3; the source is seq 10.
function syntheticItem(extraLinks = [], { revisionPad = "" } = {}) {
  const revisions = [1, 2, 3].map(syntheticRevision);
  if (revisionPad)
    for (const revision of revisions) revision.description += revisionPad;
  const links = [
    syntheticLink(10, 1, "Source: 中文 intake <b>&amp;</b> \"quoted\" 'single' back\\slash", { source: true }),
    syntheticLink(14, 1, "Earlier evidence with emoji 🙂 and tab\there", { relationship: "primary" }),
    syntheticLink(17, 2, "Scope amendment: 日本語 ✓", { relationship: "primary" }),
    syntheticLink(20, 3, "WORK ORDER for the synthetic item", { relationship: "primary" }),
    syntheticLink(23, 3, "Plan: <script>alert(1)</script> & done", { relationship: "primary" }),
    syntheticLink(26, 3, "Result:  line separator and \u0007 bell", { relationship: "primary" }),
    ...extraLinks,
  ];
  return {
    current: revisions[2],
    revisions,
    gaps: [],
    links,
    coverage: {
      complete: true,
      observedCurrentRevision: 3,
      latestMaterializedRevision: 3,
      snapshotCount: 3,
      gapCount: 0,
      conversationLinks: "explicit_only",
      explicitMessageCount: links.length,
      sourceMessageCount: 1,
      dispatchCount: 0,
    },
  };
}
// The bundle exactly as client/work-item-context.js built it on 9b28d602.
const fullBundleFor = (fixture) => ({
  version: 1,
  itemTaskId: hubTask,
  itemId: hubItem,
  itemRevision: 3,
  workOrderMessage: { taskId: hubTask, seq: 20 },
  history: {
    revision: fixture.current,
    revisions: fixture.revisions,
    gaps: fixture.gaps,
    messages: fixture.links,
    coverage: fixture.coverage,
  },
});
function page(values, url, field, coverage) {
  const after = Number(url.searchParams.get("after") || 0);
  const limit = Number(url.searchParams.get("limit") || 64);
  const next = after + limit < values.length ? after + limit : 0;
  return {
    [field]: values.slice(after, after + limit),
    ...(next && { nextAfter: next }),
    ...(coverage && { coverage }),
  };
}
async function withFakeHub(fixture, run) {
  const base = `/v1/tasks/${hubTask}/work-items/${hubItem}`;
  const server = createServer((req, res) => {
    const url = new URL(req.url, "http://fixture");
    let body;
    if (url.pathname === base) body = fixture.current;
    else if (url.pathname === base + "/revisions")
      body = page(fixture.revisions, url, "revisions", fixture.coverage);
    else if (url.pathname.startsWith(base + "/revisions/"))
      body = fixture.revisions.find(
        (revision) => revision.revision === Number(url.pathname.split("/").pop()),
      );
    else if (url.pathname === base + "/history-gaps")
      body = page(fixture.gaps, url, "gaps");
    else if (url.pathname === base + "/messages")
      body = page(fixture.links, url, "links", fixture.coverage);
    else if (url.pathname === base + "/order-scope")
      body = {
        taskId: hubTask,
        itemId: hubItem,
        itemRevision: 3,
        orderMessageSeq: 20,
        scopeRevision: 3,
      };
    res.writeHead(body ? 200 : 404, { "Content-Type": "application/json" });
    res.end(JSON.stringify(body || { error: "not found" }));
  });
  await new Promise((done) => server.listen(0, "127.0.0.1", done));
  try {
    return await run(`http://127.0.0.1:${server.address().port}`);
  } finally {
    await new Promise((done) => server.close(done));
  }
}
const preparedPlan = (fixture) =>
  withFakeHub(
    fixture,
    (hub) =>
      new Promise((done, fail) => {
        const child = spawn(process.execPath, ["--input-type=module", "-e", source]);
        let stdout = "",
          stderr = "";
        child.stdout.setEncoding("utf8").on("data", (chunk) => (stdout += chunk));
        child.stderr.setEncoding("utf8").on("data", (chunk) => (stderr += chunk));
        child.on("error", fail);
        child.on("close", (status) => done({ status, stdout, stderr }));
        child.stdin.end(
          JSON.stringify({
            hub,
            task: hubTask,
            item: hubItem,
            revision: 3,
            order: 20,
            template: "planned",
            cwd: root,
            host: "fixture",
            handler,
          }),
        );
      }),
  );
const preparedBundle = async (fixture) => {
  const cli = await preparedPlan(fixture);
  assert.equal(cli.status, 0, cli.stderr);
  return JSON.stringify(JSON.parse(cli.stdout).itemRouting.workContextBundle);
};

// Captured on 9b28d6029d1f8ce8c3bed61295cff36815253788, before the bounded rule.
const UNDER_LIMIT_BUNDLE_SHA256 =
  "e27681f152b97308cc5db7baf87e8b057d3325d21e1b97bedf753a483aceb4da";
test("an item under the context limit prepares the same bytes as before the bounded rule", async () => {
  const fixture = syntheticItem();
  const bundle = await preparedBundle(fixture);
  assert.equal(bundle, JSON.stringify(fullBundleFor(fixture)));
  assert.equal(sha256(bundle), UNDER_LIMIT_BUNDLE_SHA256);
});

test("a bundle of exactly the context limit is prepared in full, unbounded", async () => {
  const pad = (text) => syntheticLink(29, 3, text, { relationship: "primary" });
  const unpadded = Buffer.byteLength(
    JSON.stringify(fullBundleFor(syntheticItem([pad("")]))),
  );
  const fixture = syntheticItem([pad("x".repeat(MAX_WORK_CONTEXT_BYTES - unpadded))]);
  const bundle = await preparedBundle(fixture);
  assert.equal(Buffer.byteLength(bundle), MAX_WORK_CONTEXT_BYTES);
  assert.equal(bundle, JSON.stringify(fullBundleFor(fixture)));
  const parsed = JSON.parse(bundle);
  assert.equal(parsed.history.coverage.bounded, undefined);
  assert.equal(parsed.history.messageReferences, undefined);
});

// About 270 links of about 3 KB, current-revision links interleaved by seq
// with older ones so the revision-first order is observable.
const oversizedLinks = () =>
  Array.from({ length: 270 }, (_, index) => {
    const seq = 100 + index;
    const itemRevision = seq % 3 === 0 ? 3 : (seq % 3) ;
    return syntheticLink(
      seq,
      itemRevision,
      `Message ${seq}: ` + "中文 evidence <>&\"' ".repeat(150),
      { relationship: "primary" },
    );
  });
const READ_WITH =
  "Messages in history.messageReferences are not in this bundle. Read one in full with tt inbox --seq N when its taskId is this project's; otherwise ask the database handler.";

test("an item with about 800 KiB of linked messages prepares a bounded bundle", async () => {
  const fixture = syntheticItem(oversizedLinks());
  const complete = JSON.stringify(fullBundleFor(fixture));
  assert.ok(Buffer.byteLength(complete) > 780 * 1024, `fixture is ${Buffer.byteLength(complete)} bytes`);
  const serialized = await preparedBundle(fixture);
  const size = Buffer.byteLength(serialized);
  assert.ok(size <= BOUNDED_WORK_CONTEXT_BYTES, `bounded bundle is ${size} bytes`);
  const bundle = JSON.parse(serialized);
  const { history } = bundle;
  assert.deepEqual(history.revision, fixture.current);
  assert.deepEqual(history.revisions, fixture.revisions);
  assert.deepEqual(history.gaps, fixture.gaps);
  const fullSeqs = history.messages.map((link) => link.message.seq);
  const referenceSeqs = history.messageReferences.map((reference) => reference.seq);
  assert.ok(fullSeqs.includes(20), "the order is in full");
  assert.ok(fullSeqs.includes(10), "the source is in full");
  assert.ok(!referenceSeqs.includes(20) && !referenceSeqs.includes(10));
  // Every input link appears exactly once, full links unchanged and in page order.
  assert.deepEqual(
    [...fullSeqs, ...referenceSeqs].sort((a, b) => a - b),
    fixture.links.map((link) => link.message.seq).sort((a, b) => a - b),
  );
  const bySeq = new Map(fixture.links.map((link) => [link.message.seq, link]));
  assert.deepEqual(history.messages, fixture.links.filter((link) => fullSeqs.includes(link.message.seq)));
  assert.deepEqual(referenceSeqs, fixture.links.map((link) => link.message.seq).filter((seq) => referenceSeqs.includes(seq)));
  for (const reference of history.messageReferences) {
    const link = bySeq.get(reference.seq);
    assert.deepEqual(reference, {
      itemRevision: link.itemRevision,
      revisionCoverage: "verified",
      relationship: "primary",
      taskId: hubTask,
      seq: reference.seq,
      from: link.message.from,
      kind: "notice",
      subject: `Synthetic message ${reference.seq}`,
      createdAt: link.message.createdAt,
      textBytes: Buffer.byteLength(link.message.text),
      textSha256: sha256(link.message.text),
    });
  }
  const { bounded, ...hubCoverage } = history.coverage;
  assert.deepEqual(hubCoverage, fixture.coverage);
  assert.deepEqual(bounded, {
    rule: "newest-first-v1",
    limitBytes: MAX_WORK_CONTEXT_BYTES,
    budgetBytes: BOUNDED_WORK_CONTEXT_BYTES,
    completeHistoryBytes: Buffer.byteLength(complete),
    completeHistorySha256: sha256(complete),
    readWith: READ_WITH,
    fullMessageCount: history.messages.length,
    referenceMessageCount: history.messageReferences.length,
  });
  assert.match(bounded.readWith, /tt inbox --seq N/);
  // newest-first-v1: current-revision links by seq descending, then the
  // rest, in full up to the first that does not fit.
  const candidates = fixture.links
    .filter((link) => link.message.seq !== 10 && link.message.seq !== 20)
    .sort(
      (a, b) =>
        (a.itemRevision === 3 ? 0 : 1) - (b.itemRevision === 3 ? 0 : 1) ||
        b.message.seq - a.message.seq,
    );
  const chosen = fullSeqs.filter((seq) => seq !== 10 && seq !== 20).length;
  assert.ok(chosen > 0 && chosen < candidates.length);
  assert.deepEqual(
    candidates.slice(0, chosen).map((link) => link.message.seq).sort((a, b) => a - b),
    fullSeqs.filter((seq) => seq !== 10 && seq !== 20).sort((a, b) => a - b),
  );
  assert.ok(
    candidates.slice(0, chosen).some((link) => link.itemRevision !== 3),
    "the selection reaches older revisions after every current one",
  );
  const next = candidates[chosen];
  const nextReference = history.messageReferences.find((reference) => reference.seq === next.message.seq);
  assert.ok(
    size + Buffer.byteLength(JSON.stringify(next)) - Buffer.byteLength(JSON.stringify(nextReference)) >
      BOUNDED_WORK_CONTEXT_BYTES + 2,
    "the next candidate does not fit",
  );
});

test("an oversized item prepares the same bounded bytes on retry and is still refused unbounded", async () => {
  const fixture = syntheticItem(oversizedLinks());
  assert.equal(await preparedBundle(fixture), await preparedBundle(fixture));
  await withFakeHub(fixture, async (hub) => {
    const client = createHubClient({ baseURL: hub, fetchImpl: (url, init) => fetch(url, init) });
    await assert.rejects(
      prepareWorkItemContext(client, {
        itemTaskId: hubTask,
        itemId: hubItem,
        itemRevision: 3,
        workOrderMessage: { taskId: hubTask, seq: 20 },
      }),
      /exceeds the 512 KiB session-context limit.*currently unsupported.*no context was truncated/,
    );
  });
});

test("an item too large even for a bounded bundle is refused with its counts and no plan", async () => {
  const fixture = syntheticItem(oversizedLinks(), { revisionPad: "r".repeat(160 * 1024) });
  const cli = await preparedPlan(fixture);
  assert.notEqual(cli.status, 0);
  assert.equal(cli.stdout, "");
  assert.match(
    cli.stderr,
    /too large even for a bounded launch bundle: 3 revisions, 2 messages in full and 274 by reference need \d+ bytes, over the 458752-byte budget\. .*no context was truncated/,
  );
});
