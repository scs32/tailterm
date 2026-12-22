package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scs32/tailterm/hub/internal/api"
)

// The stall watch (docs/stall-watch.md). One sweep on the broker tick opens a
// durable episode and posts one notice when the owner helper has been quiet
// for 20 minutes while it owes the owner something, or when the team of a
// running queue entry has been quiet for 30 minutes. It alerts only: it types
// into no pane, wakes, restarts, closes or resumes no agent beyond the
// ordinary delivery of its one directed notice, and changes no queue or
// work-item state. The sweep writes its notices and stall_watch_episodes;
// stall_watch_progress is written only by the activity report, which also
// posts the one directed notice that tells an agent its own matrix run ended.

func migrateStallWatch(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS stall_watch_progress (
 agent_id TEXT NOT NULL, run_id TEXT NOT NULL, task_id TEXT NOT NULL,
 last_working_at TEXT NOT NULL, matrix_wait INTEGER NOT NULL DEFAULT 0,
 wait_ended_at TEXT NOT NULL DEFAULT '', PRIMARY KEY(agent_id,run_id));
CREATE TABLE IF NOT EXISTS stall_watch_episodes (
 id TEXT PRIMARY KEY, task_id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('helper','team')),
 subject_id TEXT NOT NULL,
 run_id TEXT NOT NULL DEFAULT '',
 item_id TEXT NOT NULL DEFAULT '',
 activity TEXT NOT NULL DEFAULT '',
 quiet_since TEXT NOT NULL, opened_at TEXT NOT NULL,
 closed_at TEXT NOT NULL DEFAULT '', close_reason TEXT NOT NULL DEFAULT '',
 recipient TEXT NOT NULL CHECK(recipient IN ('owner','helper')),
 owner_state TEXT NOT NULL DEFAULT '' CHECK(owner_state IN ('','deferred','pinged')),
 notice_seq INTEGER NOT NULL DEFAULT 0,
 ping_seq INTEGER NOT NULL DEFAULT 0,
 scanned_seq INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX IF NOT EXISTS stall_watch_episodes_open
 ON stall_watch_episodes(task_id,kind,subject_id) WHERE closed_at='';`)
	return err
}

const (
	stallWatchHelperQuiet = 20 * time.Minute
	stallWatchTeamQuiet   = 30 * time.Minute
	// A post older than this cannot stop either watch from opening.
	stallWatchPostWindow = 30 * time.Minute
	// Rows one episode read takes from the messages after its cursor.
	stallWatchScanLimit = 500
	// How long after a hub start an agent that has not heartbeated since is
	// not judged: two broker ticks, so the second sweep does not race the
	// first 30 s heartbeat.
	stallWatchStartHold = 60 * time.Second

	stallKindHelper = "helper"
	stallKindTeam   = "team"

	stallRecipientOwner  = "owner"
	stallRecipientHelper = "helper"

	stallOwnerDeferred = "deferred"
	stallOwnerPinged   = "pinged"

	stallActionHelper     = "helper-quiet"
	stallActionHelperPing = "helper-quiet-ping"
	stallActionTeam       = "team-quiet"
	stallActionTeamPing   = "team-quiet-ping"

	// stallActivityGate marks a team episode about a handler gate: judged
	// by the handler's silence, it ends only when the gate is gone.
	stallActivityGate = "handler-gate"
	// stallActivityHostQueued marks a gate episode opened while its host
	// wait was still queued behind host work, whose notice asked for no
	// record. It ends with stallCloseHostUnqueued once nothing is ahead
	// without the wait moving up (a holder closed, exited or retired with no
	// ending report), so the ordinary gate notice follows.
	stallActivityHostQueued = "host-queued"
	stallCloseHostUnqueued  = "host-queue-ended"
	// stallActivityLeadExited marks a team episode about a running entry
	// whose bound lead run exited or closed with no replacement bound, and
	// stallActivityMembersExited one whose every member exited with no lead
	// bound (wi_8063613a8de55520). No wait explains a missing lead, so only
	// an owner pause keeps either quiet, and only a live lead or member, or
	// the entry no longer running, ends it.
	stallActivityLeadExited    = "lead-exited"
	stallActivityMembersExited = "members-exited"
	stallCloseLeadLive         = "lead-live"
	stallCloseMemberLive       = "member-live"
	stallCloseAccepted         = "accepted"

	stallHelperSubject    = "The owner helper has gone quiet while it owes the owner"
	stallTeamSubject      = "A running team has gone quiet"
	stallTeamOwnerSubject = "A running team has gone quiet and needs the owner"

	stallUnknownCause = "The hub does not know why it stopped. It typed, restarted and resumed nothing."
	stallRecordFirst  = "Before resuming, record why it stopped (the recovery prime directive: cause, incident, prevention)."
	stallNextStep     = "Once that is recorded, the usual next step for this state is: "
	stallNightLine    = " The owner is pinged at 07:00 Pacific if this is still open."
)

// stallWatchBeforeWrite is nil in production. Tests set it to change state
// between the sweep's unlocked read and its write transactions.
var stallWatchBeforeWrite func()

// stallWatchStarts holds when each store's hub process started. Only the hub
// sets it; a store without one holds nothing.
var stallWatchStarts sync.Map // *Store -> time.Time

// StallWatchHubStarted records that the hub process started at at. For
// stallWatchStartHold after it the sweep does not judge an agent the hub has
// not heard from since.
func (s *Store) StallWatchHubStarted(at time.Time) { stallWatchStarts.Store(s, at.UTC()) }

// stallWatchStarted sets the recorded hub start, if any, on each view.
func (s *Store) stallWatchStarted(views map[string]*stallView) {
	at, ok := stallWatchStarts.Load(s)
	if !ok {
		return
	}
	for _, v := range views {
		v.started = at.(time.Time)
	}
}

// StallWatchStep is one notice a sweep posted.
type StallWatchStep struct {
	TaskID     string
	MessageSeq int64
	Action     string
}

var stallWatchPacific = sync.OnceValue(func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.FixedZone("PST", -8*60*60)
	}
	return loc
})

// stallWatchNight reports whether now falls in 22:00 to 07:00 Pacific, when
// no owner ping is sent.
func stallWatchNight(now time.Time) bool {
	hour := now.In(stallWatchPacific()).Hour()
	return hour >= 22 || hour < 7
}

// stallWatchActivityHook runs in the activity report transaction, which
// reaches it only when the report changed something. It keeps two times for a
// run: when it last worked (the report that enters working and the report
// that leaves it) and when its matrix wait last ended (the first report
// without the wait). Any other report changes no row. The report that ends a
// matrix wait, or replaces it with another run's, also posts that run's one
// notice to the reporting agent; for an agentless run only the recipient's
// own report posts it.
func (s *Store) stallWatchActivityHook(ctx context.Context, tx *sql.Tx, task, agent, run, oldState string, activity api.AgentActivity) error {
	observed := ts(activity.ObservedAt)
	waiting := activity.MatrixWait.Valid()
	var had bool
	if err := tx.QueryRowContext(ctx, `SELECT matrix_wait FROM stall_watch_progress WHERE agent_id=? AND run_id=?`, agent, run).Scan(&had); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !waiting {
		if _, err := tx.ExecContext(ctx, `UPDATE stall_watch_progress SET matrix_wait=0,wait_ended_at=? WHERE agent_id=? AND run_id=? AND matrix_wait=1`, observed, agent, run); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `INSERT INTO stall_watch_progress(agent_id,run_id,task_id,last_working_at,matrix_wait) VALUES(?,?,?,'',1)
 ON CONFLICT(agent_id,run_id) DO UPDATE SET matrix_wait=1`, agent, run, task); err != nil {
		return err
	}
	if had {
		if err := s.postMatrixRunEnded(ctx, tx, task, agent, run, activity); err != nil {
			return err
		}
	}
	if activity.State != "working" && oldState != "working" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO stall_watch_progress(agent_id,run_id,task_id,last_working_at,matrix_wait) VALUES(?,?,?,?,?)
 ON CONFLICT(agent_id,run_id) DO UPDATE SET last_working_at=excluded.last_working_at`, agent, run, task, observed, waiting)
	return err
}

// The run-end notice (docs/stall-watch.md, "When a matrix run ends"). The hub
// is told only that a run left the host's matrix lock, so the text says where
// the receipt and the outcome are and never that the run passed.
const (
	matrixRunEndedSubject = "Your matrix run has ended"
	matrixRunEndedAction  = "matrix-run-ended"
	matrixRunEndedRunning = "was no longer in the host's matrix lock at %s: it finished, failed or was killed. " +
		"The hub is told only that it left, never a path or a result. " +
		matrixRunEndedExec +
		"For a matrix or targeted run, read receipt.json (targeted-receipt.json for a targeted run) in the log directory you gave the run; its checks are the outcome. " +
		"If a matrix or targeted run left no receipt it did not finish: read runner.json there for an exit code and host-lock.log for the reason, " +
		"and record why it stopped (the recovery rule in AGENTS.md) before anything else. "
	matrixRunEndedWaiting = "left the waitlist at %s without being seen running: it was withdrawn or killed, or it ran and ended inside one 15-second check. " +
		"It may also have held the host between two relay reports. " +
		"The hub is told only that it left, never a path or a result. " +
		matrixRunEndedExec +
		"For a matrix or targeted run, look for receipt.json (targeted-receipt.json for a targeted run) in the log directory you gave the run; its checks are the outcome. " +
		"With no receipt from a matrix or targeted run, read runner.json there for an exit code and host-lock.log for the reason, " +
		"and record why it stopped (the recovery rule in AGENTS.md) before anything else. "
	// The hub cannot tell a host-lock exec from a matrix run (wi_ac01454ba2e35fe6).
	matrixRunEndedExec = "It may have been a host-lock exec, which the hub cannot tell from a matrix run: " +
		"a host-lock exec writes no receipt; its command's exit status and the host-lock.json you gave it (outcome, acquiredAt, releasedAt) are the outcome. "
	matrixRunEndedClose = "This notice does not authorise another run. It is your wake; you need no watcher and no message to yourself."
	// The report before the one being stored: the newest receipt of the run is
	// the current report, which ReportActivity inserts before its hooks.
	matrixRunEndedPrevious = `SELECT payload FROM agent_activity_receipts WHERE agent_id=? AND run_id=? ORDER BY rowid DESC LIMIT 1 OFFSET 1`
)

// matrixRunReplaced reports whether a report that still carries a wait
// carries another run's: the earlier run left the lock between two checks. A
// waiting run that gets the host is the same run.
func matrixRunReplaced(previous, current *api.MatrixWait) bool {
	switch {
	case previous.Item != "" && current.Item != "" && previous.Item != current.Item:
		return true
	case previous.Role == api.MatrixWaitRunning:
		return current.Role == api.MatrixWaitWaiting || !previous.Since.Equal(current.Since)
	}
	return current.Role == api.MatrixWaitWaiting && !previous.Since.Equal(current.Since)
}

// postMatrixRunEnded posts the run-end notice for the wait in the run's
// previous report, when the current report ends it or carries another run's.
// It is reached once per stored report whose run was in a wait, and a report
// is stored once, so a run gets one notice. An agentless run is the wait of
// every member bound to its item, so only its one recipient's report posts
// the notice, which names it the team's run (wi_ab6db76678163f2b).
func (s *Store) postMatrixRunEnded(ctx context.Context, tx *sql.Tx, task, agent, run string, activity api.AgentActivity) error {
	var ended *api.MatrixWait
	var payload string
	if err := tx.QueryRowContext(ctx, matrixRunEndedPrevious, agent, run).Scan(&payload); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if previous := stallActivity(payload, false); previous != nil && previous.MatrixWait.Valid() {
		ended = previous.MatrixWait
	}
	if activity.MatrixWait.Valid() && (ended == nil || !matrixRunReplaced(ended, activity.MatrixWait)) {
		return nil
	}
	agentless := ended != nil && ended.Agentless && ended.Item != ""
	if agentless {
		id, runID, err := agentlessRunRecipient(ctx, tx, task, ended.Item)
		if err != nil {
			return err
		}
		if id != agent || runID != run {
			return nil
		}
	}
	to, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents WHERE id=? AND run_id=?`, agent, run))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// A retired agent is kept, not woken.
	if to.Status == api.AgentRetired {
		return nil
	}
	project, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE tasks.id=?`, task))
	if err != nil {
		return err
	}
	endedAt := activity.ObservedAt.UTC().Format(time.RFC3339)
	refs := map[string]string{"action": matrixRunEndedAction, "agent": agent, "run": run, "endedAt": endedAt}
	// With no stored wait to read, the notice names the bound item and no
	// start time.
	item, place, body := "", "", matrixRunEndedRunning
	if ended != nil {
		item = ended.Item
		since := ended.Since.UTC().Format(time.RFC3339)
		refs["matrixRole"], refs["matrixSince"] = ended.Role, since
		place = ", on the host since " + since + ","
		if ended.Role == api.MatrixWaitWaiting {
			place, body = ", waiting for the host since "+since+",", matrixRunEndedWaiting
		}
	}
	if item == "" {
		if err := tx.QueryRowContext(ctx, `SELECT item_id FROM agent_work_item_bindings WHERE agent_id=? AND run_id=?`, agent, run).Scan(&item); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	text := "Your verification run"
	if agentless {
		refs["matrixAgentless"] = "true"
		text = "Your team's verification run"
	}
	if item != "" {
		refs["item"] = item
		text += " for " + item
	}
	text += place + " " + fmt.Sprintf(body, endedAt) + matrixRunEndedClose
	return s.postBrokerNotice(ctx, tx, project, to, to.Name, matrixRunEndedSubject, matrixRunEndedSubject, text, refs)
}

// agentlessRunRecipient is the one member told that an agentless run on the
// item ended: the item lead's current run, else the earliest-bound live run
// on the item, else none.
func agentlessRunRecipient(ctx context.Context, tx *sql.Tx, task, item string) (string, string, error) {
	var id, run string
	err := tx.QueryRowContext(ctx, `SELECT a.id,a.run_id FROM item_team_leads l JOIN agents a ON a.id=l.agent_id AND a.run_id=l.run_id
WHERE l.task_id=? AND l.item_id=? AND l.state<>'closed' AND a.status NOT IN (?,?)`, task, item, api.AgentClosed, api.AgentExited).Scan(&id, &run)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT a.id,a.run_id FROM agent_work_item_bindings b JOIN agents a ON a.id=b.agent_id AND a.run_id=b.run_id
WHERE a.task_id=? AND b.item_id=? AND a.status NOT IN (?,?) ORDER BY b.created_at,b.agent_id LIMIT 1`, task, item, api.AgentClosed, api.AgentExited).Scan(&id, &run)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return id, run, err
}

// stallAgent is one watched run: the helper, or a team member.
type stallAgent struct {
	id, name, host, runtime, runID, status string
	lastSeen, lastWorking, bound           time.Time // bound: when this run was bound or registered
	state                                  string    // stored activity state
	activity                               *api.AgentActivity
	decisions                              int   // its unanswered owner decisions
	obligations                            int   // team members: open owner-gated obligations it holds or sent
	contextSeq                             int64 // team members: the binding's context message; the run's messages come after it
	// lifted is when a never-quiet case of this run last ended: the owner
	// answered its decision request, or its matrix wait ended.
	lifted time.Time
}

func (a stallAgent) online(now time.Time) bool {
	return agentOnlineAt(api.Agent{Status: a.status, LastSeenAt: a.lastSeen}, now)
}

// effective is the activity state at now: a stale row of an agent that
// stopped heartbeating is offline, and no row is unknown.
func (a stallAgent) effective(now time.Time) string {
	switch {
	case !a.online(now):
		return "offline"
	case a.state == "":
		return "unknown"
	}
	return a.state
}

// named is the state a notice names: the roster's needs_input when the
// activity says nothing more.
func (a stallAgent) named(now time.Time) string {
	state := a.effective(now)
	if state == "unknown" && a.status == api.AgentNeedsInput {
		return api.AgentNeedsInput
	}
	return state
}

// workedAt is when the run last worked. An offline agent whose stored state
// is still working worked until its last heartbeat.
func (a stallAgent) workedAt(now time.Time) time.Time {
	if a.state == "working" && !a.online(now) && a.lastSeen.After(a.lastWorking) {
		return a.lastSeen
	}
	return a.lastWorking
}

// matrixWaitStart is when a saved matrix wait's bound starts: the earlier of
// its since and the report's observedAt (the row's observed_at, written from
// the same value), so a since saved in the future before ReportActivity's
// clamp cannot outlive the bound.
func matrixWaitStart(a *api.AgentActivity) time.Time {
	start := a.MatrixWait.Since
	if !a.ObservedAt.IsZero() && a.ObservedAt.Before(start) {
		start = a.ObservedAt
	}
	return start
}

// matrixWaitCounts reports whether a run's saved matrix wait is still open
// work at now, by the stall check's rule (team_queue_stall.go): a retired
// run's saved wait never counts, as no relay keeps it current, and the bound
// runs from matrixWaitStart.
func matrixWaitCounts(status string, a *api.AgentActivity, now time.Time) bool {
	return status != api.AgentRetired && a != nil && a.MatrixWait.Valid() && now.Sub(matrixWaitStart(a)) < defaultQueueMatrixWaitBound
}

func (a stallAgent) matrixWait(now time.Time) bool {
	return matrixWaitCounts(a.status, a.activity, now)
}

// liftedAt is when the run's last never-quiet case ended. A reported matrix
// wait that outlived its bound ended at the bound, which runs from
// matrixWaitStart.
func (a stallAgent) liftedAt(now time.Time) time.Time {
	if a.activity != nil && a.activity.MatrixWait.Valid() && !a.matrixWait(now) {
		return latest(a.lifted, matrixWaitStart(a.activity).Add(defaultQueueMatrixWaitBound))
	}
	return a.lifted
}

type stallHelper struct {
	stallAgent
	owed      int
	owedSince time.Time
	oldestSeq int64
}

// stallLifts is when the project's or an entry's planned waits last ended.
// Time spent in a never-quiet case is not quiet time, so each is a floor of
// quiet-since.
type stallLifts struct{ resumed, released time.Time }

type stallTeam struct {
	task          string
	entry, item   string
	admission     time.Time
	waiting, held bool
	gated         *stallGate // the newest gated met wait, if any
	hostSet       time.Time  // when the open host wait was set, if any
	hostReason    string     // the open host wait's saved reason
	// host is the open host wait's place in the host queue, read by
	// loadHostPlaces once the wait is past its first bound.
	host    *hostPlace
	lifts   stallLifts // project resume; hold released or shared-path wait closed
	members []stallAgent
	// accepted is a saved queue acceptance: the entry only awaits its
	// release, and its team may close, so it has no missing lead.
	accepted bool
	// lead is the item's lead run as item_team_leads names it while the
	// entry runs, live or not; nil when no running lead row exists.
	lead *stallLead
	// gone are the runs bound to the item at or after the admission, with no
	// project role, that exited or closed. waits are the entry's open waits.
	gone  []stallGoneRun
	waits []stallOpenWait
}

// stallLead is the lead run item_team_leads names. status and at are the
// agent row's status and last event time, read only when the row still
// carries that run; an agent row on another run, or none, means the lead
// run has ended at an unknown time.
type stallLead struct {
	agent, run, name, status string
	sameRun                  bool
	at                       time.Time
}

// exited reports a lead run that has exited or closed.
func (l *stallLead) exited() bool {
	return l != nil && (!l.sameRun || l.status == api.AgentExited || l.status == api.AgentClosed)
}

// text names the lead and how it ended, as far as the hub knows.
func (l *stallLead) text() string {
	name := l.name
	if name == "" {
		name = l.agent
	}
	if !l.sameRun {
		return fmt.Sprintf("%s (agent %s, run %s), whose run has ended at a time the hub did not record", name, l.agent, l.run)
	}
	at := "at a time the hub did not record"
	if !l.at.IsZero() {
		at = "at " + l.at.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("%s (agent %s, run %s), whose status is %s since its last event %s", name, l.agent, l.run, l.status, at)
}

type stallGoneRun struct {
	name, status string
	bound, at    time.Time
}

type stallOpenWait struct {
	kind, on, state, until, reason string
	setAt                          time.Time
}

// stallLeadSQL is query 3's lead of each running entry, as a JSON object.
const stallLeadSQL = `COALESCE((SELECT json_object('agent',l.agent_id,'run',l.run_id,'name',COALESCE(la.name,''),'status',COALESCE(la.status,''),'agentRun',COALESCE(la.run_id,''),'at',COALESCE(la.last_event_at,''))
  FROM item_team_leads l LEFT JOIN agents la ON la.id=l.agent_id WHERE l.task_id=e.task_id AND l.item_id=e.item_id AND l.state='running'),'')`

// stallGoneSQL is query 3's exited or closed runs bound to each running
// entry's item with no project role; the admission is judged in Go.
const stallGoneSQL = `COALESCE((SELECT json_group_array(json_object('name',xa.name,'status',xa.status,'bound',xb.created_at,'at',COALESCE(xa.last_event_at,'')))
  FROM agent_work_item_bindings xb JOIN agents xa ON xa.id=xb.agent_id AND xa.run_id=xb.run_id
  WHERE xb.item_task_id=e.task_id AND xb.item_id=e.item_id AND xa.role='' AND xa.status IN ('closed','exited')),'')`

// stallWaitsSQL is query 3's open waits of each running entry.
const stallWaitsSQL = `COALESCE((SELECT json_group_array(json_object('kind',w.on_kind,'on',w.on_entry_id,'state',w.state,'until',w.until,'reason',w.reason,'set',w.set_at))
  FROM team_queue_waits w WHERE w.task_id=e.task_id AND w.entry_id=e.id AND w.state IN ('waiting','met','orphaned')),'')`

// stallLeadOf reads stallLeadSQL's object.
func stallLeadOf(raw string) *stallLead {
	var l struct{ Agent, Run, Name, Status, AgentRun, At string }
	if raw == "" || json.Unmarshal([]byte(raw), &l) != nil || l.Agent == "" {
		return nil
	}
	out := &stallLead{agent: l.Agent, run: l.Run, name: l.Name, sameRun: l.AgentRun == l.Run}
	if out.sameRun {
		out.status, out.at = l.Status, parseTS(l.At)
	}
	return out
}

// stallGoneOf reads stallGoneSQL's array, keeping the runs bound at or after
// the admission: an earlier team's runs are not this team's members.
func stallGoneOf(raw string, admission time.Time) []stallGoneRun {
	var runs []struct{ Name, Status, Bound, At string }
	if raw == "" || json.Unmarshal([]byte(raw), &runs) != nil {
		return nil
	}
	var out []stallGoneRun
	for _, r := range runs {
		g := stallGoneRun{name: r.Name, status: r.Status, bound: parseTS(r.Bound), at: parseTS(r.At)}
		if g.bound.IsZero() || g.bound.Before(admission) {
			continue
		}
		out = append(out, g)
	}
	return out
}

// stallWaitsOf reads stallWaitsSQL's array, oldest first.
func stallWaitsOf(raw string) []stallOpenWait {
	var waits []struct{ Kind, On, State, Until, Reason, Set string }
	if raw == "" || json.Unmarshal([]byte(raw), &waits) != nil {
		return nil
	}
	var out []stallOpenWait
	for _, w := range waits {
		out = append(out, stallOpenWait{kind: w.Kind, on: w.On, state: w.State, until: w.Until, reason: w.Reason, setAt: parseTS(w.Set)})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].setAt.Equal(out[j].setAt) {
			return out[i].setAt.Before(out[j].setAt)
		}
		return out[i].on < out[j].on
	})
	return out
}

// leaderless names the team's missing-lead cause and the time it started,
// or is empty: the bound lead run exited or closed and no replacement is
// bound (lead-exited), or no lead is bound and every member bound since the
// admission exited or closed (members-exited). The clock starts at the
// latest of the admission, the project's last resume and the exit, when the
// hub recorded it. No wait, hold or member's work moves it. An entry with a
// saved acceptance awaits only its release, after which the team is closed
// on purpose, so it never has a missing lead.
func (t *stallTeam) leaderless() (string, time.Time) {
	switch {
	case t.accepted:
	case t.lead.exited():
		return stallActivityLeadExited, latest(t.admission, t.lifts.resumed, t.lead.at)
	case t.lead == nil && len(t.members) == 0 && len(t.gone) > 0:
		since := latest(t.admission, t.lifts.resumed)
		for _, g := range t.gone {
			since = latest(since, g.at)
		}
		return stallActivityMembersExited, since
	}
	return "", time.Time{}
}

// waitsText names the entry's open waits for a leaderless notice.
func (t *stallTeam) waitsText() string {
	if len(t.waits) == 0 {
		return "none"
	}
	var out []string
	for _, w := range t.waits {
		on := w.on
		if w.kind == api.TeamQueueWaitOnHost {
			on = "host admission"
		}
		text := fmt.Sprintf("%s wait on %s (%s, until %s, set at %s)", w.kind, on, w.state, w.until, w.setAt.UTC().Format(time.RFC3339))
		if w.reason != "" {
			text += ", reason: " + w.reason
		}
		out = append(out, text)
	}
	return providerNameList(out, 600)
}

// stallGate is a wait only the database handler's resume ends: a gated met
// wait, or a host wait past its bound. at is when the gate opened: the met
// time, or the end of the host bound, which runs from the wait's last move up
// the host queue (movedAt). place is set for a host wait still queued behind
// other host work, and reason is the host wait's saved reason.
type stallGate struct {
	kind, on, item, until string
	at, setAt, movedAt    time.Time
	notice                int64
	place                 *hostPlace
	reason                string
}

// queued reports a host gate with host work still ahead of it.
func (g *stallGate) queued() bool { return g.place != nil && g.place.queued() }

// stallGatedWait reads query 3's gated met wait.
func stallGatedWait(raw string) *stallGate {
	var w struct {
		Kind, On, Item, Until, At string
		Notice                    int64
	}
	if raw == "" || json.Unmarshal([]byte(raw), &w) != nil {
		return nil
	}
	return &stallGate{kind: w.Kind, on: w.On, item: w.Item, until: w.Until, at: parseTS(w.At), notice: w.Notice}
}

// hostDue is when the open host wait's bound ends: a bound after its last
// move up the host queue, or after its set time before its queue is read.
func (t *stallTeam) hostDue() (moved, due time.Time) {
	if t.host != nil {
		return t.host.movedAt, t.host.due
	}
	return t.hostSet, t.hostSet.Add(queueWaitHostBound)
}

// hostPlanned reports an open host wait still inside its bound: a planned
// wait, as the handler may still be checking the host.
func (t *stallTeam) hostPlanned(now time.Time) bool {
	_, due := t.hostDue()
	return !t.hostSet.IsZero() && now.Before(due)
}

// loadHostPlaces reads the host queue of each team whose open host wait is
// past its first bound, so a team with no such wait costs no read. The queue
// is read through q, so the write transaction judges it afresh.
func (v *stallView) loadHostPlaces(ctx context.Context, q queryRower, now time.Time) error {
	for _, t := range v.teams {
		t.host = nil
		if t.hostSet.IsZero() || now.Before(t.hostSet.Add(queueWaitHostBound)) {
			continue
		}
		hq, err := readHostQueue(ctx, q, t.task, t.entry, t.item, ts(t.hostSet))
		if err != nil {
			return err
		}
		place := hq.at(now)
		t.host = &place
	}
	return nil
}

// handlerGate is the gate that holds the team at now, the newest when there
// are two, or nil: none while a planned wait is open.
func (t *stallTeam) handlerGate(now time.Time) *stallGate {
	if t.waiting || t.hostPlanned(now) {
		return nil
	}
	g := t.gated
	if !t.hostSet.IsZero() {
		if moved, due := t.hostDue(); g == nil || due.After(g.at) {
			g = &stallGate{kind: api.TeamQueueWaitOnHost, on: api.TeamQueueWaitHostKey, until: api.TeamQueueWaitHandler, at: due, setAt: t.hostSet, movedAt: moved, place: t.host, reason: t.hostReason}
		}
	}
	return g
}

// text names the gate in a notice: what it waits on and since when.
func (g *stallGate) text() string {
	if g.kind == api.TeamQueueWaitOnHost {
		moved := ""
		if g.movedAt.After(g.setAt) {
			moved = ", last moved up the host queue at " + g.movedAt.UTC().Format(time.RFC3339)
		}
		return fmt.Sprintf("a wait on host admission set at %s%s, past its %d min bound at %s", g.setAt.UTC().Format(time.RFC3339), moved, int(queueWaitHostBound/time.Minute), g.at.UTC().Format(time.RFC3339))
	}
	on := fmt.Sprintf("entry %s (item %s)", g.on, g.item)
	if g.kind == api.TeamQueueWaitOnRelease {
		on = fmt.Sprintf("release job %s (item %s)", g.on, g.item)
	}
	return fmt.Sprintf("a handler-gated wait on %s, condition %s, met at %s (wait notice #%d)", on, g.until, g.at.UTC().Format(time.RFC3339), g.notice)
}

type stallEpisode struct {
	id, kind, subject, runID, recipient, ownerState, activity string
	quietSince, openedAt                                      time.Time
	noticeSeq, scanned                                        int64
}

// stallView is everything the watch reads about one project.
type stallView struct {
	task     string
	active   bool      // open and not paused
	resumed  time.Time // the project's last resume from a pause
	started  time.Time // the hub process start, when the hub recorded one
	helper   *stallHelper
	teams    []*stallTeam
	episodes []stallEpisode
}

func stallActivity(payload string, full bool) *api.AgentActivity {
	if payload == "" || (!full && !strings.Contains(payload, `"matrixWait"`)) {
		return nil
	}
	var a api.AgentActivity
	if json.Unmarshal([]byte(payload), &a) != nil {
		return nil
	}
	return &a
}

// The times below are compared as text, which orders RFC 3339 times to the
// second; that is exact enough for thresholds of minutes.
const stallAnsweredSQL = `(SELECT COALESCE(MAX(d.created_at),'') FROM decision_requests r JOIN messages m ON m.seq=r.message_seq
 JOIN decision_answers d ON d.task_id=r.task_id AND d.request_seq=r.message_seq
 WHERE r.task_id=a.task_id AND m.from_agent=a.id AND m.from_run_id=a.run_id)`

const stallResumedSQL = `(SELECT COALESCE(MAX(c.resumed_at),'') FROM project_pause_cycles c WHERE c.task_id=t.id)`

// stallObligationsSQL counts the open owner-gated obligations a member holds
// or sent: one that needs more than delivery and is answered with a typed
// BLOCK (state blocked), held by the project's owner helper, or a REQUEST
// addressed to the owner (recipient_kind owner, held by no agent). An
// ordinary obligation between members, or to the handler or the steward, is
// not counted, so this is narrower than the queue's idle-entry rule
// (team_queue_stall.go). The open states are listed so the task and state
// index serves it.
const stallObligationsSQL = `(SELECT count(*) FROM obligations o JOIN messages m ON m.seq=o.message_seq LEFT JOIN agents h ON h.id=o.agent_id
 WHERE o.task_id=a.task_id AND o.state IN ('` + api.ObligationQueued + `','` + api.ObligationDelivered + `','` + api.ObligationAcknowledged + `','` + api.ObligationWorking + `','` + api.ObligationBlocked + `')
 AND o.needs<>'` + api.ObligationNeedsDelivery + `' AND (o.agent_id=a.id OR m.from_agent=a.id)
 AND (o.state='` + api.ObligationBlocked + `' OR h.role='` + api.AgentRoleOwnerHelper + `' OR o.recipient_kind='` + api.ObligationRecipientOwner + `'))`

const stallDecisionsSQL = `(SELECT count(*) FROM decision_requests r JOIN messages m ON m.seq=r.message_seq
 LEFT JOIN decision_answers d ON d.task_id=r.task_id AND d.request_seq=r.message_seq
 WHERE r.task_id=a.task_id AND m.from_agent=a.id AND m.from_run_id=a.run_id AND d.message_seq IS NULL)`

// loadStallViews is the watch's three reads, for one project or, with an
// empty task, for all of them. Each result set is read to its end before the
// next query, as the hub's single connection requires.
func loadStallViews(ctx context.Context, q queryRower, task string) (map[string]*stallView, error) {
	views := map[string]*stallView{}
	view := func(id string) *stallView {
		v := views[id]
		if v == nil {
			v = &stallView{task: id}
			views[id] = v
		}
		return v
	}
	// 1. Open episodes, through the partial index.
	rows, err := q.QueryContext(ctx, `SELECT e.id,e.task_id,e.kind,e.subject_id,e.run_id,e.recipient,e.owner_state,e.quiet_since,e.opened_at,e.notice_seq,e.scanned_seq,
 t.status=? AND t.pause_state=?,e.activity FROM stall_watch_episodes e JOIN tasks t ON t.id=e.task_id
 WHERE e.closed_at='' AND (?='' OR e.task_id=?) ORDER BY e.opened_at,e.id`, api.TaskOpen, api.ProjectPauseActive, task, task)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e stallEpisode
		var id, quiet, opened string
		var active bool
		if err := rows.Scan(&e.id, &id, &e.kind, &e.subject, &e.runID, &e.recipient, &e.ownerState, &quiet, &opened, &e.noticeSeq, &e.scanned, &active, &e.activity); err != nil {
			rows.Close()
			return nil, err
		}
		e.quietSince, e.openedAt = parseTS(quiet), parseTS(opened)
		v := view(id)
		v.active = active
		v.episodes = append(v.episodes, e)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// 2. Live helpers of open, active projects, one row per open obligation
	// that is not delivery-only. Who sent it is judged below.
	rows, err = q.QueryContext(ctx, `SELECT a.task_id,a.id,a.name,a.host,a.runtime,a.run_id,a.status,COALESCE(a.last_seen_at,''),
 COALESCE(x.state,''),COALESCE(x.payload,''),COALESCE(p.last_working_at,''),`+stallDecisionsSQL+`,
 COALESCE(p.wait_ended_at,''),`+stallAnsweredSQL+`,`+stallResumedSQL+`,
 COALESCE((SELECT g.created_at FROM owner_helper_registrations g WHERE g.task_id=a.task_id AND g.agent_id=a.id AND g.run_id=a.run_id),''),
 COALESCE(o.message_seq,0),COALESCE(o.created_at,''),COALESCE(m.from_agent,''),COALESCE(m.from_node,'')
 FROM agents a JOIN tasks t ON t.id=a.task_id
 LEFT JOIN agent_activity x ON x.agent_id=a.id AND x.run_id=a.run_id
 LEFT JOIN stall_watch_progress p ON p.agent_id=a.id AND p.run_id=a.run_id
 LEFT JOIN obligations o ON o.agent_id=a.id AND o.task_id=a.task_id AND o.state<>? AND o.needs<>?
 LEFT JOIN messages m ON m.seq=o.message_seq
 WHERE a.role=? AND a.status NOT IN ('closed','exited','retired') AND t.status=? AND t.pause_state=? AND (?='' OR a.task_id=?)
 ORDER BY a.task_id,a.created_at DESC,a.id,o.message_seq`,
		api.ObligationClosed, api.ObligationNeedsDelivery, api.AgentRoleOwnerHelper, api.TaskOpen, api.ProjectPauseActive, task, task)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a stallAgent
		var id, seen, payload, worked, waited, answered, resumed, registered, owedAt, fromAgent, fromNode string
		var seq int64
		if err := rows.Scan(&id, &a.id, &a.name, &a.host, &a.runtime, &a.runID, &a.status, &seen, &a.state, &payload, &worked, &a.decisions, &waited, &answered, &resumed, &registered, &seq, &owedAt, &fromAgent, &fromNode); err != nil {
			rows.Close()
			return nil, err
		}
		v := view(id)
		v.active, v.resumed = true, parseTS(resumed)
		if v.helper == nil {
			a.lifted = latest(parseTS(waited), parseTS(answered))
			a.lastSeen, a.lastWorking, a.bound, a.activity = parseTS(seen), parseTS(worked), parseTS(registered), stallActivity(payload, true)
			v.helper = &stallHelper{stallAgent: a}
		}
		h := v.helper
		// Owed to the owner: a directed message or typed request from a
		// person. Hub notices and teammates' requests do not count.
		if h.id != a.id || seq == 0 || fromAgent != "" || fromNode == api.BrokerNode {
			continue
		}
		h.owed++
		if at := parseTS(owedAt); h.owedSince.IsZero() || at.Before(h.owedSince) {
			h.owedSince, h.oldestSeq = at, seq
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// 3. Running entries of open, active projects with the live runs bound to
	// their items. Membership by admission is judged below. An open wait is
	// planned unless only the handler's resume ends it: a gated met wait (the
	// newest is read) or a host wait, whose set time is read. Each row also
	// carries the entry's lead, its exited or closed runs and its open waits,
	// so a team whose lead is gone costs no further read.
	rows, err = q.QueryContext(ctx, `SELECT e.task_id,e.id,e.item_id,e.created_at,e.admitted_at,
 EXISTS(SELECT 1 FROM team_queue_waits w WHERE w.task_id=e.task_id AND w.entry_id=e.id AND w.state IN ('waiting','met','orphaned') AND w.on_kind<>'host' AND NOT (w.state='met' AND w.resume='handler')),
 COALESCE((SELECT json_object('kind',w.on_kind,'on',w.on_entry_id,'item',w.on_item_id,'until',w.until,'at',w.met_at,'notice',w.notice_seq) FROM team_queue_waits w
  WHERE w.task_id=e.task_id AND w.entry_id=e.id AND w.state='met' AND w.resume='handler' ORDER BY w.met_at DESC,w.on_entry_id LIMIT 1),''),
 COALESCE((SELECT w.set_at FROM team_queue_waits w WHERE w.task_id=e.task_id AND w.entry_id=e.id AND w.state='waiting' AND w.on_kind='host'),''),
 COALESCE((SELECT w.reason FROM team_queue_waits w WHERE w.task_id=e.task_id AND w.entry_id=e.id AND w.state='waiting' AND w.on_kind='host'),''),
 EXISTS(SELECT 1 FROM team_queue_budget_holds h WHERE h.task_id=e.task_id AND h.entry_id=e.id AND h.state='held'),
 COALESCE(a.id,''),COALESCE(a.name,''),COALESCE(a.run_id,''),COALESCE(a.status,''),COALESCE(a.last_seen_at,''),COALESCE(b.created_at,''),COALESCE(b.context_through_message_seq,0),
 COALESCE(x.state,''),COALESCE(x.payload,''),COALESCE(p.last_working_at,''),CASE WHEN a.id IS NULL THEN 0 ELSE `+stallDecisionsSQL+` END,
 CASE WHEN a.id IS NULL THEN 0 ELSE `+stallObligationsSQL+` END,COALESCE(p.wait_ended_at,''),CASE WHEN a.id IS NULL THEN '' ELSE `+stallAnsweredSQL+` END,`+stallResumedSQL+`,
 (SELECT COALESCE(MAX(h.resolved_at),'') FROM team_queue_budget_holds h WHERE h.task_id=e.task_id AND h.entry_id=e.id AND h.state<>'held'),
 (SELECT COALESCE(MAX(w.closed_at),'') FROM team_queue_waits w WHERE w.task_id=e.task_id AND w.entry_id=e.id AND w.state NOT IN ('waiting','met','orphaned')),
 `+stallLeadSQL+`,`+stallGoneSQL+`,`+stallWaitsSQL+`,e.acceptance_json<>''
 FROM team_queue_entries e JOIN tasks t ON t.id=e.task_id
 LEFT JOIN agent_work_item_bindings b ON b.item_task_id=e.task_id AND b.item_id=e.item_id
 LEFT JOIN agents a ON a.id=b.agent_id AND a.run_id=b.run_id AND a.role='' AND a.status NOT IN ('closed','exited','retired')
 LEFT JOIN agent_activity x ON x.agent_id=a.id AND x.run_id=a.run_id
 LEFT JOIN stall_watch_progress p ON p.agent_id=a.id AND p.run_id=a.run_id
 WHERE e.state='running' AND e.released_at='' AND t.status=? AND t.pause_state=? AND (?='' OR e.task_id=?)
 ORDER BY e.task_id,e.position,e.id,a.name,a.id`, api.TaskOpen, api.ProjectPauseActive, task, task)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a stallAgent
		var id, entry, item, created, admitted, gate, hostSet, hostReason, seen, bound, payload, worked, waited, answered, resumed, released, cleared, lead, gone, waits string
		var waiting, held, accepted bool
		if err := rows.Scan(&id, &entry, &item, &created, &admitted, &waiting, &gate, &hostSet, &hostReason, &held, &a.id, &a.name, &a.runID, &a.status, &seen, &bound, &a.contextSeq, &a.state, &payload, &worked, &a.decisions,
			&a.obligations, &waited, &answered, &resumed, &released, &cleared, &lead, &gone, &waits, &accepted); err != nil {
			rows.Close()
			return nil, err
		}
		v := view(id)
		v.active, v.resumed = true, parseTS(resumed)
		var team *stallTeam
		if n := len(v.teams); n > 0 && v.teams[n-1].entry == entry {
			team = v.teams[n-1]
		} else {
			team = &stallTeam{task: id, entry: entry, item: item, admission: parseTS(admitted), waiting: waiting, held: held, gated: stallGatedWait(gate), hostSet: parseTS(hostSet), hostReason: hostReason,
				lifts: stallLifts{resumed: v.resumed, released: latest(parseTS(released), parseTS(cleared))}}
			if team.admission.IsZero() {
				team.admission = parseTS(created)
			}
			team.accepted, team.lead, team.gone, team.waits = accepted, stallLeadOf(lead), stallGoneOf(gone, team.admission), stallWaitsOf(waits)
			v.teams = append(v.teams, team)
		}
		// A run bound before this admission belongs to an earlier team.
		a.bound = parseTS(bound)
		if a.id == "" || a.bound.IsZero() || a.bound.Before(team.admission) {
			continue
		}
		a.lastSeen, a.lastWorking, a.activity = parseTS(seen), parseTS(worked), stallActivity(payload, false)
		a.lifted = latest(parseTS(waited), parseTS(answered))
		team.members = append(team.members, a)
	}
	return views, rows.Close()
}

type stallRun struct{ agent, run string }

type stallPost struct {
	seq int64
	stallRun
}

// stallWatchRecentPosts reads the project's messages newest first and stops
// at the first one older than since. It returns each exact run's newest post
// and the number of rows read.
func stallWatchRecentPosts(ctx context.Context, q queryRower, task string, since time.Time) (map[stallRun]time.Time, int, error) {
	rows, err := q.QueryContext(ctx, `SELECT from_agent,COALESCE(from_run_id,''),created_at FROM messages WHERE task_id=? ORDER BY seq DESC`, task)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	posts := map[stallRun]time.Time{}
	read := 0
	for rows.Next() {
		var r stallRun
		var created string
		if err := rows.Scan(&r.agent, &r.run, &created); err != nil {
			return nil, read, err
		}
		read++
		at := parseTS(created)
		if at.Before(since) {
			break
		}
		if r.agent != "" && at.After(posts[r]) {
			posts[r] = at
		}
	}
	if err := rows.Err(); err != nil {
		return nil, read, err
	}
	return posts, read, rows.Close()
}

// stallWatchEpisodePosts reads at most stallWatchScanLimit messages after a
// cursor, oldest first, and returns the agent posts among them, the last
// message number read and the number of rows read.
func stallWatchEpisodePosts(ctx context.Context, q queryRower, task string, after int64) ([]stallPost, int64, int, error) {
	rows, err := q.QueryContext(ctx, `SELECT seq,from_agent,COALESCE(from_run_id,'') FROM messages WHERE task_id=? AND seq>? ORDER BY seq LIMIT ?`, task, after, stallWatchScanLimit)
	if err != nil {
		return nil, 0, 0, err
	}
	defer rows.Close()
	var posts []stallPost
	var last int64
	read := 0
	for rows.Next() {
		var p stallPost
		if err := rows.Scan(&p.seq, &p.agent, &p.run); err != nil {
			return nil, last, read, err
		}
		read++
		last = p.seq
		if p.agent != "" {
			posts = append(posts, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, last, read, err
	}
	return posts, last, read, rows.Close()
}

// stallReads holds one project's two bounded message reads, each made at
// most once per decision and only when a subject needs it.
type stallReads struct {
	ctx  context.Context
	q    queryRower
	task string
	now  time.Time
	from int64 // the smallest cursor among the project's open episodes

	recent     map[stallRun]time.Time
	recentDone bool
	later      []stallPost
	laterLast  int64
	laterRead  int
	laterDone  bool
}

func (r *stallReads) recentPost(run stallRun) (time.Time, error) {
	if !r.recentDone {
		posts, _, err := stallWatchRecentPosts(r.ctx, r.q, r.task, r.now.Add(-stallWatchPostWindow))
		if err != nil {
			return time.Time{}, err
		}
		r.recent, r.recentDone = posts, true
	}
	return r.recent[run], nil
}

// postedAfter reports whether one of runs posted after seq, among the
// messages read from the project's cursor.
func (r *stallReads) postedAfter(seq int64, runs map[stallRun]bool) (bool, error) {
	if !r.laterDone {
		posts, last, read, err := stallWatchEpisodePosts(r.ctx, r.q, r.task, r.from)
		if err != nil {
			return false, err
		}
		r.later, r.laterLast, r.laterRead, r.laterDone = posts, last, read, true
	}
	for _, p := range r.later {
		if p.seq > seq && runs[p.stallRun] {
			return true, nil
		}
	}
	return false, nil
}

// plannedWaitEnded is when the team's last planned wait ended: the latest
// close of an owner-gated obligation a member held or sent, or, for one still
// open whose BLOCK was lifted, its last progress time, which the resume sets.
// Owner-gated means held by the owner helper, addressed to the owner, or
// answered with a typed BLOCK from its holder. Only messages after after are
// read: a member's obligations all come after its binding's context. It is
// read only for a team that is otherwise quiet; each result set is read to its
// end before the next query.
func (r *stallReads) plannedWaitEnded(agents []string, after int64) (time.Time, error) {
	if len(agents) == 0 {
		return time.Time{}, nil
	}
	in := strings.TrimSuffix(strings.Repeat("?,", len(agents)), ",")
	args := []any{r.task, after, api.ObligationNeedsDelivery}
	for range 2 {
		for _, a := range agents {
			args = append(args, a)
		}
	}
	rows, err := r.q.QueryContext(r.ctx, `SELECT o.message_seq,o.agent_id,o.state,o.closed_at,o.last_progress_at,COALESCE(h.role,''),o.recipient_kind
 FROM messages m JOIN obligations o ON o.message_seq=m.seq LEFT JOIN agents h ON h.id=o.agent_id
 WHERE m.task_id=? AND m.seq>? AND o.needs<>? AND (o.agent_id IN (`+in+`) OR m.from_agent IN (`+in+`))`, args...)
	if err != nil {
		return time.Time{}, err
	}
	type held struct {
		seq   int64
		agent string
	}
	type candidate struct {
		held
		state, closed, progress, role, recipient string
	}
	var found []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.seq, &c.agent, &c.state, &c.closed, &c.progress, &c.role, &c.recipient); err != nil {
			rows.Close()
			return time.Time{}, err
		}
		found = append(found, c)
	}
	if err := rows.Close(); err != nil || len(found) == 0 {
		return time.Time{}, err
	}
	// The BLOCK answers in the same range, as the broker finds them.
	rows, err = r.q.QueryContext(r.ctx, `SELECT reply_to,from_agent FROM messages WHERE task_id=? AND seq>? AND reply_to>0 AND envelope<>''
 AND CASE WHEN json_valid(envelope) THEN json_extract(envelope,'$.kind') END=?`, r.task, after, api.EnvelopeKindBlock)
	if err != nil {
		return time.Time{}, err
	}
	blocked := map[held]bool{}
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.seq, &h.agent); err != nil {
			rows.Close()
			return time.Time{}, err
		}
		blocked[h] = true
	}
	if err := rows.Close(); err != nil {
		return time.Time{}, err
	}
	var ended time.Time
	for _, c := range found {
		toOwner := c.role == api.AgentRoleOwnerHelper || c.recipient == api.ObligationRecipientOwner
		switch {
		case !toOwner && !blocked[c.held]:
			// never owner-gated
		case c.state == api.ObligationClosed:
			ended = latest(ended, parseTS(c.closed))
		case c.state != api.ObligationBlocked && !toOwner:
			ended = latest(ended, parseTS(c.progress))
		}
	}
	return ended, nil
}

// stallNotice is one notice the write phase posts for an episode.
type stallNotice struct {
	action, subject, text string
	toHelper              bool
	refs                  map[string]string
}

type stallOpen struct {
	id, kind, subject, runID, item, activity string
	quietSince                               time.Time
	recipient, ownerState                    string
	notice                                   stallNotice
}

type stallPing struct {
	episode string
	notice  stallNotice
}

type stallClose struct{ episode, reason string }

// stallPlan is what one project's decision calls for.
type stallPlan struct {
	closes  []stallClose
	opens   []stallOpen
	pings   []stallPing
	advance map[string]int64 // episode cursors to move forward
}

func (p stallPlan) empty() bool {
	return len(p.closes) == 0 && len(p.opens) == 0 && len(p.pings) == 0 && len(p.advance) == 0
}

func latest(times ...time.Time) time.Time {
	var out time.Time
	for _, t := range times {
		if t.After(out) {
			out = t
		}
	}
	return out
}

// unheard reports whether the hub started less than the hold ago and has not
// heard from the agent since. Such an agent is offline only as far as the hub
// knows, so it is not judged.
func (v *stallView) unheard(a stallAgent, now time.Time) bool {
	return !v.started.IsZero() && !now.Before(v.started) && now.Sub(v.started) < stallWatchStartHold && a.lastSeen.Before(v.started)
}

// helperNeverQuiet names the case that keeps the helper from being quiet, or
// is empty: it works, waits for the matrix host, or waits for the owner's
// answer to its own decision request.
func (v *stallView) helperNeverQuiet(now time.Time) string {
	h := v.helper
	switch {
	case h.effective(now) == "working":
		return "working"
	case h.matrixWait(now):
		return "matrix-wait"
	case h.decisions > 0:
		return "owner-decision"
	}
	return ""
}

// helperQuiet is the helper definition: it owes the owner, no never-quiet
// case holds, and neither a post, a working report, a newer owed item, the
// registration of its current run nor the end of a never-quiet case falls
// inside the threshold.
func (v *stallView) helperQuiet(now time.Time, reads *stallReads) (time.Time, bool, error) {
	h := v.helper
	if h == nil || h.owed == 0 || v.helperNeverQuiet(now) != "" {
		return time.Time{}, false, nil
	}
	since := latest(h.owedSince, h.workedAt(now), h.bound, h.liftedAt(now), v.resumed)
	if now.Sub(since) < stallWatchHelperQuiet {
		return since, false, nil
	}
	posted, err := reads.recentPost(stallRun{h.id, h.runID})
	if err != nil {
		return since, false, err
	}
	since = latest(since, posted)
	return since, now.Sub(since) >= stallWatchHelperQuiet, nil
}

// teamNeverQuiet names the planned wait or the progress that keeps a team
// from being quiet, or is empty.
// A team held by a handler gate is judged by the handler's silence, so its
// members' decisions, work, matrix waits and obligations do not keep it from
// being quiet.
func (t *stallTeam) neverQuiet(now time.Time) string {
	switch {
	case t.waiting || t.hostPlanned(now):
		return "shared-path-wait"
	case t.held:
		return "held"
	case t.handlerGate(now) != nil:
		return ""
	}
	for _, m := range t.members {
		if m.decisions > 0 {
			return "owner-decision"
		}
	}
	for _, m := range t.members {
		if m.effective(now) == "working" {
			return "working"
		}
	}
	for _, m := range t.members {
		if m.matrixWait(now) {
			return "matrix-wait"
		}
	}
	for _, m := range t.members {
		if m.obligations > 0 {
			return "planned-wait"
		}
	}
	return ""
}

func (t *stallTeam) runs() map[stallRun]bool {
	runs := map[stallRun]bool{}
	for _, m := range t.members {
		runs[stallRun{m.id, m.runID}] = true
	}
	return runs
}

// decide computes the project's whole decision from the view. The unlocked
// read uses it to nominate a project and the write transaction uses it again
// on a fresh view, so nothing is posted on a stale read.
func (v *stallView) decide(ctx context.Context, q queryRower, now time.Time) (stallPlan, error) {
	plan := stallPlan{advance: map[string]int64{}}
	if err := v.loadHostPlaces(ctx, q, now); err != nil {
		return plan, err
	}
	reads := &stallReads{ctx: ctx, q: q, task: v.task, now: now}
	for i, e := range v.episodes {
		if i == 0 || e.scanned < reads.from {
			reads.from = e.scanned
		}
	}
	night := stallWatchNight(now)
	open := map[string]stallEpisode{} // episodes that still hold, by kind and subject
	teams := map[string]*stallTeam{}
	for _, t := range v.teams {
		teams[t.entry] = t
	}
	for _, e := range v.episodes {
		reason, err := v.ended(e, teams[e.subject], now, reads)
		if err != nil {
			return plan, err
		}
		if reason != "" {
			plan.closes = append(plan.closes, stallClose{e.id, reason})
			continue
		}
		open[e.kind+":"+e.subject] = e
	}
	// Closing is decided first, so an episode that ended in the night, or
	// whose subject is now in a never-quiet case, never pings.
	helperSince, helperQuiet, err := v.helperQuiet(now, reads)
	if err != nil {
		return plan, err
	}
	// An unheard helper is neither opened nor pinged; closing above is not held.
	helperUnheard := v.helper != nil && v.unheard(v.helper.stallAgent, now)
	if h := v.helper; h != nil && !helperUnheard {
		e, isOpen := open[stallKindHelper+":"+h.id]
		switch {
		case isOpen && e.ownerState == stallOwnerDeferred && !night:
			plan.pings = append(plan.pings, stallPing{e.id, v.helperNotice(e.id, e.quietSince, now, false, e.noticeSeq)})
		case !isOpen && helperQuiet:
			id := api.NewID("swe")
			o := stallOpen{id: id, kind: stallKindHelper, subject: h.id, runID: h.runID, activity: h.named(now), quietSince: helperSince,
				recipient: stallRecipientOwner, ownerState: stallOwnerPinged, notice: v.helperNotice(id, helperSince, now, night, 0)}
			if night {
				o.ownerState = stallOwnerDeferred
			}
			plan.opens = append(plan.opens, o)
		}
	}
	// Who hears a team episode, decided when it opens: the helper when one is
	// live, online, not itself quiet and not crashed, stuck or blocked by its
	// provider; otherwise the owner.
	helperState := "not registered"
	if h := v.helper; h != nil {
		switch {
		case !h.online(now):
			helperState = "offline"
		case helperQuiet:
			helperState = "quiet too"
		case stallHelperDown[h.effective(now)] != "":
			helperState = stallHelperDown[h.effective(now)]
		default:
			helperState = ""
		}
	}
	for _, t := range v.teams {
		// After a hub start no team is opened or pinged while the helper or
		// one of its members is unheard.
		held := helperUnheard
		for _, m := range t.members {
			held = held || v.unheard(m, now)
		}
		if held {
			continue
		}
		e, isOpen := open[stallKindTeam+":"+t.entry]
		if isOpen {
			if e.ownerState == stallOwnerDeferred && !night {
				// The recipient was chosen when the episode opened.
				why := helperState
				if why == "" {
					why = "available again, but was not when this episode opened"
				}
				plan.pings = append(plan.pings, stallPing{e.id, t.notice(e.id, e.quietSince, now, why, false, true, e.noticeSeq)})
			}
			continue
		}
		route := func(o stallOpen, since time.Time) stallOpen {
			switch {
			case helperState == "":
				o.notice = t.notice(o.id, since, now, "", false, false, 0)
			case night:
				o.recipient, o.ownerState = stallRecipientOwner, stallOwnerDeferred
				o.notice = t.notice(o.id, since, now, helperState, true, true, 0)
			default:
				o.recipient, o.ownerState = stallRecipientOwner, stallOwnerPinged
				o.notice = t.notice(o.id, since, now, helperState, false, true, 0)
			}
			return o
		}
		// A missing lead is judged before every never-quiet case: no wait,
		// hold or member's work explains it (wi_8063613a8de55520).
		if cause, since := t.leaderless(); cause != "" {
			if now.Sub(since) < stallWatchTeamQuiet {
				continue
			}
			o := stallOpen{id: api.NewID("swe"), kind: stallKindTeam, subject: t.entry, item: t.item, activity: cause, quietSince: since, recipient: stallRecipientHelper}
			if t.lead != nil {
				o.runID = t.lead.run
			}
			plan.opens = append(plan.opens, route(o, since))
			continue
		}
		// A team with no member, of which none exited, is left to the
		// queue's nothing-running stall.
		if len(t.members) == 0 || t.neverQuiet(now) != "" {
			continue
		}
		if gate := t.handlerGate(now); gate != nil {
			// Judged by the handler's silence: the gate's opening starts the
			// quiet time, and nothing a member does moves it.
			since := latest(t.admission, t.lifts.resumed, t.lifts.released, gate.at)
			if now.Sub(since) < stallWatchTeamQuiet {
				continue
			}
			activity := stallActivityGate
			if gate.queued() {
				activity = stallActivityHostQueued
			}
			o := stallOpen{id: api.NewID("swe"), kind: stallKindTeam, subject: t.entry, item: t.item, activity: activity, quietSince: since, recipient: stallRecipientHelper}
			plan.opens = append(plan.opens, route(o, since))
			continue
		}
		// The end of a planned wait starts the quiet time afresh.
		since := latest(t.admission, t.lifts.resumed, t.lifts.released)
		for _, m := range t.members {
			since = latest(since, m.workedAt(now), m.bound, m.liftedAt(now))
		}
		if now.Sub(since) < stallWatchTeamQuiet {
			continue
		}
		agents := make([]string, 0, len(t.members))
		after := t.members[0].contextSeq
		for _, m := range t.members {
			posted, err := reads.recentPost(stallRun{m.id, m.runID})
			if err != nil {
				return plan, err
			}
			since = latest(since, posted)
			agents = append(agents, m.id)
			after = min(after, m.contextSeq)
		}
		if now.Sub(since) < stallWatchTeamQuiet {
			continue
		}
		ended, err := reads.plannedWaitEnded(agents, after)
		if err != nil {
			return plan, err
		}
		if since = latest(since, ended); now.Sub(since) < stallWatchTeamQuiet {
			continue
		}
		o := stallOpen{id: api.NewID("swe"), kind: stallKindTeam, subject: t.entry, item: t.item, quietSince: since, recipient: stallRecipientHelper}
		plan.opens = append(plan.opens, route(o, since))
	}
	// An episode read that filled its limit without an ending post moves the
	// cursors, so the next sweep continues from there.
	if reads.laterDone && reads.laterRead >= stallWatchScanLimit {
		for _, e := range open {
			if e.scanned < reads.laterLast {
				plan.advance[e.id] = reads.laterLast
			}
		}
	}
	return plan, nil
}

// ended names why an open episode no longer holds, or is empty. An ending
// post is looked for last, in the messages after the episode's own cursor.
func (v *stallView) ended(e stallEpisode, team *stallTeam, now time.Time, reads *stallReads) (string, error) {
	if !v.active {
		return "paused", nil
	}
	if e.kind == stallKindHelper {
		h := v.helper
		switch {
		case h == nil || h.id != e.subject:
			return "helper-gone", nil
		case h.runID != e.runID:
			return "run-replaced", nil
		case h.owed == 0:
			return "nothing-owed", nil
		case h.workedAt(now).After(e.openedAt):
			return "working", nil
		}
		if reason := v.helperNeverQuiet(now); reason != "" {
			return reason, nil
		}
		posted, err := reads.postedAfter(e.scanned, map[stallRun]bool{{h.id, h.runID}: true})
		if err != nil || !posted {
			return "", err
		}
		return "posted", nil
	}
	if team == nil {
		return "entry-not-running", nil
	}
	// A missing-lead episode ends only when a lead or member is live again,
	// its cause changed or the entry's acceptance was saved; any other
	// episode gives way to a missing lead, which opens its own episode in
	// the same sweep.
	cause, _ := team.leaderless()
	if e.activity == stallActivityLeadExited || e.activity == stallActivityMembersExited {
		switch {
		case team.accepted:
			return stallCloseAccepted, nil
		case cause == e.activity:
			return "", nil
		case cause != "":
			return cause, nil
		case team.lead != nil:
			return stallCloseLeadLive, nil
		}
		return stallCloseMemberLive, nil
	}
	if cause != "" {
		return cause, nil
	}
	if reason := team.neverQuiet(now); reason != "" {
		return reason, nil
	}
	// A gate episode ends only when its gate is gone; an ordinary one ends
	// when a gate takes over, which opens its own episode.
	gate := team.handlerGate(now)
	if e.activity == stallActivityGate || e.activity == stallActivityHostQueued {
		switch {
		case gate == nil:
			return "gate-cleared", nil
		case e.activity == stallActivityHostQueued && !gate.queued():
			// Its notice said host work was ahead; that is no longer so.
			return stallCloseHostUnqueued, nil
		}
		return "", nil
	}
	if gate != nil {
		return stallActivityGate, nil
	}
	if len(team.members) == 0 {
		return "no-members", nil
	}
	for _, m := range team.members {
		if m.workedAt(now).After(e.openedAt) {
			return "working", nil
		}
	}
	posted, err := reads.postedAfter(e.scanned, team.runs())
	if err != nil || !posted {
		return "", err
	}
	return "posted", nil
}

func stallDuration(d time.Duration) string {
	minutes := int(d / time.Minute)
	if minutes < 60 {
		return fmt.Sprintf("%d min", minutes)
	}
	return fmt.Sprintf("%d h %d min", minutes/60, minutes%60)
}

// stallHelperDown names a helper that heartbeats but cannot act on a notice.
var stallHelperDown = map[string]string{
	"crashed": "crashed", "stuck": "stuck", "provider_blocked": "blocked by its provider",
}

// stallHelperNextStep is the usual step for a helper state. It is offered
// only after the record of why the helper stopped, never as the cause.
func stallHelperNextStep(state, runtime, class, host string) string {
	switch state {
	case "idle", "finished_silent":
		return "look at the helper's session; if its last turn ended normally, prompt it"
	case "stuck", "hung_tool", "looping":
		return "look at what the session is waiting on before interrupting it"
	case "crashed":
		return "check the session's last output; a restart needs `tt helper register` afterwards"
	case "provider_blocked":
		return providerBlockRecovery(runtime, class, host)
	case "runtime_prompt":
		return "read the prompt showing in the helper's terminal"
	case "offline":
		return "check the relay on the host with `tt doctor` and whether the session is still open"
	}
	return "open the helper's session and see what it shows"
}

// stallHelperText is the helper notice: what was observed, that the cause is
// not established, the record owed before resuming, then one suggestion.
func stallHelperText(name, host, state, status string, quietSince, now time.Time, owed int, oldestSeq int64, nextStep string) string {
	return fmt.Sprintf("%s on %s has been quiet for %s: no post and no working report since %s. Its activity state is %s (roster status %s). It owes the owner %d open item(s); the oldest is message #%d. %s %s %s%s.",
		name, host, stallDuration(now.Sub(quietSince)), quietSince.UTC().Format(time.RFC3339), state, status, owed, oldestSeq, stallUnknownCause, stallRecordFirst, stallNextStep, nextStep)
}

func stallNoticeRefs(kind, episode string, owner, night bool) map[string]string {
	refs := map[string]string{"stallWatch": kind, "episode": episode}
	if owner {
		refs["recipientKind"], refs["escalation"] = "owner", "owner"
		// At night the notice is a channel line: the bridge mirrors a
		// lead-level escalation without a mention.
		if night {
			refs["escalation"] = "lead"
		}
	}
	return refs
}

// helperNotice builds the helper watch's notice. deferredFrom is the night
// line's message number when this is the 07:00 ping.
func (v *stallView) helperNotice(episode string, since, now time.Time, night bool, deferredFrom int64) stallNotice {
	h := v.helper
	state := h.named(now)
	class := ""
	if h.activity != nil && h.activity.Provider != nil {
		class = h.activity.Provider.Class
	}
	text := stallHelperText(h.name, h.host, state, h.status, since, now, h.owed, h.oldestSeq, stallHelperNextStep(state, h.runtime, class, h.host))
	n := stallNotice{action: stallActionHelper, subject: stallHelperSubject, refs: stallNoticeRefs(stallKindHelper, episode, true, night)}
	n.refs["agent"], n.refs["run"], n.refs["activity"] = h.id, h.runID, state
	switch {
	case deferredFrom > 0:
		n.action = stallActionHelperPing
		text = fmt.Sprintf("Still open since the night line #%d. %s", deferredFrom, text)
	case night:
		text += stallNightLine
	}
	n.text = text
	return n
}

// notice builds a team watch notice. helperState says why the owner hears it
// instead of the helper; it is empty for the directed helper notice.
func (t *stallTeam) notice(episode string, since, now time.Time, helperState string, night, owner bool, deferredFrom int64) stallNotice {
	var members []string
	for _, m := range t.members {
		members = append(members, fmt.Sprintf("%s (%s)", m.name, m.named(now)))
	}
	sort.Strings(members)
	text := fmt.Sprintf("The team of queue entry %s (item %s) has been quiet for %s: no post, no working report and no matrix wait from its %d member(s) since %s. Members: %s.",
		t.entry, t.item, stallDuration(now.Sub(since)), len(t.members), since.UTC().Format(time.RFC3339), providerNameList(members, 600))
	cause, _ := t.leaderless()
	var gate *stallGate
	if cause == "" {
		gate = t.handlerGate(now)
	}
	switch {
	case cause != "":
		// A missing lead: its own cause, whatever the waits say.
		live := "No member of the team is live."
		if len(members) > 0 {
			live = fmt.Sprintf("Live members: %s.", providerNameList(members, 600))
		}
		if cause == stallActivityLeadExited {
			text = fmt.Sprintf("The lead of queue entry %s (item %s) is gone and no replacement lead is bound: %s. The entry has had no live lead for %s, since %s. %s",
				t.entry, t.item, t.lead.text(), stallDuration(now.Sub(since)), since.UTC().Format(time.RFC3339), live)
		} else {
			var gone []string
			for _, g := range t.gone {
				gone = append(gone, fmt.Sprintf("%s (%s)", g.name, g.status))
			}
			sort.Strings(gone)
			text = fmt.Sprintf("Every member of the team of queue entry %s (item %s) has exited or closed and no lead is bound: %s. The entry has had no live member for %s, since %s.",
				t.entry, t.item, providerNameList(gone, 600), stallDuration(now.Sub(since)), since.UTC().Format(time.RFC3339))
		}
		text += fmt.Sprintf(" Open waits: %s. A wait does not explain a missing lead, so this is sent whatever the waits say.", t.waitsText())
	case gate != nil && gate.queued():
		// A host wait queued behind other host work: its reason is saved and
		// the queue ahead is known, so the notice names them and asks for no
		// record of why the team stopped.
		p := gate.place
		text = fmt.Sprintf("The team of queue entry %s (item %s) waits for host admission at position %d of the host queue, behind host work that has not moved since %s. Ahead: %s. Paused for: %s. "+
			"Its %d min bound, which starts again each time the queue moves, passed at %s. Members: %s.",
			t.entry, t.item, p.position, p.movedAt.UTC().Format(time.RFC3339), p.aheadText(), gate.reason, int(queueWaitHostBound/time.Minute), gate.at.UTC().Format(time.RFC3339), providerNameList(members, 600))
	case gate != nil:
		// The gate's words come before the next step, so they name no action.
		text = fmt.Sprintf("The team of queue entry %s (item %s) has been held for %s by a gate only the database handler can lift, and the handler has not cleared it since %s. Gate: %s. "+
			"Member posts and work do not count while the gate is open. Members: %s.",
			t.entry, t.item, stallDuration(now.Sub(since)), since.UTC().Format(time.RFC3339), gate.text(), providerNameList(members, 600))
	}
	if helperState != "" {
		text += fmt.Sprintf(" The owner helper is %s, so this goes to the owner.", helperState)
	}
	switch {
	case cause != "":
		text += fmt.Sprintf(" %s %s %sread the lead's last messages and its session's last output, then decide with the database handler whether to bind a replacement lead or to fail the entry (tt team queue fail --task %s --entry %s --reason TEXT).",
			stallUnknownCause, stallRecordFirst, stallNextStep, t.task, t.entry)
	case gate != nil && gate.queued():
		text += " This is a planned wait with a saved reason and host work ahead of it, so no incident record is asked for. " +
			"If the run ahead should have ended by now, look at it on its host; the database handler admits this team once nothing is ahead."
	case gate != nil:
		text += fmt.Sprintf(" %s %s %sask the database handler to run the gate's checks, then send the waiting lead its resume and clear the wait with tt team queue wait clear --task %s --entry %s --on %s, or clear it.",
			stallUnknownCause, stallRecordFirst, stallNextStep, t.task, t.entry, gate.on)
	default:
		text += fmt.Sprintf(" %s %s %sread the team's last messages and look at its lead's session, then decide whether to prompt the lead.", stallUnknownCause, stallRecordFirst, stallNextStep)
	}
	n := stallNotice{action: stallActionTeam, subject: stallTeamSubject, toHelper: !owner, refs: stallNoticeRefs(stallKindTeam, episode, owner, night)}
	n.refs["entry"], n.refs["item"] = t.entry, t.item
	if cause != "" {
		n.refs["cause"] = cause
		if t.lead != nil {
			n.refs["lead"], n.refs["leadRun"] = t.lead.agent, t.lead.run
		}
	}
	if gate != nil {
		n.refs["gate"], n.refs["gateOn"] = gate.kind, gate.on
		if gate.notice > 0 {
			n.refs["gateNotice"] = fmt.Sprint(gate.notice)
		}
		if gate.queued() {
			n.refs["hostQueued"], n.refs["hostPosition"] = "true", fmt.Sprint(gate.place.position)
		}
	}
	if owner {
		n.subject = stallTeamOwnerSubject
	}
	switch {
	case deferredFrom > 0:
		n.action = stallActionTeamPing
		text = fmt.Sprintf("Still open since the night line #%d. %s", deferredFrom, text)
	case night:
		text += stallNightLine
	}
	n.text = text
	return n
}

// StallWatchSweep opens, pings and closes the stall watch's episodes for
// every open, active project and returns one step per notice it posted. With
// nothing quiet and no open episode it makes three reads and no write, plus
// three for each running team whose host wait is past its first bound. It
// decides from the given now and reads only durable rows.
func (s *Store) StallWatchSweep(ctx context.Context, now time.Time) ([]StallWatchStep, error) {
	views, err := loadStallViews(ctx, s.db, "")
	if err != nil {
		return nil, fmt.Errorf("stall watch sweep: %w", err)
	}
	s.stallWatchStarted(views)
	var tasks []string
	for id := range views {
		tasks = append(tasks, id)
	}
	sort.Strings(tasks)
	var firstErr error
	note := func(task string, err error) {
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("stall watch sweep %s: %w", task, err)
		}
	}
	// The unlocked read only nominates projects.
	var nominated []string
	for _, task := range tasks {
		plan, err := views[task].decide(ctx, s.db, now)
		note(task, err)
		if err == nil && !plan.empty() {
			nominated = append(nominated, task)
		}
	}
	if stallWatchBeforeWrite != nil {
		stallWatchBeforeWrite()
	}
	var steps []StallWatchStep
	for _, task := range nominated {
		posted, err := s.stallWatchWrite(ctx, task, now)
		steps = append(steps, posted...)
		note(task, err)
	}
	return steps, firstErr
}

// stallWatchWrite decides one nominated project again inside the write
// transaction and applies what that decision calls for: an episode row and
// its notice commit together.
func (s *Store) stallWatchWrite(ctx context.Context, task string, now time.Time) ([]StallWatchStep, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	views, err := loadStallViews(ctx, tx, task)
	if err != nil {
		return nil, err
	}
	s.stallWatchStarted(views)
	v := views[task]
	if v == nil {
		return nil, nil
	}
	plan, err := v.decide(ctx, tx, now)
	if err != nil || plan.empty() {
		return nil, err
	}
	for _, c := range plan.closes {
		if _, err := tx.ExecContext(ctx, `UPDATE stall_watch_episodes SET closed_at=?,close_reason=? WHERE id=? AND closed_at=''`, ts(now), c.reason, c.episode); err != nil {
			return nil, err
		}
	}
	for id, seq := range plan.advance {
		if _, err := tx.ExecContext(ctx, `UPDATE stall_watch_episodes SET scanned_seq=? WHERE id=? AND scanned_seq<?`, seq, id, seq); err != nil {
			return nil, err
		}
	}
	var steps []StallWatchStep
	if len(plan.opens)+len(plan.pings) > 0 {
		project, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE tasks.id=?`, task))
		if err != nil {
			return nil, err
		}
		post := func(n stallNotice) (int64, error) {
			var to api.Agent
			name := ""
			if n.toHelper {
				if to, err = scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents WHERE id=?`, v.helper.id)); err != nil {
					return 0, err
				}
				name = to.Name
			}
			if err := s.postBrokerNotice(ctx, tx, project, to, name, n.subject, n.subject, n.text, n.refs); err != nil {
				return 0, err
			}
			var seq int64
			if err := tx.QueryRowContext(ctx, `SELECT max(seq) FROM messages WHERE task_id=?`, task).Scan(&seq); err != nil {
				return 0, err
			}
			steps = append(steps, StallWatchStep{TaskID: task, MessageSeq: seq, Action: n.action})
			return seq, nil
		}
		for _, p := range plan.pings {
			seq, err := post(p.notice)
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE stall_watch_episodes SET owner_state=?,ping_seq=? WHERE id=?`, stallOwnerPinged, seq, p.episode); err != nil {
				return nil, err
			}
		}
		for _, o := range plan.opens {
			seq, err := post(o.notice)
			if err != nil {
				return nil, err
			}
			// The partial unique index refuses a second open episode for the
			// subject, which rolls its notice back too.
			if _, err := tx.ExecContext(ctx, `INSERT INTO stall_watch_episodes(id,task_id,kind,subject_id,run_id,item_id,activity,quiet_since,opened_at,recipient,owner_state,notice_seq,scanned_seq) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				o.id, task, o.kind, o.subject, o.runID, o.item, o.activity, ts(o.quietSince), ts(now), o.recipient, o.ownerState, seq, seq); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if len(steps) > 0 {
		s.notify(task)
	}
	return steps, nil
}
