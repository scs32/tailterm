# Projects, Bugs, and Features

Projects is the user-facing name for the existing task hub. Existing `tsk_` IDs,
`taskId` fields, task environment variables, history exports and `/v1/tasks`
routes remain compatible. The Bugs and Features tabs store records in the hub,
independently of whether agents are online. Files remains hidden.

Projects, Teams, Bugs and Features use Board's full-height divider, boxed left
selectors and compact controls. Projects and Teams show the selected project or
template on the right, with their existing actions. Bugs/Features list open
projects on the left, All projects and a secondary closed-project list. On narrow
screens the rail scrolls across the top and a labelled project filter remains
available. The rail's + button creates a record for that view.

## Slow and offline connections

Board, Projects, Bugs and Features show previously saved reads immediately while
refreshing from the hub. The saved/offline label describes that local copy.
The cache is encrypted in this browser's vault, isolated by hub and credential,
and excluded from profile sync and portable exports. It retains up to 100 reads
or 8 MiB for at most seven days, evicting older entries. An unvisited view or a
new browser origin may need a connection before it has anything to show.

Bugs and Features read the hub 200 items a page. On a first visit, a tab
revisit or a filter change, the first page's rows show as soon as that page
arrives, and later pages are added below them as they arrive. Meanwhile the status
line says more items are still loading. A search covers the pages read so far
and reports its matches "so far" rather than "no match". The status and project
filters always ask the hub, so they cover every item. A filter or project change
replaces the list with its loading state at once, and the earlier filter's rows
never return. The read in flight finishes on its own filter without showing any
more of its pages, and then the new filter is read. A background refresh
keeps the complete list on screen until its replacement is complete. The read
ends at an empty page, or at a page shorter than an earlier one, so a hub that
pages below 200 still lists every item (bug `wi_782e0ea7627f9fca`; measurements
in [measurements/work-items-fetch-2026-11-01.md](measurements/work-items-fetch-2026-11-01.md)).

Once a list is complete, Bugs and Features refresh by changes, not pages
(bug `wi_c83e8ef138265cf9`). Each list page names the hub's change cursor, and
the view keeps the oldest cursor of its pages. After a complete read, and on
each feed event that can change a row or each cache notice, it asks the hub once
for the items created, updated or sent since that cursor
(`GET /v1/work-items?kind=...&taskId=...&since=CURSOR`, of any status). An item
that still matches the status filter replaces its row or is inserted by its
place in the list; one that no longer matches leaves. Messages, agent lifecycle
events and heartbeats alone change no row and read nothing. The view reloads
every page instead when the hub names no cursor (an older hub) or answers
`reset`, and after its own edits and sends. A failed changes read keeps the
list and cursor until the next notice. Only a changed
item's search history is refetched, so a narrative or message write that does
not change an item's revision can leave its search text stale until the next
full reload. An estimate save changes no list row and is not sent.

The list stays in memory across tab switches (bug `wi_faa1b0c32280253c`).
Leaving Bugs or Features stops only its screen updates: the complete list, its
cursor and its feed subscription stay. While the tab is hidden, a notice that
can change a row brings the list in memory current with a changes read, at
most once per 20 s, without touching the page. Switching between other tabs
does not drop or delay that read, and leaving during a changes read schedules
one. A hidden view does not count as listening when the cached client decides
whether a change was seen, so the next view opened still hears of it. Returning paints that list on
the first frame, with no page reads and no loading text, and then one changes
read covers the time since the last background read. The list is read again
only when the data in memory cannot be brought current: the hub answers
`reset`, the hub client changed (a vault lock and unlock, or a different hub),
the filter or project changed, or the hub names no cursor. A first visit in a
browser session reads the saved pages as before.

Changes are read in pages (`...&since=CURSOR&limit=200`). The hub scans its
change log, then its dispatch log, in order from the cursor and stops before
the row that would add a 201st distinct item. It answers with that point as
the new cursor and `more: true` when rows remain after it, and the view asks
again from there. One item changed many times counts once. A page names the
current state of each item, so an item changed again later can come on a later
page too. The view follows `more` for up to 10 pages (2,000 items) per read,
then continues on the next read without a reset. That is a bound on the size
of one read, not a retention limit: the hub prunes neither log, so any cursor
it issued stays readable however old it is. Only a cursor ahead of the hub
resets. Each page holds at most 200 distinct items and scans the log
rows between its two cursors. A changes read without `limit` (an older
client) is answered as before: every changed item, or `reset` past 200. A
paged answer from an older hub, which ignores `limit` and names no `more`,
is complete as it stands.

A list of more than 500 matching rows keeps only the rows near the viewport in
the page, with blank space holding the height of the rest. Scrolling reaches
every row, the reading position holds through a refresh, and a focused row
control keeps focus while its row stays in the page. A width change measures
the rows again and keeps the first visible one in place. The search box still
filters every row in memory. The browser's own Find sees only the rows in the
page, so use the search box for a long list.

Board refreshes normally fetch only messages newer than the saved conversation.
The project detail on Board and Projects reads the project without its roster
(`GET /v1/tasks/{id}?agents=none`) and the roster from the agents read, which
after its first answer asks only for the agents changed since its cursor and
the ids that left (`GET /v1/tasks/{id}/agents?since=CURSOR`). A reset or an
older hub sends the whole roster again.
Terminal reconciliation, launches and cleanup still require authoritative hub
reads. Changes and dispatches require a confirmed hub response: failures retain
the form draft and are never queued or replayed automatically. Teams already
live in the local vault and can be edited while the hub is unavailable.

This is a data cache, not an offline installation of the app: the page and its
runtime assets must still be available. A browser-origin change also does not
copy terminal layout. To reattach a project, use Board → project → Terminals,
or Projects → More → Open terminals; existing agent sessions are reused.

## Recording and assigning work

Each bug or feature belongs to one project. Both tabs can show all projects or
filter by owning project and status. New items start Open with Normal priority.
Items can be edited and marked In progress, Blocked, Done or Dismissed. Closed
projects and their items remain readable; they cannot be edited or dispatched.

Send to project sends the selected item revision to an existing open project's
orchestrator. The owning project is selected initially. Choosing another project
does not move the record, start a team or change its status. A successful receipt
means the directed board message was saved, not that an agent has read it or
finished the work. Missing or closed orchestrators produce a visible error.

Create and dispatch requests retain an idempotency key across response-loss
retries. Reusing a key with different input conflicts. Edits and dispatches
check the expected record revision so stale forms cannot overwrite newer work.
An agent-authored dispatch is limited to its own project; human UI dispatches
can target another project. Sender and source-message attribution are retained.

## Feature history and reports

Every feature has a reloadable **History & report** reader. It combines the
feature's immutable work-item revisions and explicitly retained messages with
narrative artifacts, links, coverage declarations and full report revisions.
It does not infer relationships from titles or prose. Missing PR or CI history
is shown as not ingested with unknown extent until an attributed declaration is
saved. External locations are references only: the hub neither crawls nor
embeds them.

Narrative writes append immutable versions and advance a sequence independent
of the work-item revision. Artifact corrections and link retractions preserve
the original version. Stored content has a server-computed digest; a submitted
digest remains separately labelled. Capture state, availability, declared
coverage and evidence assessment remain distinct, so successful storage is not
presented as successful execution or independent verification. Passed, failed
and independently verified assessments must cite exact evidence versions and
retain the verifier separately from the declaration author. AIV entries are
opaque evidence references and do not activate or duplicate that service.

List endpoints return metadata in frozen pages of 32 entries by default and at
most 64. Continue with the returned opaque cursor; entries appended after the
first page are excluded from that traversal. Fetch exact artifact and report
versions separately to read their full content. Stored narrative text is UTF-8,
limited to 1 MiB of decoded content per version and never truncated; JSON
escaping uses the larger transport bound. A report or coverage declaration can
carry at most 384 KiB of aggregate reference metadata; the HTTP envelopes cover
the worst-case escaping of both legal content and references. Metadata responses
stop below 3 MiB and return an advancing cursor instead of truncating a record
set. Closed projects retain reader access but reject new narrative writes.

A feature can transition to Done only after a complete structured report has
been stored, read back and pinned by report ID, exact version, server digest and
current scope revision. This check applies to keyed and legacy update routes.
Changing title or description advances the scope revision and makes an older
report stale; status and priority changes do not. Bugs are unaffected. Existing
Done features remain Done and show their retained legacy description together
with an explicit missing-dedicated-report warning until real source material is
deliberately imported. Later report corrections do not rewrite the report pin
that originally completed a feature. The reader shows the latest correction by
default while keeping the completion pin and every exact historical report
version selectable.

The API root is
`/v1/tasks/{task}/work-items/{item}/narrative`. Its overview, timeline,
artifacts, links, coverage, reports and receipts resources use request IDs,
expected-version checks and exact retry receipts. The CLI mirrors them under
`tt work-items narrative`; use `--file PATH` (or `--file -`) for artifact,
link, coverage and report writes. `tt work-items update` accepts
`--report-id`, `--report-version`, `--report-digest` and
`--report-scope-revision` when completing a feature. Agent database workflow
still routes these operations through the project's Database handler.

## Evidence notes and scope changes

Bugs take narrative artifacts and links as features do; coverage declarations
and reports remain feature-only. To record a recurrence, a log reference or any
other evidence on an existing bug or feature, save a note:

```
tt work-items note --request-id KEY --title T --body-file F [--kind recurrence|log|note] WI_ID
```

It stores a narrative artifact (namespace `note`, source ID the request ID,
provenance `agent-note`) and prints the artifact ID and narrative sequence. A
note changes neither the item revision nor the scope revision, so the item's
accepted candidate stays claimable for release. Repeating the command with the
same request ID and content replays the saved artifact.

A title or description change advances the scope revision, and a release claim
refuses a candidate accepted at an earlier scope. So while a release of an
item's accepted candidate can still happen (its latest accepted queue entry
has a latest release job in a non-terminal state, or has no release job yet
while the entry is running or finished) both update routes refuse a title or
description change with 409:

```
accepted candidate awaits release (job rel_X, state S, entry tqe_Y); a title or description change would invalidate it. Record evidence with tt work-items note, or repeat with --scope-change to change scope deliberately
```

With no job yet the text reads `(entry tqe_Y, no release job yet)`. The guard
clears once no release of that candidate can still happen: the entry's latest
job is `released`, `superseded`, `refused` or `rolled_back`, the owner recorded
the entry as integrated by hand, or the entry failed with no job. For a
recorded scope amendment pass `tt work-items update --scope-change` with
`--title` or `--body-file` (API field `scopeChange`). The change then saves as
before and invalidates that release: the candidate must be re-verified and
re-accepted. `--scope-change` without a title or description is refused. Never
append evidence to the description of an accepted or released item.

Status and priority changes are not guarded and keep a pending release. They
advance the item revision but not the scope revision, and the release checks
the scope and that the item is done, so a status away from `done` holds the
release until the item is done again. The Bugs/Features edit form sends only
the fields that changed. When the hub refuses its title or description change,
the form explains that the change would invalidate the pending release and
offers a Deliberate scope change checkbox; ticking it and saving again sends
`scopeChange`.

## Database handler

New projects launch their orchestrator, a visible Database handler, then the
remaining team members. The handler inherits the orchestrator's resolved host,
app, model, folder and permission settings. Supported apps use their normal
command with handler-specific instructions; custom apps retain their explicit
command. It occupies one open-agent slot but does not consume the additional
helper allowance. A new project can therefore launch at most 31 ordinary members
plus its handler, subject to the hub's per-project active-agent capacity.

All agent implementation, investigation, validation and deployment requires a
durable bug/feature ID and a bounded work order. Intake and board/inbox/roster
coordination can establish the record first. Agents send all work-item database
requests, including list/get/create/update/dispatch, to the handler's actual
roster name. An unavailable or missing handler requires authorized setup/resume
or an explicit dependency; agents must not bypass it through CLI, API or database
files. Human UI access remains available. This is an agent instruction and audit
workflow, not new API authorization enforcement.

The handler preserves source context, source-message sequences, stable retry keys,
body files and expected revisions. It reads back committed records before returning
IDs/revisions and work orders with owner, scope, owned files/artifacts, acceptance
checks and dependencies. Assignments and results cite the item and work-order
message. Scope changes go through the handler before additional work. The handler
retains assignment/result links and verification alongside the original owner
text, and confirms completion only after accepted verification and resolved
required dependencies. The handler stays available during ordinary project work
cycles; explicit retirement remains respected. Closing a project
includes the handler in the existing durable session-cleanup process and keeps
the saved records.

The handler also owns backlog readiness, dependencies, priority, occupancy and
assignment preparation. At intake, accepted completion and meaningful state
changes, it performs a readiness pass. When another builder is active and ready
independent work fits available capacity, it proactively supplies a bounded
allocation and complete handoff to the lead for launch review. Otherwise it
reports the actual dependency, file conflict, exhausted capacity or no-ready
condition and the next meaningful checkpoint. It does not invent filler or poll
continuously. Priority helps choose ready work without overriding dependencies,
ownership or capacity, and does not force FIFO.

Before proposing work, the handler verifies current native revisions, full
history and explicit sources, worker/file ownership, ordinary and helper capacity,
and complete admitted context within its size limit. Check the actual launch path:
ordinary/manual additions and helper lifetime allowance are distinct, but
`tt spawn` for an ordinary worker inside an agent session sets `ParentAgentID`
from that invoking agent and consumes the additional-agent lifetime allowance,
even for a fresh item-bound worker. A fresh name, item binding or open slot is
not an exemption. Report a real launch-path limit and use only a separately
authorized supported launch path or an owner-approved allowance change. Never
clear/spoof identity, reuse closed workers or bypass a denial. Never truncate
context or silently substitute another revision, run or order. Duplicate sends and uncertain
allocation responses are reconciled against existing assignments and retry
receipts. Stale or incomplete context requires fresh verification. The handoff
names the item/revision/status, recorded order, owner, scope, files, exclusions,
acceptance checks, dependencies, fresh normal worker/worktree and complete context.
Send is review only. Deliberate selection, bounded order, admission and separate
exact Start remain distinct, preserving item/agent/run/context identity and frozen
partial-launch retries. Independent implementation may proceed concurrently;
only real shared-file integration and dependency conflicts require serialization.

The lead consumes that readiness pass after accepted closeout: finishing one item
does not finish an open project. It deliberately chooses the next authorized
bounded item or reports the actual constraint before yielding. Important handoffs
retain message sequence, exact recipient/run, expected checkpoint and evidence of
read, actual Start and concrete progress. Delivery and retrieval alone do not
prove execution. One follow-up for missed required progress is followed by explicit
escalation if still unresolved. Follow-up depends on current roster state and
exact run: message available running/done workers under their existing order and
verify read/progress; do not call Resume for them. Resume only an intentionally
retained retired same-item worker when authorized, respecting explicit owner
retirement. Exited/offline workers require an actual dependency report and
authorized supported exact-run launch/recovery handling without changing item
identity or retrying unchanged Resume failures. Resolved dependencies must be consumed; workers
report resumed progress within their order. Same-item corrections remain with the
assigned worker, while new items get fresh normal identities and complete context.
Never close unfinished work to create capacity.

These are generated instruction contracts, not an automatic allocator, persisted
scheduler, watchdog or guarantee of model obedience. The browser generates the
handler assignment; the installed host CLI emits shared role briefings for
launches and `tt brief`. Saved retry plans retain their original assignment text,
and changing source or host configuration does not update an already-running
thread. A reviewed rollout must verify actual delivered prompts and explicitly
message active threads as needed. See [the implementation report](handler-allocation.md)
for delivery paths, synthetic evidence and remaining release dependencies.

Each implementation worker is dedicated to one bounded bug or feature. After
the handler's recorded result and lead acceptance resolve its dependencies, the
worker is closed through its exact run and durable cleanup receipt while the
project stays open. A later item receives a fresh identity and context. Retirement
means intentional temporary retention for same-item follow-up, not completed-item
closeout.
Useful long-lived services descended from a worker's tmux session must be handed
off or detached and reverified before closeout; exact cleanup terminates the
remaining descendants.

The browser saves the handler's resolved launch plan and stable agent identity in
its encrypted local vault before SSH launch. Retry uses that identity. Host-side
recovery must verify the exact project, agent and run before reusing a session;
ambiguous interrupted launches require inspection instead of starting another
process. Successful members of a partial team launch retain their sessions.
An edited launch candidate retains the previous settings until SSH confirms its
launch. If an attempt fails, reopening handler setup offers Restore previous
settings. Recovery never discards the previous plan merely because a request was
sent or its response was lost.

Existing projects and projects created through the API without host selections
show Set up database handler. The hub cannot launch SSH processes itself. Missing
model or permission selections use visibly stated host defaults; missing saved
machines must be selected explicitly. Saved handler plans are local recovery data,
excluded from portable profile sync and exports. Moving browsers may therefore
require reviewing the handler's launch settings again.
For an existing handler, the roster's host, runtime and folder take precedence
over the orchestrator's settings when local launch selections are unavailable.

## Ownership and compatibility

The hub owns work-item records, revisions, dispatch receipts and board messages.
The browser owns forms and local launch selections; the handler's conversation is
not the database. Project identity, task-owned pane groups, guest boundaries,
exact runtime threads, retirement and cleanup receipts retain their existing
meaning. Exact terminal arrangements are encrypted local workspace data keyed by
project/agent identity, independent of transient pane IDs; they do not change or
resume native agent processes. Work-item storage is an additive migration; it does not change encrypted
profile contents or create a new multi-user authorization model.

See `tests/project-work-items-browser.mjs` for isolated browser acceptance and
`tests/project-handler-vault-browser.mjs` for encrypted launch-plan persistence.
Narrative storage/API acceptance is in `hub/internal/store/narrative_test.go` and
`hub/internal/server/narrative_test.go`; the safe reader and reload contract is
covered by `tests/narrative-history-browser.mjs`.
