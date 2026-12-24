# Project overview

Updated September 13, 2026. Start here for the architecture and product model;
use [the handoff guide](handoff.md) for the actual deployment and migration.

Current Mini CLI deployment is accepted source
`5209674b61ce5f91d826e34908adf375379c4fe6`, Bug `wi_5209b017e66bbf20`
revision1/source order #5969/Mini release #6142. It validates prepared work-item
contexts before allocation-intent mutation. Independent package and installed
QA passed 14 synthetic CLI checks each; handler final acceptance #6254 is retained
in the [release acceptance](releases/allocation-context-5209674/release-acceptance.json).
The broader Bug remains open; digest-only API validation is not included.

The hub remains at the accepted successor/admission package
`5793de112e1b4c0a08d55fba17a7736e0bf2e0bf`, Feature
`wi_618c8ff87e6b8061` revision5, owner #5834 and operational order #5835.
It adds operationalRecords v2 while preserving reliableDelivery v1/v2/v3.
Independent installed QA and handler database checks are retained in the
[hub release acceptance](releases/successor-admission-5793de1/release-acceptance.json).
The CLI-only update changed no hub, frontend, Air, relay or networking service.
Neither release claims live provider continuation, unattended activation,
cleanup-obligation delivery or parent Feature completion. Older notes below
remain historical; the handoff's latest release entry is authoritative.

## Product and direction

Tailterm is a browser terminal workspace that makes multiple Tailscale-connected
servers feel like one place. SSH connections and the Tailscale client run in the
browser through Go WebAssembly; xterm.js renders terminals. Remote tmux keeps
sessions alive independently of a page or SSH connection.

The current development branch adds coordinated AI-agent teams, projects, scoped
Bugs and Features, shared messages, and encrypted cross-device profiles. It is published at
**https://tailos.tailarr.com**. The original **https://tailterm.tailarr.com** is a
separate, older release and must not be overwritten by this work.

The longer-term TailOS idea is a unified desktop across a tailnet, with a compact,
Omarchy-inspired appearance and eventually cross-machine file operations. That
is a direction, not a description of a finished operating system. The current
product is the terminal and agent-coordination workspace. Files is intentionally
hidden while its interface is reconsidered; a WASM IDE and desktop app platform
are not implemented.

## Architecture

```text
HTTPS static site (Cloudflare Pages project: tailos)
  └─ Browser
      ├─ UI: terminal groups, Projects, Board, Agents, Teams, Bugs, Features, settings
      ├─ encrypted local vault and optional encrypted profile sync
      ├─ xterm.js + WebGL / optional DOM rendering
      └─ Go WASM: Tailscale transport, SSH, SFTP
          ├─ remote SSH account → tmux sessions → agent CLI processes
          └─ existing private TrueNAS address → coordination hub → SQLite

Each agent host
  ├─ tt: spawn, briefing, inbox, messages, events, retirement, cleanup
  ├─ tt wrap: process lifecycle and heartbeats
  ├─ tt relay: exact Codex/Claude inbox wake-up and closed-task cleanup
  └─ locally installed agent runtimes and their own credentials/configuration
```

The static web host does not hold SSH credentials or proxy terminal traffic.
The hub stores shared coordination data and encrypted profile envelopes; it does
not execute arbitrary commands on agent machines. Browser actions launch remote
agents through SSH. An agent's `tt spawn` starts helpers locally on its own host.
There is no distributed job scheduler, automatic repository distribution, or
cross-machine git merge service.

The repository also retains an older optional Node.js SSH gateway under
`server/`. `npm run dev`, `npm run build`, and `npm start` relate to that mode.
The deployed frontend uses `npm run build:static` instead.

## Main concepts and behavior

### Connections, sessions, tabs, and groups

- Tailscale sign-in displays a locally generated QR code for phone login and
  keeps the original browser login link available. The sign-in dialog closes
  when the browser node connects; pending discovery can continue in its place.
  The phone authorizes this browser node, while vault and SSH login stay separate.
- A saved server describes SSH access to a tailnet destination.
- A tmux session lives on a remote machine. Browser panes attach to it.
- Every main terminal tab is a group, even if it contains one session.
- Ordinary groups can be rearranged and combined; panes can be resized.
- Ordinary pane dragging swaps positions. Holding physical Left Option places
  the dragged pane to the target's right; Shift + Left Option places it above.
  Right Option has no effect. The preview follows modifier changes while
  preserving project-group boundaries. From the keyboard, the Commands palette's
  "Move current pane" places the focused pane above, below, left or right of
  another pane in its group.
- Each task owns a dedicated group named after the task. Agent registration
  causes its pane to appear in that group, including agents spawned later.
- Task groups cannot merge into another task or ordinary group. An ordinary
  session can join a task group visually as a guest without becoming an agent.
- Default task layouts keep the orchestrator full-height on the left and add
  workers in stacked columns on the right. One worker stays beside the lead;
  two or three workers share one column, with equal lead/worker column widths.
  Four or more workers alternate across two balanced columns, with the lead
  and both worker columns each taking a third of the width. Every worker column
  is at least two panes high when the count permits, without empty panes.
  Saved automatic layouts adopt this rule; manual divider resizing, swaps and
  guest layouts are retained, and narrow screens still stack.
  Agent continuation groups have no lead: two or three workers stack in one
  full-width column, and four or more alternate across two balanced columns.
  Ordinary continuation groups keep their existing arrangement.
- A group holds at most eight panes (Appearance → Panes per group: 4–16).
  Further panes continue in an adjacent "‹group› (continued)", then
  "(continued 2)" group with the same project binding, hub mirror and restore.
  A closed pane frees its slot. An arriving pane returns to its recorded part
  if that part has room, otherwise it fills the earliest part with room, and
  otherwise it starts a new part. The orchestrator stays in the first part and
  empty parts disappear. Dropping
  onto a full group offers Send to the continuation or Make room; a group and its
  continuations reorder together. Lowering the limit moves extra panes on;
  raising it never merges parts. Plain groups over the limit continue the same
  way, and a plain part left with one pane becomes an ordinary tab.
- TailOS pins a **Home** area outside every group. It is the owner helper's
  control window and holds nothing else. Placement:

  | Pane                                                                      | In Home?                                                       |
  | ------------------------------------------------------------------------- | -------------------------------------------------------------- |
  | bound to the `owner_helper` agent                                         | always; it never leaves                                        |
  | bound to any other agent                                                  | never; it joins its project group (when shown, see below)      |
  | a terminal the owner opens (Start session, plain shell, Resume, bookmark) | never; it opens as an ordinary tab                             |
  | a launcher session the hub later reports as the helper                    | moves into Home when it is adopted                             |
  | restored, bound, roster not yet known                                     | its saved place until the roster arrives, then by its hub role |

  Workspaces saved by the earlier design, where the owner's shells shared Home,
  migrate on the first restore: the shells leave Home together as one ordinary
  group that keeps their arrangement (one shell becomes an ordinary tab) and the
  helper stays. It happens once; afterwards they are ordinary terminals.

  **Helper-only projects** (wi_649926f70aaa762a). A project with an owner
  helper shows only the helper, in Home, until the owner pulls other agents
  in; it has no project tab while none is shown. A closed helper still makes
  it a helper project: the hub replaces a closed helper with a fresh agent, so
  nothing opens and closes again between the two. A project that never had a
  helper shows all its agents as before.

  | Agent of a project                                  | Pane opens?                                                   |
  | --------------------------------------------------- | ------------------------------------------------------------- |
  | the owner helper                                    | always (in Home), unless the owner closed it                  |
  | another agent, project has a helper                 | only when the owner chose it (▾ menu, Board or Projects open) |
  | another agent, project has no helper                | yes, unless the owner closed its pane                         |
  | a launcher session the owner opened, adopted later  | yes; adoption marks it chosen                                 |
  | an agent the hub reports later, or a new run of one | only when it is chosen (chosen agents reopen on the new run)  |

  The ▾ on the Home tab and on each project tab (and every continued part)
  lists the project's other open agents, one sub-menu per work item named by
  its title with the item lead first, then "No work item". Titles are read
  when the roster first names an item, not when the menu opens; until a title
  loads, or while its read fails, the item id stands in, and a failed read is
  retried in the background (1 s, 3 s, 9 s, 27 s, then every minute, eight
  tries per page load) so the title replaces the id in an open menu without a
  reload. The helper and closed agents are not
  listed, and each row shows the agent's status. Choosing an agent opens its
  pane in the project tab and focuses it; choosing it again, or × on its pane,
  removes the pane. Removing never closes, retires or cleans up the agent and
  makes no hub call: the tmux session keeps running and choosing it again
  reattaches the same run. The menu stays open for several choices and works
  by keyboard (Enter or ArrowRight opens a sub-menu, ArrowLeft or Escape
  returns). The tab-strip "▾ Terminals" button, shown while any live project
  is bound, and the palette command "Project: pick terminals…" open the same
  menu for every bound project, so a project whose last pane was removed stays
  reachable. "Project: open terminals…" on a helper project opens that menu
  instead of every agent.

  The choice is saved per origin as `shownAgents` in the encrypted workspace.
  The login restore reads it before any reconnect: a saved pane of an agent
  that is not chosen is skipped (its session bookmark stays bound, since the
  agent is alive), so nothing opens only to close. A workspace saved before
  this has no `shownAgents` and restores only the helpers. When the roster is
  unknown at restore (hub down), saved panes reconnect as before and panes
  that are not chosen close once the roster arrives. In a helper project the
  saved project layout tracks only the chosen agents, so a pulled-in pane
  joins the earliest part with room.

  Home is never counted by Panes per group, never splits into "(continued)" and
  never reserves a project slot (the helper is not a project member). Nothing
  can be dragged or moved into Home and the helper cannot be dragged or moved
  out; the Home tab itself does not drag. When two projects each have a helper,
  both tile in Home and can swap or be placed beside each other there.

- Home shows alone, at the full width of the terminal area, at every window
  width: focusing the Home tab shows only the helper, and focusing a tab or
  group shows only that group. Home is never beside a group, so agent groups,
  roster changes, reconnects and refreshes do not move or resize it. The pinned
  Home tab stays at the start of the tab strip and is named from the hub role
  and the project, "Owner helper - ‹project›" ("Owner helper" until the project
  name is known), never from the tmux session name. The helper's pane header
  shows the same name and, while the helper is focused, so does the browser
  title: "Owner helper - ‹project› · Tailterm", after any pending-activity
  prefix. With no helper bound there is no Home tab and the title is the usual
  one. Home's panes, order and focus persist in the encrypted workspace. Server
  mode has no Home area.
- Closing or hiding a browser pane is distinct from terminating a remote session.
  Closing the page disconnects SSH but leaves ordinary remote tmux sessions alive.
- Closing a task explicitly terminates its owned agent sessions. Guest sessions
  survive and return to an ordinary group.

Server matching includes aliases learned from agent launch responses and a
bounded `hostname -s` probe. This matters because Mini reports `Stephens-Mini`,
which differs from some saved Tailscale/DNS names. Do not simplify matching back
to literal hostname equality.

Terminal layouts, bound project groups and the agents shown in helper
projects (`shownAgents`) are local to each browser origin.
After restoring a profile on another origin, use Board → project → Terminals
or Projects → More → Open terminals to attach the existing agents. A same-origin
saved project binding is restored even if its previous workspace had zero panes.
Project layouts also retain their split tree, divider proportions, pane order and
focused agent in the encrypted local workspace. Templates use project and agent
IDs, so changed browser pane IDs and out-of-order reconnects preserve the layout.
Temporary missing/hidden agents retain their positions; a confirmed hub roster
removes deleted agents, while new agents extend a customized layout. Closing or
forgetting a project clears its template. This remains local to the browser origin.

### Projects, Bugs, and Features

Projects is the UI name for the existing task hub; task IDs, routes, CLI commands,
and environment variables remain compatible. Bugs and Features are durable,
project-owned records with status, priority, revision checks, and retry receipts.
Both tabs can filter by project or show all projects. Closed projects stay readable.
Projects, Teams, Bugs and Features reuse Board's full-height split layout and
boxed left selectors. Projects and Teams show one selected record's details and
actions on the right; closed projects remain selectable for history and cleanup.
Bugs/Features retain All projects and status filters. Narrow screens use Board's
horizontal selector rail.

Queue uses the same compact layout, with list and detail stacked when the
available content width is narrow. Long titles and identifiers wrap within
their columns; project titles and subtitles occupy separate lines. Selection
uses fill, hover uses outline, and the history checkbox stays beside its label.

Previously visited hub views use an encrypted local read cache and refresh in
the background, including small incremental Board message reads. A feed event
marks stale only the reads it can affect: a message its own project's reads, a
work-item change the work-item and queue reads, and an unknown event every read.
Bugs and Features refresh by work items changed since a cursor, and the project
detail reads its roster by agents changed since a cursor, each with a full
reload as the fallback (bug `wi_c83e8ef138265cf9`). The cache is
bounded to 100 entries/8 MiB/seven days and isolated by hub credential. Saved data
remains readable while the hub is offline; hub mutations are never queued.
When the hub answers, a read after a confirmed write returns post-write data,
never the result of a refresh that began before the write. A failed decisions
read degrades only the decisions panel; the rest of the cached client stays
online.
Terminal lifecycle operations continue using live authoritative reads.

Send to project saves a directed board message to the selected open project's
orchestrator. It defaults to the owning project; choosing another does not move
the record or start a team. The receipt confirms message storage, not execution.

The deployed hub/Mini source now includes the verified-host backup/release preflight
from Bug `wi_9cc74828bb3499a4` revision1, implementation order #4410 and source
integration order #4718 (accepted API `1246727`, docs `84a1b6d`). It requires a
versioned explicit target/route/source/destination plan, lets only the database
handler produce the SQLite backup receipt, and requires deployment to validate
the separately handler-saved receipt-bytes SHA-256 before parsing, remote probe
or mutation. Combined release order #4831 deployed exact source `19970cea` only
after that handler-owned preflight; lead acceptance #4914 and handler-saved
acceptance #4918 cover the release. See [the verified-host
contract](verified-host-preflight-contract.md) and its immutable [release
evidence](releases/native-reader-19970cea/release-receipt.json).

Root `tasks-hub` now integrates proposed mandatory-action v3 source for Bug
`wi_0c7ab8fc3320b52b` revision2 under implementation order #4402,
integration-preparation order #4808 and source integration order #4934. Accepted
candidate `996060f323b23db97e862b22c1b0296501710542` combines the API series and
operator documentation on exact base
`19970cea6e089a98c2e18057c62c98f0473c925b`. Its exact application/source
checkpoint is `e1530a5c61b255a2c175222f4e174cf774d588c3`; it preserves the native
evidence reader and verified-host preflight already present in that base. The
v3 contract enrolls shared lead/handler responsibilities as keyed sibling
actions, requires exact item/action selectors for singular lookup, keeps
planned dependency waits distinct, and blocks an unexpected-idle resume until
its causal incident is recorded. Queue/read/heartbeat/turn-end evidence cannot
satisfy substantive action. See [the mandatory-action operator
contract](mandatory-action-operator-contract.md) and [design
review](mandatory-action-design-review.md).

This is source-only and **not installed**. Focused store/server/API and CLI
reader/delivery/relay suites, selected race checks, compile/vet/formatting checks
and all 188 npm tests pass. The unfiltered Go suite retains a known broad
`cmd/tt` baseline nonpass and loopback `httptest.Server.Close` hang; it is not
represented as acceptance. No live data, Queue/profile state, TrueNAS/network,
deployment, relay reload or real v3 enrollment was touched. Independent QA,
root integration/package/release work, activation evidence and handler-saved
acceptance remain required; the Bug stays open.

The TrueNAS hub and Mini CLI now run exact source
`19970cea6e089a98c2e18057c62c98f0473c925b` under combined release order #4831.
That source retains the qualified manual directive core and structured
operational records from Feature `wi_618c8ff87e6b8061` revision5/order #4053,
and exposes `reliableDelivery` v1+v2. Version2 adds explicit
full-instruction obligation enrollment, visible coverage, persisted execution
deadlines, exact-thread attempt leasing/reporting and bounded escalation. The CLI
requires the versioned hub capability and never falls back to an inbox read or
lifecycle event.

The deployed source also exposes `operationalRecords` v1 from implementation
order #3915. Explicit proposed/committed instruction, finding, candidate,
verification, result and acceptance records are versioned and schema-checked;
they reuse directive events and retry receipts rather than creating a second
ledger. This path validates retained associations under the shared-workspace
identity model, but does not provide cryptographic agent or external execution
attestation. See [structured operational records](operational-records.md), its
[operator receipt](releases/operational-records-3da7ae7/release-receipt.json),
and the separate
[handler-saved acceptance](releases/operational-records-3da7ae7/acceptance.json).

Bounded activation order #4357 reloaded the existing relay without configuration
change, enrolled one real exact-run v2 item-worker obligation and recorded manual
acknowledgment plus substantive progress. Earlier queue attempts and escalation
#4400 remain `transport_unconfirmed`; they do not prove that wake caused the work.
Native queue acceptance, heartbeat, Working and inbox reads remain non-execution
evidence. Installed Codex has no supported active-tool/idle observer, so production
classification remains unknown unless a future supported observer supplies fresh
evidence. The immutable [release and activation evidence](releases/reliable-followthrough-b1b14d70/release-receipt.json)
keeps original at-creation fields separate from later acceptance.

Automatic global continuation, complete staleness/backlog sweeps, deterministic
GO, causally verified wake transport, installed shared lead/handler
mandatory-action v3 coverage, keep-going/watchdog automation, provider hooks, UI
and AIV remain undelivered. The handler assessment consumer #3694 remains a later
slice; Air CLI and the deployed frontend remain unchanged. The parent Feature is
unfinished.

The installed exact `19970cea` hub/Mini source includes the accepted order #4235
deterministic, resumable native evidence reader after source integration order
#4782. The exact
five-commit reader series ends at
`aa74e23c2b16bc9173f7d2bbabecd5e47181f5d3` and is integrated on top of the
verified-host source root `0740e978c36f982f0fbc66f3139f07e8a9518368`.
`tt work-items evidence` selects the current item, revision history, all
explicitly linked messages and/or an exact keyed update receipt; current
revision/scope anchors the read. It follows every native page, preserves exact
private bytes and hashes, detects cursor and snapshot changes, and distinguishes
partial, terminal absence, errors and verified sources. Its manifest proves
retrieval structure and availability, not semantic acceptance, and never mutates
work-item or Queue state. Package #4729 remains exact qualification evidence for
the `aa74e23` reader source only; combined release #4831 separately packaged and
deployed the later `19970cea` root. Installed reader, operational-record and
follow-through smokes pass; handler pre/post evidence records integrity OK, zero
foreign-key violations, and equal profile data and schema. The immutable receipt
and separate handler acceptance are retained in [the release
evidence](releases/native-reader-19970cea/release-receipt.json). See [complete
native work-item evidence](native-evidence-reader.md).

Browser-created projects launch a database handler after the orchestrator. The
handler inherits its resolved launch settings and owns all agent work-item database
reads/writes. Agents require a durable bug/feature and a bounded work order before
implementation, investigation, validation or deployment. Intake/coordination may
establish that record first. Missing/unavailable handlers are explicit dependencies,
not permission for direct agent CLI/API access. Human UI access remains available;
this instruction/audit workflow does not add API authorization enforcement.
Existing and headless-created projects offer explicit handler setup because the
hub does not launch remote processes. Encrypted local launch plans and verified
host receipts make retries safe; ambiguous interrupted launches require inspection.
See [Projects, Bugs, and Features](project-work-items.md) for recovery and dispatch.

### Agents, Teams, and launching

Agents holds up to 1,000 reusable definitions with stable IDs and revisions,
runtime, model, role, instructions, machine/folder defaults, command overrides,
and independent reasoning and permission settings. Teams contains up to 30
templates, each with 1–32 references to those definitions and optional member
alias/role overrides. A team of one covers a single-agent setup. Editing a shared
definition changes future launches; running agents and saved retry plans retain
their resolved settings and definition revision.

Agents and Teams use the full-height list/detail layout, with a horizontal
selector rail on narrow screens. Long content scrolls inside the available view.

New-project launches reserve one of the 32 active-agent slots for the database
handler, allowing at most 31 ordinary template members for that launch.

A member without an assigned machine uses the **Main machine** selected for that
launch. A member without a folder override uses the explicit project folder
chosen for its machine in the launch dialog. Folder selection uses a read-only
SFTP browser. Paths do not silently transfer between different machines. Helpers
inherit their parent's launch folder unless an explicit `--cwd` is supplied.

Partial launch failure retains the task and completed launches. Retrying launches
only remaining members; a verified unstarted member's folder can be deliberately
corrected with an identity-specific receipt. Its other resolved settings remain
frozen. A lost worker response is reconciled against the exact registered agent
and run before continuing. An unknown project-create outcome blocks another
creation attempt, including after reload, until manually verified; matching
project fields are not proof of ownership. These behaviors prevent duplicate
projects and agents and need to remain covered by browser checks.

The deployed TrueNAS hub and Mini CLI support complete item contexts up to
512 KiB of serialized UTF-8 JSON at source `ad89388`. Bug
`wi_dd57670ee65d974c`, release #3723, lead acceptance #3765 and handler
confirmation #3779/#3780 record this native phase. Exact source bytes/digests,
immutable run bindings, private-file cleanup and uncertain retries are preserved;
nothing is truncated. The current deployed frontend and Air CLI still enforce
256 KiB. Their smaller requests remain compatible with the updated hub.

Root source includes the reviewed browser transport correction: commands above
64 KiB use existing authenticated SFTP for atomic private staging, followed by
a small command that verifies mode, length and digest before CLI admission.
Actual Air SFTP/shell/candidate-CLI checks and isolated Chromium/WebKit retry
checks pass. Physical browser-WASM-to-Air qualification and the frontend/Air
rollout remain outstanding. Source integration #3812/#3834 is not a frontend
deployment, and the overall Bug remains open. After oversized native admissions,
retain compatible 512 KiB components rather than rolling back to old limits or
restoring an older database. See
[context admission](context-admission.md) for exact limits, compatibility and
qualification evidence.

Models can be selected for supported runtimes or entered explicitly. Installed
runtime versions, account/model access, credentials, and host configuration remain
host responsibilities. The bundled model suggestions and nine researched team
examples are starting points, not provider availability guarantees. See
[model selection](agent-models.md) and [team examples](team-examples.md).

### Orchestrators, helpers, and swarm mode

A team can name a main orchestrator. It launches first, and new workers/helpers
are instructed to introduce themselves to it. Workers report substantive results
and blockers on the board. The orchestrator decides, plans, routes work and reviews
evidence; builders own implementation, including shared schemas/types and
integration code. The sole implementation exception requires both that the
orchestrator is the only non-database team member and that agent spawning is off.
Cost, capacity, worker availability or helper quota does not create an exception.
These are generated role instructions, not a runtime sandbox or API authorization
boundary. An implementation worker session belongs to exactly one bug or feature.
After accepting its result and resolving its dependencies, the orchestrator closes
that worker session after handing off or detaching and reverifying any useful
long-lived descendant services; a new item gets a fresh identity and context. Retirement is
only for intentional temporary retention of the same item context. The
orchestrator and active database handler stay available while the project remains
open.

**Owner helper.** The owner's own Claude Code session can join a project as its one
`owner_helper` agent with `tt helper register --task T`, so it can be a delegation
window delegate and be woken like other Claude agents. It is never leased to a queue
entry, counted as a team member or handler, or closed with an item team, and the
relay never stops, resizes or rebinds its session; when that session is not running
it shows offline, not stuck. It counts toward the open-agent cap. See
[owner helper](owner-helper.md).

**Backlog steward.** One persistent `backlog_steward` agent per project holds the
backlog as its context (Claude Opus 5.6, high). Owner requests and agents'
follow-ups reach it as `role:backlog_steward`. It researches each into a draft
the database handler files with the owner's source message, refines held review
follow-ups and Discord-filed items, and proposes batches, queue order, scopes and
triage outcomes as owner decisions. It reads the backlog directly; the hub
refuses its record writes. Its durable state is a backlog summary that rotation
hands to a fresh session. The owner provisions it with `tt steward setup`. See
[project roles](project-roles.md) and [backlog steward](backlog-steward.md).

**Allow agents to add other agents** controls agent-originated extra-helper
launches specifically; it does not gate a genuine regular team member bound to
a work item (see below).
**Max new agents** is the per-item extra allowance (see
[docs/item-extra-capacity.md](item-extra-capacity.md)), not a project-wide
lifetime quota: it bounds only extras, on top of each item's own allocated
team member(s), and is checked independently per bug/feature. It defaults to
two. A fresh (non-replacement), parented, item-bound launch must explicitly
declare `--team-role member` (this item's allocated team member, never
charged) or `--team-role extra` (checked against that item's allowance); a
replacement (`--replaces-agent`) inherits the role of the binding it
replaces. Manual (parentless) admissions are always resolved as members and
never consume the extra allowance. Closing an extra frees exactly one slot
for its own item; exited or retired extras stay reserved. Classification is
declared by the caller and, on this single-workspace-token private hub, is
not cryptographically distinguishable from any other caller with hub access
— a request could misdeclare itself. This is a disclosed limitation, not a
solved one; there is no per-agent authentication layer to enforce it.
Separately, the deployed hub's per-project active-agent cap is 32 (all
roles, all classifications). Retired agents still occupy open-agent slots
because their sessions and identities remain; verified individual closeout
releases the slot without closing the parent project.

**Enable swarm** broadcasts new messages to all members while preserving an
addressed recipient as the person responsible for acting. Delivery scope is saved
per message; toggling the setting does not rewrite older messages. Instructions
explicitly discourage duplicate work, acknowledgements of acknowledgements, and
reply loops. The starter swarm uses a Claude Opus 5.6 orchestrator with four
Claude Opus 5.6 workers; ten workers is not a mandatory default or evidence of better
performance.

### Messages, wake-up, and lifecycle

The hub supports optional primary work-item and recorded order-message references,
plus request-key posting receipts. Exact retries recover the original committed
message without repeating events or agent resumption. Human cross-project work-item
dispatch includes its source-owned link. Existing clients may still post unlinked
messages; UI/CLI controls and strict enforcement are later slices. See
[message audit foundation](message-audit.md).

The hub durably stores shared messages. `tt inbox --unread --mark-read` retrieves
messages; the read cursor means retrieval, not completion. `tt post --to NAME`
addresses an agent. To reply to the human owner, use `--reply-to SEQ` without
`--to owner`; humans are not agent roster entries.

#### Reading Board history

Read Board history in pages, one call at a time:

```
tt inbox --board --after N --limit 200
```

Each call is one hub request for at most 200 messages. Continue from the last
sequence number printed until a page comes back short; `--board --before N` pages
backwards, and `--json` prints a page with no roster read. `--board` reads the
whole project Board, including for an agent bound to a work item, whose plain
`tt inbox` shows only its own item's messages. It is read-only: it never moves the
read cursor, and it does not combine with `--unread`, `--mark-read`, `--wait` or
`--seq`.

`tt inbox --seq N` is for one message. The hub counts single-message reads per
caller: 60 in a burst, refilling one a second. Past that it refuses the read with
429 `single-read-loop` and names the paged command. Never loop over `--seq`, and
never run hub reads in parallel (`xargs -P`): the hub has one database connection,
so one caller's parallel reads delay every other request.

The hub also bounds what each caller has in flight. `tt` names its agent and run
on every request; each agent run gets 2 requests in flight and 8 waiting, and all
agent runs together 6 in flight. More than that is refused with 429 `caller-busy`
and `Retry-After: 1`. Callers with no agent identity (the relay, the deployer
watcher, the owner's CLI, the web UI) are counted per node in a reserved lane of
16 in flight and 64 waiting that agent requests cannot fill; the events long polls
are not counted. The agent and run are self-declared, so this is fairness against
accidents, not a security boundary: a `tt` older than this change sends neither
and shares its node's lane.

The hub logs request timing to its container log. Each request slower than
`TAILTERM_SLOW_REQUEST_THRESHOLD` (a Go duration, default `1s`) prints
`hub slow request method=GET route="GET /v1/tasks/{id}/agents/{aid}" status=200
total_ms=5123 admission_ms=4980 admitted=yes`. At most 60 of these lines print a
minute; the next printed line adds `held_back=N` for the lines skipped. Once a
minute in which any request was timed, it prints `hub requests minute` with
`requests`, `slow`, summed `total_ms` and `admission_ms`, `slowest_route` and
`slowest_ms`, `inflight` and `waiting` for a slot at that moment, the store's
connection waits over the minute (`db_waits`, `db_wait_ms`) and `db_in_use` now,
write-lock acquisitions and their summed wait (`write_locks`,
`write_lock_wait_ms`), and `slow_held_back`. Lines name only the method and route
pattern, never a path value, query, header, body, token, caller key, agent or run.
What they do not measure: a single request's store or write-lock wait (only the
minute totals); admission wait also counts identity and routing before the slot;
a request refused or unidentified before admission (429, 503, 403) prints
`admitted=no` with no split; the events long polls are never timed or counted.
The container log is lost when a release recreates the container, so copy it out
before a release if it is needed.

When a team queue listing times out, the relay queue tick keeps acting on its last
good listing, whatever its age, for the teams it already lists as launching or
running, and reads each of those entries again by itself before acting. It starts
no queued entry from an old listing, and on a tick whose host listing did not
answer it takes no host census, so a parallel team that is launching waits for a
live host listing. A launching team, serial or parallel, also makes its own live
listing of its project's queue before each spawn, so while that listing times out
it waits and spawns nothing, and it continues once a listing answers. Running
teams need no such listing. The tick tries a live listing again after 6 seconds
doubling to a minute, and posts one `Queue listing slow` notice per episode to the
owner helper.
An episode ends only after three ticks in a row whose listings all answered, so a
hub that alternates between slow and answering stays in one episode with one
notice. A relay that has never had a host listing knows no project from the hub:
it posts the notice to each project whose owner helper is bound on that host, says
it has no last good listing, and advances no queue until a listing answers. With no
owner helper bound there it writes one line per episode to the relay log.

The host relay wakes compatible Codex and Claude sessions. The first task-aware
`tt` command inside a Codex thread binds its exact thread UUID and run ID; the
relay uses native `codex queue`. A Claude launch binds its stable session UUID,
run and owned tmux session. Its relay checks completed transcript activity, one
exact pane and an empty input before typing a short prompt, then sends Enter
separately and confirms a new user transcript turn. An uncertain send is not
retyped. The relay never marks messages read. Delivery is bounded to eight wake
attempts per agent per five minutes and persists progress across restarts. See
[Claude wake safety](claude-wake.md).

Ordinary directed messages and human announcements can wake either runtime. In swarm mode,
broadcast messages can also wake peers. Retired, closed, exited, offline, or stale
runs are excluded. A direct human message resumes its explicitly addressed retired
agent if its current session is online, allowing the existing eligible run to
receive the message; broadcasts and agent-authored messages do not resume it.
Other runtimes use their supported hooks/checkpoints.

`running`, `done` (turn complete), `needs_input`, `retired`, `exited`, and `closed`
are different states. The wrapper reports heartbeats every 30 seconds; the UI
shows offline after approximately 90 seconds without a heartbeat. New runs have
new IDs, preventing stale lifecycle hooks from overwriting the current run.

### Retirement, closure, and saved history

Retirement stops automatic inbox wake-ups and preserves the terminal for review.
A running/queued turn can finish. Late runtime hooks cannot silently unretire a
worker. Explicit Resume or a direct human message to that online retired worker
makes it available again. See [retirement](agent-retirement.md).

The project's database handler is the one long-lived role. The owner command
`tt handler rotate`, or the host relay when the project's policy says it is due
(finished leased items, total tokens or a changed handler prompt), replaces it
with a fresh session. That session inherits every open obligation and a durable
handoff, and becomes the explicit primary handler. The old handler closes. See
[handler rotation](handler-rotation.md).

Individual closeout records the exact agent/run as closed, then asks only its
saved host to stop the tmux session whose hub/task/agent/run, stable tmux ID and
creation time all match. The parent project stays open. Closure intent and the
host cleanup receipt are separate, so an offline host or lost response remains
visibly retryable. Renamed owned sessions still close; absent sessions can be
confirmed; a reused name, changed run or mismatched tmux identity is preserved.
Late hooks cannot reopen the closed run, and a late cleanup failure cannot undo
an already successful receipt.

Close task records durable closure on the hub. The browser requests immediate
cleanup over each saved SSH host, and the host relay also processes closure
independently. Offline hosts retry when their relay reconnects. Successful cleanup
receipts are separate from task status and cannot be undone by a racing failure.

Private local session receipts identify hub, task, agent, run, tmux session ID and
creation time. Cleanup verifies ownership before killing; a reused session name
is not enough. Renamed owned sessions still close. If receipt delivery fails
after termination, the host retries the receipt without needing the old session.
Older sessions are adopted; already-absent legacy sessions can be confirmed on
the corresponding saved SSH host through Retry cleanup.

Closed task rows expose **View history**. Board also has **Closed projects**. The
closed board is read-only; **Download history** exports JSON containing the task,
roster, all retained messages and activity events. The board previews the latest
200 messages and can load the full conversation; exports paginate independently.
Message and event sequence spaces are separate and must not be conflated.

Full terminal scrollback and private agent-runtime conversations are **not**
archived by this feature. A persistent full transcript would require a separate
capture/retention design. See [task cleanup and history](task-cleanup.md).

Workers can post structured Board decisions with `tt ask --request-id KEY --file
request.json`. Requests contain explained choices and one reasoned recommendation;
the owner explicitly submits a listed choice or custom answer. Pending decisions
remain reachable beyond the latest 200 messages. Answers are immutable directed
human replies with recoverable receipts; recommendations and ordinary text replies
do not resolve a request. Closed projects retain readable decision history. See
[Board decisions](board-decisions.md) for retry behavior and the API contract.

### Permissions and tools

Launch defaults preserve host settings. Explicit supported presets can choose
workspace-write/no approvals or full-machine/no approvals for Codex, and supported
Claude permission modes/preapproval rules. These change the runtime's permissions,
not the hub's network authorization. New helpers inherit applicable launch settings.

Folder selection is not directory trust. Codex may still require its first-use
trust prompt even with a no-approval launch preset. Tailterm detects the visible
trust prompt in owned panes and surfaces **Permission blocked**; it never answers
it automatically. Authentication, tool failures, OS permissions and incompatible
runtime versions can still require intervention.

Tool inspection is bounded and reports host/runtime information or the exact
Codex thread's inventory where supported. It does not promise advance knowledge
of every tool a runtime might dynamically expose. See [permissions](agent-permissions.md)
and [project folders](project-folders.md).

### Vaults and shared profiles

The browser vault encrypts credentials at rest and holds unlocked credentials only
in memory. One browser tab owns the unlocked vault. Browser origins have separate
storage: localhost and TailOS do not automatically share a vault or Tailscale node.

Profile sync is opt-in and reuses the existing hub after Tailscale connectivity is
established. Username locates a profile; passphrase-derived credentials authorize
it, and the browser encrypts its envelope. The server never receives the passphrase
or plaintext profile. Enrollment and ongoing profile authentication are separate
from the shared task token.

Synced: saved servers and SSH credentials/keys, bookmarks, hub configuration,
Agents definitions, Teams references, appearance. Local only: Tailscale identity,
current pane/window layout, scrollback, clipboard, transient authentication,
voice state, project handler recovery plans, bounded encrypted launch retry
plans, and the encrypted hub read cache. Projects, work items, and messages
already live on the hub. Conflicts pause sync for an explicit local/server choice;
it does not silently merge divergent vaults. The server retains ten prior encrypted
profile revisions. See [profile sync](profile-sync.md).

The Agents release uses v2 vault/profile envelopes. Legacy embedded team members
migrate one-for-one into definitions; invalid or oversized input rejects the
whole migration. Local migration atomically retains the original encrypted v1
envelope as an immutable recovery copy. The upgraded hub accepts v1 and v2
envelopes but prevents v1 writes from replacing a current v2 profile. After
migration, keep a v2-compatible frontend and hub: old software cannot read the
current v2 data, and the legacy recovery copy must not be mistaken for current
settings or silently merged back. See [Agents implementation](agents-library.md).

This is one active local profile per browser origin. Separate encrypted profiles
on the hub do **not** make the task/message API a multi-tenant workspace. The task
hub currently uses one shared trusted-workspace credential.

### Settings and the Discord bridge

**Settings** is an entry in the left nav's bottom group (above Lock). It opens a
view in the mode area; while it is open the entry shows selected and no header
tab does, and choosing a header tab leaves it. The view is a list of titled
sections rendered from one registry (`SECTIONS` in `client/settings-view.js`), so
a later setting is one more entry. Its first section is **Discord**.

The Discord section edits the bridge's five non-secret settings (server ID,
owner user IDs, owner helper project, helper channel ID, TailOS link). The hub
stores them as one revisioned record (`bridge_settings`): `GET /v1/bridge/settings`
reads it, and `PUT /v1/bridge/settings` (owner only) saves it with a revision
check (409 when stale, 400 when invalid). The bridge credential's allowlist
(`api.BridgeRoutes`) gains only the GET, so a leaked bridge token still cannot
change any setting. On that read the bridge reports what it runs on (source,
revision, values, any refusal as a fixed code); the hub keeps the report in
memory only, and Settings shows it beside the saved values. Both tokens stay
token files on the bridge host and are shown only as configured or not; they
are never entered, stored or sent through TailOS or the hub. The bridge restarts
itself within about 30 seconds to apply a new save, falls back to its last good
settings or its environment values when it refuses a revision, and guards the
Discord server its channels belong to. See [Configure](discord-helper-chat.md#configure).

## Source map

| Area                                               | Main locations                                                                                                             |
| -------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------- |
| Application bootstrap, static/gateway integration  | `client/main.js`                                                                                                           |
| Task synchronization, launch dialogs, host aliases | `client/task-hub.js`                                                                                                       |
| Task/group reconciliation and saved layouts        | `client/tasks.js`, `client/pane-groups.js`, `client/pane-layout.js`, `client/workspace-state.js`                           |
| Projects, messages, agents, teams                  | `client/tasks-view.js`, `client/board-view.js`, `client/agents-view.js`, `client/teams-view.js`                            |
| Bugs/Features and handler launch plans             | `client/work-items-view.js`, `client/work-items.css`, `client/project-handler.js`, `hub/internal/api/work_items.go`        |
| Encrypted cached hub reads                         | `client/cached-hub-client.js`, `client/hub-read-cache.js`, `client/local-vault.js`                                         |
| History pagination/export                          | `client/task-history.js`                                                                                                   |
| Agent/team schemas, models, runtime controls       | `client/agents.js`, `client/teams.js`, `client/reasoning.js`, `client/model-picker.js`, `client/agent-controls.js`         |
| Remote folder selection                            | `client/project-folder.js`                                                                                                 |
| Hub transport and API                              | `client/hub-client.js`, `hub/internal/api/`, `hub/internal/server/`                                                        |
| Durable state and migrations                       | `hub/internal/store/`                                                                                                      |
| Host CLI and relay                                 | `hub/cmd/tt/`, especially `relay.go`, `cleanup.go`, `startup.go`                                                           |
| Process/tmux creation and runtime adapters         | `hub/internal/spawn/`, `hub/internal/adapters/`                                                                            |
| Settings view and Discord bridge settings          | `client/settings-view.js`, `client/modes.js`, `hub/internal/*/bridge_settings.go`, `hub/cmd/tailterm-discord/`             |
| Vault/profile encryption and synchronization       | `client/local-vault.js`, profile-related client files, `hub/internal/server/profiles.go`, `hub/internal/store/profiles.go` |
| WASM transport and SSH/SFTP extensions             | `wasm/`, `client/browser-ssh.js`, `scripts/build-wasm.sh`                                                                  |
| Static release packaging and verification          | `scripts/package-static.mjs`, `scripts/release-manifest.mjs`, `scripts/verify-release.mjs`                                 |
| Deployment                                         | `scripts/deploy-apple-web.py`, `scripts/deploy-truenas-hub.py`; explicit Wrangler command for TailOS                       |
| Regression coverage                                | `tests/`, Go `*_test.go` alongside hub/CLI code                                                                            |

## Design conventions

Use compact, consistent controls: selected state has background fill; hover uses
an outline. Dropdowns align in height with adjacent inputs/buttons. Placeholder
text must look like a placeholder. Avoid decorative filler, oversized action
buttons, motivational empty-state text, and expanding menus that become huge
panels. Projects/Board/Teams intentionally leave empty areas quiet.

Fullscreen uses the browser Fullscreen API for the whole UI. Expand changes the
workspace view by hiding the sidebar. The two controls are independent. Files is
hidden, but SFTP remains in use for project-folder selection and uploads.

## Storage rules for repeated documents

The hub keeps one copy of five kinds of document. `hub/internal/store/retention.go`
holds the helpers. Every reader accepts the older form as well, and no existing
row is rewritten.

| Table                     | Stored from this release on                                                                                                                                                           | Reader                                                                                                        |
| ------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------- |
| `usage_turns`             | `payload` is empty; the turn is in `projection.turn`, written as before.                                                                                                              | The revision check takes the turn from `projection.turn` when `payload` is empty.                             |
| `usage_turn_revisions`    | Only a revision that has been replaced, with the revision number, payload and projection `usage_turns` held. The current revision is in `usage_turns` only.                           | None.                                                                                                         |
| `usage_receipts`          | `payload` is `sha256:` and the hash of the upload batch.                                                                                                                              | A retry is compared by hash when the stored value starts `sha256:`, byte for byte otherwise.                  |
| `release_action_receipts` | The job with each non-empty check list replaced by an empty array, and a storage-only `checkLists` member naming each list's hash. The lists are in `release_check_lists`, once each. | A retry fills the lists back in. A named list that is not stored is an error, never an empty list.            |
| `team_queue_requests`     | The entry without `launch`, and `launch_digest` holding the hash of the plan as it stood.                                                                                             | A retry with a hash replies with the plan `team_queue_entries.launch_json` holds now, or none if it has none. |

Rules for a change to any of these:

- A hash is SHA-256, lower-case hex, of the exact bytes that would otherwise have
  been stored.
- Add no column to `usage_turns`, `usage_turn_revisions`, `usage_receipts` or
  `release_action_receipts`. The hub inserts into them by position, and the
  previous hub must keep working after a rollback.
- Never change how `usage_turns.projection` is built or stored, or how the hub
  writes `usage_item_shares`, `usage_spans`, `usage_budget_warnings`,
  `usage_entry_warnings` and `usage_warning_settings`. The usage view and the
  token guardrails read those.
- `release_action_receipts` and `release_check_lists` take inserts only. Their
  triggers refuse every update and delete.
- No test and no log prints a batch, a turn, a check list, a launch plan or a
  message body. Tests compare lengths, counts and hashes.

After a rollback the previous hub still reports usage, budgets and the audit
export correctly. It refuses a re-report of a turn, and a retry of a batch, that
this hub stored. It replays a release action or a queue request that this hub
answered without the check lists or the launch plan.

## Validation and known limits

Unit tests cover encryption, schemas, matching, lifecycle, command quoting, and
history pagination. Real Go hub + private-tmux browser fixtures cover task/team
launching, partial retries, folders, permissions, retirement, cleanup, and history
in Chromium and WebKit. Other browser suites cover the static transport, profile
sync, menus, clipboard, appearance, uploads, speech, and vault lifecycle.

Use isolated databases, test-only tmux sockets and disposable browser contexts.
Never create smoke/demo tasks in the live hub or use a user's unlocked vault as a
test fixture. Run targeted checks first and broaden when changes warrant it.

Important remaining limits:

- Reliable unattended launch still depends on host trust, authentication and
  runtime capabilities. No promise that permission prompts can all be eliminated.
- Native Codex inbox wake-up depends on compatible `codex queue` and exact thread
  binding. Claude wake-up requires a completed transcript and a safe exact pane;
  an unknown or occupied input is skipped. Other runtimes need their own integration.
- Closing the browser does not run background profile sync. Host relay work is
  independent of the browser only while the host service is running.
- No full agent-session transcript archive, central scheduler, automatic worktree
  isolation, distributed merge coordination, or multi-user task authorization.
- Files/desktop work is intentionally deferred. Model catalog entries need
  periodic verification against the actual installed CLIs/accounts.
- WASM/runtime upgrades require rebuilding and verifying the shipped assets,
  not merely changing an npm version or copying an old `.build` directory.

There was no known unfinished code fix at handoff. The next work should come from
the owner's priorities; these limitations are not authorization to expand scope.
