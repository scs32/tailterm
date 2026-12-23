package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/scs32/tailterm/hub/internal/api"
)

// waitFixture is an isolated project with two queued entries: pred owns the
// shared path first and waiting is sequenced behind it. The clock is the
// test's: s.now and every sweep read f.clock.
type waitFixture struct {
	s             *Store
	ctx           context.Context
	by            api.Caller
	task          api.Task
	items         []api.WorkItem
	orders        []api.Message
	handler       api.Agent
	pred, waiting api.TeamQueueEntry
	lead, member  api.Agent
	clock         time.Time
	// on is the predecessor key the helpers read and clear: pred's entry
	// unless a test waits on a release job or on host admission.
	on string
}

const (
	waitAccepted = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	waitReleased = "cccccccccccccccccccccccccccccccccccccccc"
	waitPath     = "hub/cmd/tt/tool_ledger_test.go"
)

func newWaitFixture(t *testing.T) *waitFixture {
	t.Helper()
	s, task, items, orders := sharedCheckoutFixture(t, 2)
	f := &waitFixture{s: s, ctx: context.Background(), by: api.Caller{Node: "fixture", User: "owner"}, task: task, items: items, orders: orders, clock: time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)}
	s.now = func() time.Time { return f.clock }
	agents, err := s.ListAgents(f.ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agents {
		if a.Name == "database" {
			f.handler = a
		}
	}
	// Agents are judged live at the test's clock.
	f.exec(t, `UPDATE agents SET last_seen_at=? WHERE task_id=?`, ts(f.clock), task.ID)
	// The project has two live handlers and no explicit primary, so the
	// primary is the oldest by created_at, compared as text. ts trims
	// trailing zeros: created in the same millisecond, "….994Z" sorts after
	// "….994296Z" and aux-handler got the notices. Make database the oldest
	// by a whole day, and check it is the handler the hub tells.
	f.exec(t, `UPDATE agents SET created_at=? WHERE id=?`, ts(f.clock.Add(-24*time.Hour)), f.handler.ID)
	if told, err := queueWaitHandler(f.ctx, s.db, task); err != nil || told.ID == "" || told.ID != f.handler.ID {
		t.Fatalf("the fixture's handler is not the primary handler: %q, %v", told.Name, err)
	}
	f.pred = addCheckoutEntry(t, s, task, items[0], orders[0], "/worktrees/pred", waitPath)
	f.waiting = addCheckoutEntry(t, s, task, items[1], orders[1], "/worktrees/waiting", "hub/internal/redact")
	f.on = f.pred.ID
	return f
}

func (f *waitFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.s.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// team gives the waiting item a live lead and a second member, both done
// with their turns, as a team that waits is.
func (f *waitFixture) team(t *testing.T) {
	t.Helper()
	add := func(name string) api.Agent {
		ref := api.MessageReference{TaskID: f.task.ID, Seq: f.orders[1].Seq}
		a, err := f.s.AddAgent(f.ctx, f.task.ID, api.AddAgentRequest{Name: name, AgentID: api.NewID("agt"), Host: "mini", Session: name,
			WorkItem: &api.AgentWorkItemRequest{ItemTaskID: f.task.ID, ItemID: f.items[1].ID, ItemRevision: f.items[1].Revision, WorkOrderMessage: ref, ContextBundle: syntheticPreparedContext(t, f.items[1], ref, syntheticHistory(f.items[1], f.orders[1]))}}, f.by)
		if err != nil {
			t.Fatalf("admit %s: %v", name, err)
		}
		f.exec(t, `UPDATE agents SET status='done',last_seen_at=? WHERE id=?`, ts(f.clock), a.ID)
		return a
	}
	f.lead, f.member = add("waiting-lead"), add("waiting-builder")
	f.exec(t, `INSERT INTO item_team_leads(task_id,item_id,agent_id,run_id,revision,state) VALUES(?,?,?,?,1,'running')`, f.task.ID, f.items[1].ID, f.lead.ID, f.lead.RunID)
}

func (f *waitFixture) helper(t *testing.T) api.Agent {
	t.Helper()
	a, err := f.s.AddAgent(f.ctx, f.task.ID, api.AddAgentRequest{Name: "owner-helper", AgentID: api.NewID("agt"), Host: "mini", Session: "owner-helper"}, f.by)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE agents SET role=?,status='running' WHERE id=?`, api.AgentRoleOwnerHelper, a.ID)
	return a
}

func (f *waitFixture) setRequest(until string, paths ...string) api.TeamQueueRequest {
	if len(paths) == 0 {
		paths = []string{waitPath}
	}
	return api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID, WaitPaths: paths, WaitUntil: until}
}

// setPause is a pathless wait: a reason in place of paths.
func (f *waitFixture) setPause(until, reason string) api.TeamQueueRequest {
	return api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID, WaitUntil: until, WaitReason: reason}
}

func (f *waitFixture) set(t *testing.T, until string) api.TeamQueueEntry {
	t.Helper()
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setRequest(until))
	if err != nil {
		t.Fatalf("wait set: %v", err)
	}
	return q
}

func (f *waitFixture) clear(t *testing.T) api.TeamQueueEntry {
	t.Helper()
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.waiting.ID, WaitOnEntryID: f.on, WaitReason: "sequencing changed"})
	if err != nil {
		t.Fatalf("wait clear: %v", err)
	}
	return q
}

// sweep runs one wait sweep at the fixture clock and returns its actions.
func (f *waitFixture) sweep(t *testing.T) []string {
	t.Helper()
	steps, err := f.s.QueueWaitSweep(f.ctx, f.clock)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	var out []string
	for _, step := range steps {
		if step.TaskID != f.task.ID || step.EntryID != f.waiting.ID || step.OnEntryID != f.on || step.MessageSeq == 0 {
			t.Fatalf("step %+v", step)
		}
		out = append(out, step.Action)
	}
	return out
}

func (f *waitFixture) state(t *testing.T) string {
	t.Helper()
	var state string
	if err := f.s.db.QueryRow(`SELECT state FROM team_queue_waits WHERE task_id=? AND entry_id=? AND on_entry_id=?`, f.task.ID, f.waiting.ID, f.on).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

// notices returns the hub's wait notices with this subject, sent to the agent.
func (f *waitFixture) notices(t *testing.T, to api.Agent, subject string) []api.Message {
	t.Helper()
	msgs, err := f.s.ListMessages(f.ctx, f.task.ID, 0, "", 500)
	if err != nil {
		t.Fatal(err)
	}
	var out []api.Message
	for _, m := range msgs {
		if m.Envelope != nil && m.Envelope.Subject == subject && m.To == to.ID && m.From.Node == api.BrokerNode {
			out = append(out, m)
		}
	}
	return out
}

func (f *waitFixture) messageCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM messages WHERE task_id=?`, f.task.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *waitFixture) waitingEntry(t *testing.T) api.TeamQueueEntry {
	t.Helper()
	list, err := f.s.ListTeamQueue(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list.Entries {
		if e.ID == f.waiting.ID {
			return e
		}
	}
	t.Fatal("waiting entry is not listed")
	return api.TeamQueueEntry{}
}

// reopen closes the store and opens the same file, as a hub restart does.
func (f *waitFixture) reopen(t *testing.T) {
	t.Helper()
	var seq int
	var name, path string
	if err := f.s.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.now = func() time.Time { return f.clock }
	f.s = s
}

// meet makes the predecessor meet a condition, as the rows the accept
// transaction, the done save and the release finish leave behind.
func (f *waitFixture) meet(t *testing.T, until string) {
	t.Helper()
	switch until {
	case api.TeamQueueWaitAccepted:
		f.exec(t, `UPDATE team_queue_entries SET acceptance_json=? WHERE id=?`, `{"commit":"`+waitAccepted+`"}`, f.pred.ID)
	case api.TeamQueueWaitDone:
		f.exec(t, `UPDATE work_items SET status='done' WHERE task_id=? AND id=?`, f.task.ID, f.items[0].ID)
	case api.TeamQueueWaitReleased:
		f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'released',1,?)`, f.task.ID, api.NewID("rel"), f.pred.ID, `{"commit":"`+waitAccepted+`","integratedCommit":"`+waitReleased+`"}`)
	}
}

// a1: the owner or a live database handler records one wait, shown under the
// waiting entry; the entry row and its revision are untouched.
func TestQueueWaitSetByOwnerAndHandler(t *testing.T) {
	f := newWaitFixture(t)
	q := f.set(t, api.TeamQueueWaitAccepted)
	if len(q.Waits) != 1 || q.Revision != f.waiting.Revision || q.ID != f.waiting.ID {
		t.Fatalf("set result %+v", q)
	}
	w := q.Waits[0]
	if w.OnItemID != f.items[0].ID || w.OnEntryID != f.pred.ID || len(w.Paths) != 1 || w.Paths[0] != waitPath || w.Until != api.TeamQueueWaitAccepted || w.State != api.TeamQueueWaitWaiting {
		t.Fatalf("wait %+v", w)
	}
	listed := f.waitingEntry(t)
	if len(listed.Waits) != 1 || listed.Waits[0].State != api.TeamQueueWaitWaiting || listed.Revision != f.waiting.Revision {
		t.Fatalf("listed %+v", listed)
	}
	var by string
	if err := f.s.db.QueryRow(`SELECT set_by FROM team_queue_waits WHERE entry_id=?`, f.waiting.ID).Scan(&by); err != nil || by != "owner" {
		t.Fatalf("set by %q %v", by, err)
	}
	f.clear(t)

	req := f.setRequest(api.TeamQueueWaitReleased)
	req.HandlerAgentID, req.HandlerRunID = f.handler.ID, f.handler.RunID
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req)
	if err != nil || len(q.Waits) != 1 || q.Waits[0].Until != api.TeamQueueWaitReleased {
		t.Fatalf("handler set %+v %v", q, err)
	}
	if err := f.s.db.QueryRow(`SELECT set_by FROM team_queue_waits WHERE entry_id=?`, f.waiting.ID).Scan(&by); err != nil || by != f.handler.ID {
		t.Fatalf("set by %q %v", by, err)
	}
	// A lost response is replayed by its request ID.
	again, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req)
	if err != nil || len(again.Waits) != 1 {
		t.Fatalf("replay %+v %v", again, err)
	}
	var rows int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows %d %v", rows, err)
	}
}

// a1: each refusal names its reason, and none stores a wait.
func TestQueueWaitSetRefusals(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	other, err := f.s.CreateTask(f.ctx, api.CreateTaskRequest{Name: "Another project"}, f.by)
	if err != nil {
		t.Fatal(err)
	}
	foreignItem, err := f.s.CreateWorkItem(f.ctx, other.ID, api.CreateWorkItemRequest{Kind: "feature", Title: "Elsewhere", Priority: "normal", RequestID: api.NewID("req")}, f.by)
	if err != nil {
		t.Fatal(err)
	}
	foreign := "tqe_" + strings.Repeat("f", 16)
	f.exec(t, `INSERT INTO team_queue_entries(id,task_id,item_id,item_revision,order_seq,template,position,state,revision,host,cwd,created_at,updated_at) VALUES(?,?,?,1,1,'planned',1,'queued',1,'mini','/x',?,?)`, foreign, other.ID, foreignItem.ID, ts(f.clock), ts(f.clock))
	for name, c := range map[string]struct {
		edit func(*api.TeamQueueRequest)
		kind error
		text string
	}{
		"an item lead":                   {func(r *api.TeamQueueRequest) { r.LeadAgentID, r.LeadRunID = f.lead.ID, f.lead.RunID }, api.ErrConflict, "only the owner or a database handler may set or clear a shared-path wait"},
		"a handler run that is not live": {func(r *api.TeamQueueRequest) { r.HandlerAgentID, r.HandlerRunID = f.handler.ID, "run_stale" }, api.ErrConflict, "only the owner or a database handler"},
		"an ordinary agent as handler":   {func(r *api.TeamQueueRequest) { r.HandlerAgentID, r.HandlerRunID = f.member.ID, f.member.RunID }, api.ErrConflict, "only the owner or a database handler"},
		"an entry on itself":             {func(r *api.TeamQueueRequest) { r.WaitOnEntryID = r.EntryID }, api.ErrInvalid, "an entry cannot wait on itself"},
		"an unknown predecessor":         {func(r *api.TeamQueueRequest) { r.WaitOnEntryID = "tqe_" + strings.Repeat("0", 16) }, api.ErrConflict, "is not in this project's queue"},
		"another project's predecessor":  {func(r *api.TeamQueueRequest) { r.WaitOnEntryID = foreign }, api.ErrConflict, "is not in this project's queue"},
		"an unknown condition":           {func(r *api.TeamQueueRequest) { r.WaitUntil = "merged" }, api.ErrInvalid, "accepted, done or released"},
		"no condition":                   {func(r *api.TeamQueueRequest) { r.WaitUntil = "" }, api.ErrInvalid, "accepted, done or released"},
		"no path":                        {func(r *api.TeamQueueRequest) { r.WaitPaths = nil }, api.ErrInvalid, "at least one path"},
		"an absolute path":               {func(r *api.TeamQueueRequest) { r.WaitPaths = []string{"/etc/passwd"} }, api.ErrInvalid, "invalid ownership path"},
		"a malformed predecessor":        {func(r *api.TeamQueueRequest) { r.WaitOnEntryID = "wi_nope" }, api.ErrInvalid, "both tqe_ID"},
	} {
		req := f.setRequest(api.TeamQueueWaitAccepted)
		c.edit(&req)
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req); !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.text) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	unknown := f.setRequest(api.TeamQueueWaitAccepted)
	unknown.EntryID = "tqe_" + strings.Repeat("1", 16)
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, unknown); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("unknown waiting entry: %v", err)
	}
	// A finished waiting entry, and a failed one that was released, cannot wait.
	for _, ended := range []struct{ state, released, text string }{{"finished", "", "is finished"}, {"failed", ts(f.clock), "is failed and released"}} {
		f.exec(t, `UPDATE team_queue_entries SET state=?,released_at=? WHERE id=?`, ended.state, ended.released, f.waiting.ID)
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setRequest(api.TeamQueueWaitAccepted)); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), ended.text) {
			t.Fatalf("%s waiting entry: %v", ended.state, err)
		}
	}
	var rows int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("refused waits stored %d rows %v", rows, err)
	}
}

// a1 and a2: an identical repeat changes nothing, a different wait on the
// same pair is a conflict that names the clear command, clear removes the
// wait from the listing, and a cleared pair can be set again.
func TestQueueWaitRepeatConflictAndClear(t *testing.T) {
	f := newWaitFixture(t)
	f.set(t, api.TeamQueueWaitAccepted)
	var setAt string
	if err := f.s.db.QueryRow(`SELECT set_at FROM team_queue_waits`).Scan(&setAt); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(time.Minute)
	if q := f.set(t, api.TeamQueueWaitAccepted); len(q.Waits) != 1 || q.Waits[0].SetAt != setAt {
		t.Fatalf("identical repeat changed the wait: %+v", q.Waits)
	}
	clearCommand := fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on %s", f.task.ID, f.waiting.ID, f.pred.ID)
	for name, req := range map[string]api.TeamQueueRequest{
		"another condition": f.setRequest(api.TeamQueueWaitReleased),
		"other paths":       f.setRequest(api.TeamQueueWaitAccepted, "hub/cmd/tt/main.go"),
	} {
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), clearCommand) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	sentence := fmt.Sprintf("waits on %s for %s until accepted", f.items[0].ID, waitPath)
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) {
		t.Fatalf("listed %+v reason %q", listed.Waits, listed.BlockReason)
	}

	lead := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID, LeadAgentID: "agt_lead", LeadRunID: "run_lead"}
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, lead); !errors.Is(err, api.ErrConflict) {
		t.Fatalf("a lead cleared a wait: %v", err)
	}
	if q := f.clear(t); len(q.Waits) != 0 {
		t.Fatalf("clear result still waits: %+v", q.Waits)
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 0 || strings.Contains(listed.BlockReason, "waits on") {
		t.Fatalf("cleared wait still listed: %+v %q", listed.Waits, listed.BlockReason)
	}
	var state, reason string
	if err := f.s.db.QueryRow(`SELECT state,reason FROM team_queue_waits`).Scan(&state, &reason); err != nil || state != api.TeamQueueWaitCleared || reason != "sequencing changed" {
		t.Fatalf("cleared row %s %q %v", state, reason, err)
	}
	again := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID}
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, again); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("clearing a cleared wait: %v", err)
	}
	if q := f.set(t, api.TeamQueueWaitDone); len(q.Waits) != 1 || q.Waits[0].Until != api.TeamQueueWaitDone || q.Waits[0].State != api.TeamQueueWaitWaiting {
		t.Fatalf("set after clear: %+v", q.Waits)
	}
}

// a3: accepted, done and released each post exactly one notice to the
// waiting lead, with the predecessor, condition, commit and paths; ten more
// sweeps and a reopened store post no second one.
func TestQueueWaitMetNotifiesLeadOnce(t *testing.T) {
	for _, c := range []struct{ until, commit, shown string }{
		{api.TeamQueueWaitAccepted, waitAccepted, "accepted commit " + waitAccepted},
		{api.TeamQueueWaitDone, "", "none recorded"},
		{api.TeamQueueWaitReleased, waitReleased, "released commit " + waitReleased},
	} {
		t.Run(c.until, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			f.set(t, c.until)
			if steps := f.sweep(t); len(steps) != 0 {
				t.Fatalf("steps before the condition: %v", steps)
			}
			f.meet(t, c.until)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
				t.Fatalf("steps at the condition: %v", steps)
			}
			got := f.notices(t, f.lead, queueWaitMetSubject)
			if len(got) != 1 {
				t.Fatalf("%d notices to the lead", len(got))
			}
			text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
			for _, want := range []string{f.items[0].ID, f.pred.ID, "until it was " + c.until, c.shown, "Paths now free: " + waitPath, "before editing these paths"} {
				if !strings.Contains(text, want) {
					t.Fatalf("notice lacks %q: %s", want, text)
				}
			}
			wantCommit := c.commit
			if wantCommit == "" {
				wantCommit = "none recorded"
			}
			if refs["activity"] != "queue_wait" || refs["predecessor"] != f.items[0].ID || refs["predecessorEntry"] != f.pred.ID || refs["condition"] != c.until || refs["commit"] != wantCommit || refs["entry"] != f.waiting.ID {
				t.Fatalf("refs %v", refs)
			}
			listed := f.waitingEntry(t)
			if len(listed.Waits) != 1 || listed.Waits[0].State != api.TeamQueueWaitMet || listed.Waits[0].NoticeSeq != got[0].Seq || listed.Waits[0].MetCommit != c.commit ||
				!strings.Contains(listed.BlockReason, fmt.Sprintf("wait on %s met (%s, commit %s): rebase before editing %s", f.items[0].ID, c.until, wantCommit, waitPath)) {
				t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
			}
			for i := 0; i < 5; i++ {
				f.clock = f.clock.Add(30 * time.Second)
				if steps := f.sweep(t); len(steps) != 0 {
					t.Fatalf("sweep %d repeated: %v", i, steps)
				}
			}
			f.reopen(t)
			for i := 0; i < 5; i++ {
				f.clock = f.clock.Add(30 * time.Second)
				if steps := f.sweep(t); len(steps) != 0 {
					t.Fatalf("sweep %d after reopen repeated: %v", i, steps)
				}
			}
			if got := f.notices(t, f.lead, queueWaitMetSubject); len(got) != 1 {
				t.Fatalf("%d notices to the lead after ten sweeps and a reopen", len(got))
			}
		})
	}
}

// a3: done names the accepted commit when the predecessor has one.
func TestQueueWaitDoneNamesAcceptedCommit(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.set(t, api.TeamQueueWaitDone)
	f.meet(t, api.TeamQueueWaitAccepted)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("acceptance met a done wait: %v", steps)
	}
	f.meet(t, api.TeamQueueWaitDone)
	if steps := f.sweep(t); len(steps) != 1 {
		t.Fatalf("steps %v", steps)
	}
	got := f.notices(t, f.lead, queueWaitMetSubject)
	if len(got) != 1 || !strings.Contains(got[0].Envelope.Body.Text, "accepted commit "+waitAccepted) || !strings.Contains(got[0].Envelope.Body.Text, "Rebase onto that commit") {
		t.Fatalf("notice %+v", got)
	}
}

// A waiting entry that is still queued has no lead: the wait stays waiting
// and the lead is told once it exists.
func TestQueueWaitMetWaitsForALead(t *testing.T) {
	f := newWaitFixture(t)
	f.set(t, api.TeamQueueWaitAccepted)
	f.meet(t, api.TeamQueueWaitAccepted)
	before := f.messageCount(t)
	for i := 0; i < 3; i++ {
		if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
			t.Fatalf("steps without a lead: %v, state %s", steps, f.state(t))
		}
	}
	if after := f.messageCount(t); after != before {
		t.Fatalf("%d messages posted without a lead", after-before)
	}
	f.team(t)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("steps with a lead: %v", steps)
	}
	if got := f.notices(t, f.lead, queueWaitMetSubject); len(got) != 1 {
		t.Fatalf("%d notices", len(got))
	}
}

// a4: a team idle for the bound after its wait was met is reported once to
// the owner helper and once to the primary handler: not one second early
// and not again.
func TestQueueWaitIdleTeamReportedOnce(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	f.set(t, api.TeamQueueWaitAccepted)
	f.meet(t, api.TeamQueueWaitAccepted)
	f.sweep(t)
	met := f.clock
	f.clock = met.Add(15*time.Minute - time.Second)
	if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitMet {
		t.Fatalf("one second early: %v, state %s", steps, f.state(t))
	}
	f.clock = met.Add(15 * time.Minute)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at the bound: %v", steps)
	}
	notice := f.notices(t, f.lead, queueWaitMetSubject)[0]
	for _, to := range []api.Agent{helper, f.handler} {
		got := f.notices(t, to, queueWaitOverdueSubject)
		if len(got) != 1 {
			t.Fatalf("%d overdue notices to %s", len(got), to.Name)
		}
		text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
		if !strings.Contains(text, f.waiting.ID) || !strings.Contains(text, f.items[0].ID) || !strings.Contains(text, "idle for 15 minutes") || !strings.Contains(text, waitPath) ||
			refs["activity"] != "queue_wait_overdue" || refs["notice"] != fmt.Sprint(notice.Seq) || refs["entry"] != f.waiting.ID {
			t.Fatalf("overdue notice %s %v", text, refs)
		}
	}
	if f.state(t) != api.TeamQueueWaitOverdue {
		t.Fatalf("state %s", f.state(t))
	}
	f.reopen(t)
	for i := 0; i < 10; i++ {
		f.clock = f.clock.Add(time.Minute)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("sweep %d reported again: %v", i, steps)
		}
	}
	if n := len(f.notices(t, helper, queueWaitOverdueSubject)) + len(f.notices(t, f.handler, queueWaitOverdueSubject)); n != 2 {
		t.Fatalf("%d overdue notices after ten more sweeps", n)
	}
	if got := f.notices(t, f.lead, queueWaitOverdueSubject); len(got) != 0 {
		t.Fatalf("the waiting lead got the overdue report")
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 0 {
		t.Fatalf("a reported wait is still listed: %+v", listed.Waits)
	}
}

// a4: a member who posts after the wait notice, or who is working, ends the
// wait as resumed; the team is never reported for it.
func TestQueueWaitTeamActivityEndsTheWait(t *testing.T) {
	for name, act := range map[string]func(*testing.T, *waitFixture){
		"a member posts": func(t *testing.T, f *waitFixture) {
			if _, err := f.s.PostMessage(f.ctx, f.task.ID, api.PostMessageRequest{AgentID: f.member.ID, Text: "rebased, editing now", RequestID: api.NewID("req")}, f.by); err != nil {
				t.Fatal(err)
			}
		},
		"a member is working": func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE agents SET status='running' WHERE id=?`, f.lead.ID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.meet(t, api.TeamQueueWaitAccepted)
			f.sweep(t)
			f.clock = f.clock.Add(time.Minute)
			act(t, f)
			if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitResumed {
				t.Fatalf("after activity: %v, state %s", steps, f.state(t))
			}
			// Idle again, long past the bound: the wait is final.
			f.exec(t, `UPDATE agents SET status='done' WHERE id=?`, f.lead.ID)
			f.clock = f.clock.Add(time.Hour)
			if steps := f.sweep(t); len(steps) != 0 {
				t.Fatalf("a resumed wait was reported: %v", steps)
			}
			if n := len(f.notices(t, helper, queueWaitOverdueSubject)) + len(f.notices(t, f.handler, queueWaitOverdueSubject)); n != 0 {
				t.Fatalf("%d overdue notices for an active team", n)
			}
		})
	}
}

// a4: the hub's environment moves the bound, and a value outside 1..1440
// keeps the default.
func TestQueueWaitIdleBoundFromEnvironment(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 15 * time.Minute, "5": 5 * time.Minute, "1440": 24 * time.Hour, "0": 15 * time.Minute, "1441": 15 * time.Minute, "soon": 15 * time.Minute} {
		t.Setenv("TAILTERM_QUEUE_WAIT_IDLE_MINUTES", value)
		if got := queueWaitIdleBound(); got != want {
			t.Fatalf("bound for %q = %s, want %s", value, got, want)
		}
	}
	t.Setenv("TAILTERM_QUEUE_WAIT_IDLE_MINUTES", "5")
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	f.set(t, api.TeamQueueWaitAccepted)
	f.meet(t, api.TeamQueueWaitAccepted)
	f.sweep(t)
	met := f.clock
	f.clock = met.Add(5*time.Minute - time.Second)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("one second before five minutes: %v", steps)
	}
	f.clock = met.Add(5 * time.Minute)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at five minutes: %v", steps)
	}
	if got := f.notices(t, helper, queueWaitOverdueSubject); len(got) != 1 || !strings.Contains(got[0].Envelope.Body.Text, "idle for 5 minutes") {
		t.Fatalf("overdue notice %+v", got)
	}
}

// a5: a predecessor that can no longer meet the condition is reported once
// to the primary handler with the reason and both commands. The lead is told
// nothing, the wait is not met, and the listing says a decision is needed.
func TestQueueWaitOrphanedReportedToHandler(t *testing.T) {
	ownerCommit := strings.Repeat("d", 40)
	for name, c := range map[string]struct {
		until  string
		orphan func(*testing.T, *waitFixture)
		reason string
	}{
		"removed": {api.TeamQueueWaitAccepted, func(t *testing.T, f *waitFixture) {
			if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "remove", EntryID: f.pred.ID, ExpectedRevision: f.pred.Revision}); err != nil {
				t.Fatal(err)
			}
		}, "the predecessor entry was removed from the queue"},
		"failed and released": {api.TeamQueueWaitAccepted, func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='failed',released_at=? WHERE id=?`, ts(f.clock), f.pred.ID)
		}, "the predecessor entry failed and was released"},
		"owner integrated": {api.TeamQueueWaitReleased, func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='running',released_at=?,owner_integration_json=? WHERE id=?`, ts(f.clock), `{"commit":"`+ownerCommit+`"}`, f.pred.ID)
		}, "the owner integrated the predecessor entry outside the acceptance path as commit " + ownerCommit},
		"finished without acceptance": {api.TeamQueueWaitAccepted, func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
		}, "the predecessor entry finished without acceptance"},
		"finished with its item open": {api.TeamQueueWaitDone, func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
		}, "the predecessor entry finished and its item is not saved done"},
		"finished without a release job": {api.TeamQueueWaitReleased, func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
		}, "the predecessor entry finished without a release job"},
		"item dismissed": {api.TeamQueueWaitDone, func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE work_items SET status='dismissed' WHERE task_id=? AND id=?`, f.task.ID, f.items[0].ID)
		}, "the predecessor item was dismissed"},
		"release superseded": {api.TeamQueueWaitReleased, func(t *testing.T, f *waitFixture) {
			f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'superseded',1,'{}')`, f.task.ID, api.NewID("rel"), f.pred.ID)
		}, "the predecessor's release job is superseded"},
		"release rolled back": {api.TeamQueueWaitReleased, func(t *testing.T, f *waitFixture) {
			f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'rolled_back',1,'{}')`, f.task.ID, api.NewID("rel"), f.pred.ID)
		}, "the predecessor's release job is rolled back"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.set(t, c.until)
			c.orphan(t, f)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-orphaned" {
				t.Fatalf("steps %v", steps)
			}
			got := f.notices(t, f.handler, queueWaitOrphanedSubject)
			if len(got) != 1 {
				t.Fatalf("%d notices to the handler", len(got))
			}
			text := got[0].Envelope.Body.Text
			for _, want := range []string{c.reason, f.waiting.ID, f.items[0].ID,
				fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on %s", f.task.ID, f.waiting.ID, f.pred.ID),
				fmt.Sprintf("tt team queue wait set --task %s --entry %s --on PREDECESSOR_ENTRY", f.task.ID, f.waiting.ID)} {
				if !strings.Contains(text, want) {
					t.Fatalf("handler notice lacks %q: %s", want, text)
				}
			}
			if f.state(t) != api.TeamQueueWaitOrphaned {
				t.Fatalf("state %s", f.state(t))
			}
			sentence := fmt.Sprintf("wait on %s needs a handler decision: %s", f.items[0].ID, c.reason)
			if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].State != api.TeamQueueWaitOrphaned || !strings.HasSuffix(listed.BlockReason, sentence) {
				t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
			}
			f.reopen(t)
			for i := 0; i < 10; i++ {
				f.clock = f.clock.Add(time.Minute)
				if steps := f.sweep(t); len(steps) != 0 {
					t.Fatalf("sweep %d reported again: %v", i, steps)
				}
			}
			if got := f.notices(t, f.handler, queueWaitOrphanedSubject); len(got) != 1 {
				t.Fatalf("%d notices to the handler after ten more sweeps", len(got))
			}
			for _, to := range []api.Agent{f.lead, f.member, helper} {
				msgs, err := f.s.ListMessages(f.ctx, f.task.ID, 0, to.ID, 100)
				if err != nil {
					t.Fatal(err)
				}
				for _, m := range msgs {
					if m.To == to.ID {
						t.Fatalf("%s was told: %s", to.Name, m.Text)
					}
				}
			}
			// The handler's decision: clear, then a new wait can be set.
			f.clear(t)
			if listed := f.waitingEntry(t); len(listed.Waits) != 0 {
				t.Fatalf("cleared orphan still listed: %+v", listed.Waits)
			}
		})
	}
}

// a5: a running predecessor, a failed one not yet released, and a release
// job still in flight are pending, not orphaned.
func TestQueueWaitPendingPredecessorIsNotReported(t *testing.T) {
	for name, pend := range map[string]func(*testing.T, *waitFixture){
		"running": func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='running' WHERE id=?`, f.pred.ID)
		},
		"failed and not released": func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='failed' WHERE id=?`, f.pred.ID)
		},
		"finished with a verified release job": func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
			f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'verified',1,'{}')`, f.task.ID, api.NewID("rel"), f.pred.ID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			f.set(t, api.TeamQueueWaitReleased)
			pend(t, f)
			before := f.messageCount(t)
			if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting || f.messageCount(t) != before {
				t.Fatalf("steps %v, state %s", steps, f.state(t))
			}
		})
	}
}

// The latest release job decides: a refused job followed by a released one
// meets the wait.
func TestQueueWaitReadsLatestReleaseJob(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.set(t, api.TeamQueueWaitReleased)
	f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'refused',1,'{}')`, f.task.ID, api.NewID("rel"), f.pred.ID)
	f.meet(t, api.TeamQueueWaitReleased)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("steps %v", steps)
	}
}

// a6: with no wait recorded, a sweep over a project whose entry is
// accepted, done and released posts no message and writes no row.
func TestQueueWaitSweepWithoutAWait(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.helper(t)
	for _, until := range []string{api.TeamQueueWaitAccepted, api.TeamQueueWaitDone, api.TeamQueueWaitReleased} {
		f.meet(t, until)
	}
	before := f.messageCount(t)
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(20 * time.Minute)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("steps without a wait: %v", steps)
		}
	}
	var rows int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 0 || f.messageCount(t) != before {
		t.Fatalf("rows %d, %d new messages, %v", rows, f.messageCount(t)-before, err)
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 0 || strings.Contains(listed.BlockReason, "wait") {
		t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
	}
}

// a7: a paused project's waits are not evaluated until it resumes.
func TestQueueWaitPausedProjectIsNotEvaluated(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.set(t, api.TeamQueueWaitAccepted)
	f.meet(t, api.TeamQueueWaitAccepted)
	f.exec(t, `UPDATE tasks SET pause_state=? WHERE id=?`, api.ProjectPausePaused, f.task.ID)
	before := f.messageCount(t)
	for i := 0; i < 3; i++ {
		if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
			t.Fatalf("paused project evaluated: %v, state %s", steps, f.state(t))
		}
	}
	if f.messageCount(t) != before {
		t.Fatal("a paused project got a wait notice")
	}
	f.exec(t, `UPDATE tasks SET pause_state=? WHERE id=?`, api.ProjectPauseActive, f.task.ID)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("after resume: %v", steps)
	}
}

// A wait whose own entry finished, was released as failed or was removed is
// cleared without a message.
func TestQueueWaitClearedWhenWaitingEntryEnds(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *waitFixture){
		"finished": func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.waiting.ID)
		},
		"failed and released": func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE team_queue_entries SET state='failed',released_at=? WHERE id=?`, ts(f.clock), f.waiting.ID)
		},
		"removed": func(t *testing.T, f *waitFixture) {
			if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "remove", EntryID: f.waiting.ID, ExpectedRevision: f.waiting.Revision}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.meet(t, api.TeamQueueWaitAccepted)
			end(t, f)
			before := f.messageCount(t)
			if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitCleared || f.messageCount(t) != before {
				t.Fatalf("steps %v, state %s", steps, f.state(t))
			}
		})
	}
}

// A long path list is cut to fit the notice body.
func TestQueueWaitNoticeFitsManyPaths(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	var paths []string
	for i := 0; i < 200; i++ {
		paths = append(paths, fmt.Sprintf("hub/internal/store/a_rather_long_generated_file_name_%03d_test.go", i))
	}
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setRequest(api.TeamQueueWaitAccepted, paths...)); err != nil {
		t.Fatal(err)
	}
	f.meet(t, api.TeamQueueWaitAccepted)
	if steps := f.sweep(t); len(steps) != 1 {
		t.Fatalf("steps %v", steps)
	}
	got := f.notices(t, f.lead, queueWaitMetSubject)
	if len(got) != 1 || !strings.Contains(got[0].Envelope.Body.Text, " more. Rebase") || len(got[0].Envelope.Body.Text) > api.MaxEnvelopeBodyBytes {
		t.Fatalf("notice %+v", got)
	}
}

// Review b1: a wait with many paths keeps the listed sentence and the
// entry's blockReason small, so the stall notice that carries blockReason
// still posts; the JSON waits list keeps every path.
func TestQueueWaitManyPathsKeepStallNoticePostable(t *testing.T) {
	s, task, items, orders := sharedCheckoutFixture(t, 2)
	ctx := context.Background()
	s.queueStallGrace = time.Nanosecond
	a := addCheckoutEntry(t, s, task, items[0], orders[0], "/main", "src/a")
	b := addCheckoutEntry(t, s, task, items[1], orders[1], "/main", "src/b")
	if _, err := s.TeamQueueAction(ctx, task.ID, api.TeamQueueRequest{RequestID: "claim-a", Operation: "claim", EntryID: a.ID, ExpectedRevision: a.Revision, Host: "mini"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	before := listedEntry(t, s, task.ID, b.ID)
	if before.Stall == nil {
		t.Fatalf("no stall: %q", before.BlockReason)
	}
	var owns []string
	for i := 0; i < 60; i++ {
		owns = append(owns, fmt.Sprintf("hub/internal/store/some_reasonably_long_directory/file_number_%03d_test.go", i))
	}
	if _, err := s.TeamQueueAction(ctx, task.ID, api.TeamQueueRequest{RequestID: "wait-b", Operation: "wait_set", EntryID: b.ID, WaitOnEntryID: a.ID, WaitPaths: owns, WaitUntil: api.TeamQueueWaitAccepted}); err != nil {
		t.Fatal(err)
	}
	got := listedEntry(t, s, task.ID, b.ID)
	if got.Stall == nil || len(got.Waits) != 1 || len(got.Waits[0].Paths) != 60 {
		t.Fatalf("stall %v, waits %+v", got.Stall, got.Waits)
	}
	sentence := got.Waits[0].Text()
	if grown := len(got.BlockReason) - len(before.BlockReason); grown != len(". "+sentence) || len(sentence) > 600 || !strings.HasPrefix(got.BlockReason, before.BlockReason) {
		t.Fatalf("blockReason grew %d bytes for a %d byte sentence: %q", grown, len(sentence), got.BlockReason)
	}
	if !strings.HasPrefix(sentence, "waits on "+items[0].ID+" for "+owns[0]+", "+owns[1]) || !strings.HasSuffix(sentence, " more until accepted") || strings.Contains(sentence, owns[59]) {
		t.Fatalf("sentence %q", sentence)
	}
	if _, err := s.TeamQueueAction(ctx, task.ID, api.TeamQueueRequest{RequestID: got.Stall.NoticeRequestID(b.ID), Operation: "stall_notice", EntryID: b.ID}); err != nil {
		t.Fatalf("stall notice of an entry with a 60 path wait: %v", err)
	}
	// The largest wait the store accepts still fits the notice body.
	if _, err := s.TeamQueueAction(ctx, task.ID, api.TeamQueueRequest{RequestID: "clear-b", Operation: "wait_clear", EntryID: b.ID, WaitOnEntryID: a.ID}); err != nil {
		t.Fatal(err)
	}
	owns = owns[:0]
	for i := 0; i < 256; i++ {
		owns = append(owns, fmt.Sprintf("%03d/%s", i, strings.Repeat("p", 1020)))
	}
	if _, err := s.TeamQueueAction(ctx, task.ID, api.TeamQueueRequest{RequestID: "wait-b-max", Operation: "wait_set", EntryID: b.ID, WaitOnEntryID: a.ID, WaitPaths: owns, WaitUntil: api.TeamQueueWaitAccepted}); err != nil {
		t.Fatal(err)
	}
	if got = listedEntry(t, s, task.ID, b.ID); len(got.Waits) != 1 || len(got.Waits[0].Paths) != 256 || len(got.BlockReason) > len(before.BlockReason)+1200 || !strings.Contains(got.BlockReason, "and 255 more until accepted") {
		t.Fatalf("largest wait: %d paths, blockReason %d bytes", len(got.Waits[0].Paths), len(got.BlockReason))
	}
}

// Review f1: a queued waiting entry has no lead of its own. The project
// orchestrator, here another team's lead, is not told and the wait stays
// waiting; the entry's own lead is told once it exists.
func TestQueueWaitMetNeverFallsBackToProjectOrchestrator(t *testing.T) {
	f := newWaitFixture(t)
	ref := api.MessageReference{TaskID: f.task.ID, Seq: f.orders[0].Seq}
	other, err := f.s.AddAgent(f.ctx, f.task.ID, api.AddAgentRequest{Name: "pred-lead", AgentID: api.NewID("agt"), Host: "mini", Session: "pred-lead",
		WorkItem: &api.AgentWorkItemRequest{ItemTaskID: f.task.ID, ItemID: f.items[0].ID, ItemRevision: f.items[0].Revision, WorkOrderMessage: ref, ContextBundle: syntheticPreparedContext(t, f.items[0], ref, syntheticHistory(f.items[0], f.orders[0]))}}, f.by)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE tasks SET orchestrator='pred-lead' WHERE id=?`, f.task.ID)
	f.exec(t, `INSERT INTO item_team_leads(task_id,item_id,agent_id,run_id,revision,state) VALUES(?,?,?,?,1,'running')`, f.task.ID, f.items[0].ID, other.ID, other.RunID)
	f.set(t, api.TeamQueueWaitAccepted)
	f.meet(t, api.TeamQueueWaitAccepted)
	before := f.messageCount(t)
	for i := 0; i < 3; i++ {
		if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
			t.Fatalf("queued entry without a lead: steps %v, state %s", steps, f.state(t))
		}
	}
	if f.messageCount(t) != before || len(f.notices(t, other, queueWaitMetSubject)) != 0 {
		t.Fatal("the project orchestrator was told of another entry's wait")
	}
	// A closed lead row, or a lead whose agent is closed, is no lead either.
	f.team(t)
	f.exec(t, `UPDATE item_team_leads SET state='closed' WHERE item_id=?`, f.items[1].ID)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("closed lead row: %v", steps)
	}
	f.exec(t, `UPDATE item_team_leads SET state='running' WHERE item_id=?`, f.items[1].ID)
	f.exec(t, `UPDATE agents SET status='closed' WHERE id=?`, f.lead.ID)
	if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
		t.Fatalf("closed lead agent: %v", steps)
	}
	f.exec(t, `UPDATE agents SET status='done' WHERE id=?`, f.lead.ID)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("with its own lead: %v", steps)
	}
	if own, orchestrator := f.notices(t, f.lead, queueWaitMetSubject), f.notices(t, other, queueWaitMetSubject); len(own) != 1 || len(orchestrator) != 0 {
		t.Fatalf("%d notices to the entry's lead, %d to the orchestrator", len(own), len(orchestrator))
	}
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("told twice: %v", steps)
	}
}

// Review f2: a member waiting for or holding the matrix host is the team's
// open work, as in the stall check: the team is not reported as idle. A
// matrix wait the relay stopped updating counts only within its bound.
func TestQueueWaitMatrixWaitIsNotIdle(t *testing.T) {
	for name, c := range map[string]struct {
		wait  func(now time.Time) *api.MatrixWait
		state string
		steps int
	}{
		"waiting for the host": {func(now time.Time) *api.MatrixWait {
			return &api.MatrixWait{Role: api.MatrixWaitWaiting, Position: 1, Length: 1, Since: now}
		}, api.TeamQueueWaitResumed, 0},
		"holding the host": {func(now time.Time) *api.MatrixWait {
			return &api.MatrixWait{Role: api.MatrixWaitRunning, Since: now}
		}, api.TeamQueueWaitResumed, 0},
		"a wait past its bound": {func(now time.Time) *api.MatrixWait {
			return &api.MatrixWait{Role: api.MatrixWaitWaiting, Position: 1, Length: 1, Since: now.Add(-defaultQueueMatrixWaitBound)}
		}, api.TeamQueueWaitOverdue, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.meet(t, api.TeamQueueWaitAccepted)
			f.sweep(t)
			// Every member is done and idle; only the matrix run is open.
			if _, err := f.s.ReportActivity(f.ctx, f.task.ID, f.member.ID, api.ActivityReport{RequestID: api.NewID("req"), RunID: f.member.RunID, Activity: api.AgentActivity{State: "idle", ObservedAt: f.clock, MatrixWait: c.wait(f.clock)}}); err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE agents SET status='done' WHERE id=?`, f.member.ID)
			f.clock = f.clock.Add(15 * time.Minute)
			if steps := f.sweep(t); len(steps) != c.steps || f.state(t) != c.state {
				t.Fatalf("steps %v, state %s, want %d and %s", steps, f.state(t), c.steps, c.state)
			}
			if n := len(f.notices(t, helper, queueWaitOverdueSubject)) + len(f.notices(t, f.handler, queueWaitOverdueSubject)); n != 2*c.steps {
				t.Fatalf("%d overdue notices", n)
			}
		})
	}
}

// wi_fffe53255abf1817 r1-r3: a met wait counts a member's matrix wait by the
// stall check's rule. A retired member's saved wait is not open work, and a
// since saved in the future before ReportActivity's clamp counts only to the
// bound from the report's observedAt.
func TestQueueWaitMatrixWaitRule(t *testing.T) {
	for name, c := range map[string]struct {
		status string
		// observed and since rewrite the saved row as one stored before the
		// clamp; a zero observed keeps the live report.
		observed, since time.Duration
		state           string
		steps           int
	}{
		"retired member's wait":         {status: api.AgentRetired, state: api.TeamQueueWaitOverdue, steps: 1},
		"live member's wait":            {status: api.AgentDone, state: api.TeamQueueWaitResumed},
		"future since past the bound":   {status: api.AgentDone, observed: -defaultQueueMatrixWaitBound, since: 10 * time.Hour, state: api.TeamQueueWaitOverdue, steps: 1},
		"future since inside the bound": {status: api.AgentDone, observed: -time.Minute, since: 10 * time.Hour, state: api.TeamQueueWaitResumed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.meet(t, api.TeamQueueWaitAccepted)
			f.sweep(t)
			if _, err := f.s.ReportActivity(f.ctx, f.task.ID, f.member.ID, api.ActivityReport{RequestID: api.NewID("req"), RunID: f.member.RunID, Activity: api.AgentActivity{State: "idle", ObservedAt: f.clock,
				MatrixWait: &api.MatrixWait{Role: api.MatrixWaitWaiting, Position: 1, Length: 1, Since: f.clock}}}); err != nil {
				t.Fatal(err)
			}
			if c.observed != 0 {
				observed := f.clock.Add(c.observed)
				payload := fmt.Sprintf(`{"state":"idle","observedAt":%q,"matrixWait":{"role":"waiting","position":1,"length":1,"since":%q}}`, ts(observed), ts(f.clock.Add(c.since)))
				f.exec(t, `UPDATE agent_activity SET observed_at=?,payload=? WHERE agent_id=? AND run_id=?`, ts(observed), payload, f.member.ID, f.member.RunID)
			}
			f.exec(t, `UPDATE agents SET status=? WHERE id=?`, c.status, f.member.ID)
			f.clock = f.clock.Add(15 * time.Minute)
			if steps := f.sweep(t); len(steps) != c.steps || f.state(t) != c.state {
				t.Fatalf("steps %v, state %s, want %d and %s", steps, f.state(t), c.steps, c.state)
			}
			if n := len(f.notices(t, helper, queueWaitOverdueSubject)) + len(f.notices(t, f.handler, queueWaitOverdueSubject)); n != 2*c.steps {
				t.Fatalf("%d overdue notices", n)
			}
		})
	}
}

// A provider-blocked member makes no progress, so it counts as idle, as in
// the stall check's member rule; its matrix run still keeps the team open.
func TestQueueWaitProviderBlockedMemberIsIdle(t *testing.T) {
	for name, c := range map[string]struct {
		wait  func(now time.Time) *api.MatrixWait
		state string
		steps int
	}{
		"blocked": {func(time.Time) *api.MatrixWait { return nil }, api.TeamQueueWaitOverdue, 1},
		"blocked holding the matrix host": {func(now time.Time) *api.MatrixWait {
			return &api.MatrixWait{Role: api.MatrixWaitRunning, Since: now}
		}, api.TeamQueueWaitResumed, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.meet(t, api.TeamQueueWaitAccepted)
			f.sweep(t)
			runtime := f.member.Runtime
			if runtime != "codex" {
				runtime = "claude"
			}
			// A done member is idle already, so the blocked member is running.
			activity := api.AgentActivity{State: "provider_blocked", ObservedAt: f.clock, Provider: providerBlock(runtime, api.ProviderBlockUsageLimit, f.clock), MatrixWait: c.wait(f.clock)}
			if _, err := f.s.ReportActivity(f.ctx, f.task.ID, f.member.ID, api.ActivityReport{RequestID: api.NewID("req"), RunID: f.member.RunID, Activity: activity}); err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE agents SET status='running' WHERE id=?`, f.member.ID)
			f.clock = f.clock.Add(15 * time.Minute)
			if steps := f.sweep(t); len(steps) != c.steps || f.state(t) != c.state {
				t.Fatalf("steps %v, state %s, want %d and %s", steps, f.state(t), c.steps, c.state)
			}
			for _, to := range []api.Agent{helper, f.handler} {
				if n := len(f.notices(t, to, queueWaitOverdueSubject)); n != c.steps {
					t.Fatalf("%d overdue notices to %s", n, to.Name)
				}
			}
		})
	}
}

// Review f3: a tick where a wait cannot step takes no write lock. The test
// holds the store's write lock, so a sweep that needed it would not return.
func TestQueueWaitSweepTakesNoWriteLockWhenNoOneCanBeTold(t *testing.T) {
	for name, arrange := range map[string]func(*testing.T, *waitFixture){
		"met with no lead yet": func(t *testing.T, f *waitFixture) {
			f.set(t, api.TeamQueueWaitAccepted)
			f.meet(t, api.TeamQueueWaitAccepted)
		},
		"orphaned with no primary handler": func(t *testing.T, f *waitFixture) {
			f.team(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
			f.exec(t, `UPDATE agents SET status='closed' WHERE task_id=? AND role=?`, f.task.ID, api.AgentRoleDatabaseHandler)
		},
		"orphaned with a retired primary handler": func(t *testing.T, f *waitFixture) {
			f.team(t)
			f.set(t, api.TeamQueueWaitAccepted)
			f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
			f.exec(t, `UPDATE agents SET status='retired' WHERE task_id=? AND role=?`, f.task.ID, api.AgentRoleDatabaseHandler)
		},
		"waiting on a pending predecessor": func(t *testing.T, f *waitFixture) {
			f.team(t)
			f.set(t, api.TeamQueueWaitReleased)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			arrange(t, f)
			before := f.messageCount(t)
			f.s.writeMu.Lock()
			done := make(chan error, 1)
			go func() {
				steps, err := f.s.QueueWaitSweep(f.ctx, f.clock)
				if err == nil && len(steps) != 0 {
					err = fmt.Errorf("steps %v", steps)
				}
				done <- err
			}()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				err = errors.New("the sweep waited for the write lock")
			}
			f.s.writeMu.Unlock()
			if err != nil {
				<-done
				t.Fatal(err)
			}
			if f.state(t) != api.TeamQueueWaitWaiting || f.messageCount(t) != before {
				t.Fatalf("state %s, %d new messages", f.state(t), f.messageCount(t)-before)
			}
		})
	}
	// With someone to tell, the same waits step on the next sweep.
	f := newWaitFixture(t)
	f.team(t)
	f.set(t, api.TeamQueueWaitAccepted)
	f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
	f.exec(t, `UPDATE agents SET status='closed' WHERE task_id=? AND role=?`, f.task.ID, api.AgentRoleDatabaseHandler)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("no handler: %v", steps)
	}
	f.exec(t, `UPDATE agents SET status='running' WHERE id=?`, f.handler.ID)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-orphaned" {
		t.Fatalf("handler back: %v", steps)
	}
}

// w1: a retired member's saved matrix wait is not open work, so its idle team
// stalls as idle-entry once the idle threshold passes, well inside the
// wait's bound. A live member's wait still keeps the team open.
func TestQueueStallRetiredMemberMatrixWait(t *testing.T) {
	for status, stalls := range map[string]bool{api.AgentRetired: true, api.AgentRunning: false, api.AgentDone: false} {
		t.Run(status, func(t *testing.T) {
			f, advance, a, b, lead, _ := idleTeam(t)
			if _, err := f.report(t, lead, &api.MatrixWait{Role: api.MatrixWaitWaiting, Item: f.items[0].ID, Position: 1, Length: 1, Since: f.s.now()}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.db.Exec(`UPDATE agents SET status=? WHERE id=?`, status, lead.ID); err != nil {
				t.Fatal(err)
			}
			advance(40 * time.Minute)
			if !stalls {
				assertNoStall(t, f, b.ID, "a live member waits for the matrix host")
				advance(defaultQueueMatrixWaitBound - 41*time.Minute)
				assertNoStall(t, f, b.ID, "a live member's wait inside its bound")
				return
			}
			assertStall(t, f, b.ID, api.StallIdleEntry, a.ID, "tt team queue scope --task "+f.task.ID+" --entry "+a.ID)
		})
	}
}

// w2: a matrix wait since more than a minute after the report's observedAt
// is saved as observedAt, and a repeat of the request returns that saved
// receipt; a since within the minute is saved as sent.
func TestActivityMatrixWaitFutureSinceClamped(t *testing.T) {
	f, _, _, _, lead, _ := idleTeam(t)
	now := f.s.now()
	report := func(key string, since time.Time) api.AgentActivity {
		t.Helper()
		saved, err := f.s.ReportActivity(context.Background(), f.task.ID, lead.ID, api.ActivityReport{RequestID: key, RunID: lead.RunID, Activity: api.AgentActivity{State: "idle", ObservedAt: now, MatrixWait: &api.MatrixWait{Role: api.MatrixWaitRunning, Since: since}}})
		if err != nil {
			t.Fatal(err)
		}
		var payload string
		if err := f.s.db.QueryRow(`SELECT payload FROM agent_activity WHERE agent_id=? AND run_id=?`, lead.ID, lead.RunID).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		var stored api.AgentActivity
		if err := json.Unmarshal([]byte(payload), &stored); err != nil {
			t.Fatal(err)
		}
		if !api.SameMatrixWait(saved.MatrixWait, stored.MatrixWait) {
			t.Fatalf("returned %+v, stored %+v", saved.MatrixWait, stored.MatrixWait)
		}
		return saved
	}
	if got := report("future-since", now.Add(2*time.Hour)); !got.MatrixWait.Since.Equal(now) {
		t.Fatalf("future since saved as %s, want %s", got.MatrixWait.Since, now)
	}
	if got := report("future-since", now.Add(2*time.Hour)); !got.MatrixWait.Since.Equal(now) {
		t.Fatalf("repeat returned since %s, want the saved %s", got.MatrixWait.Since, now)
	}
	if got := report("skewed-since", now.Add(time.Minute)); !got.MatrixWait.Since.Equal(now.Add(time.Minute)) {
		t.Fatalf("since within the skew saved as %s", got.MatrixWait.Since)
	}
}

// w2: a future since cannot outlive the bound: one clamped on save, and one
// saved before the clamp, both stop counting the bound after observedAt.
func TestQueueStallFutureMatrixWaitSinceBounded(t *testing.T) {
	for name, save := range map[string]func(*choresQueue, api.Agent) error{
		"clamped on save": func(f *choresQueue, lead api.Agent) error {
			_, err := f.report(t, lead, &api.MatrixWait{Role: api.MatrixWaitRunning, Since: f.s.now().Add(2 * time.Hour)})
			return err
		},
		"saved before the clamp": func(f *choresQueue, lead api.Agent) error {
			payload := fmt.Sprintf(`{"state":"idle","observedAt":%q,"matrixWait":{"role":"running","since":%q}}`, ts(f.s.now()), ts(f.s.now().Add(10*time.Hour)))
			_, err := f.s.db.Exec(`UPDATE agent_activity SET observed_at=?,payload=? WHERE agent_id=? AND run_id=?`, ts(f.s.now()), payload, lead.ID, lead.RunID)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, advance, a, b, lead, _ := idleTeam(t)
			if err := save(f, lead); err != nil {
				t.Fatal(err)
			}
			advance(defaultQueueMatrixWaitBound - time.Minute)
			assertNoStall(t, f, b.ID, "a wait inside the bound from its report")
			advance(2 * time.Minute)
			assertStall(t, f, b.ID, api.StallIdleEntry, a.ID)
		})
	}
}

// waitPause is a pathless wait's reason: a requested pause that shares no path.
const waitPause = "a quiet host while the predecessor's release runs go-test"

// wi_b787a95c1757f554 h1: the owner or a live handler records a wait that
// names a reason instead of paths. Neither, both, a long or multi-line
// reason, and a lead are refused and store nothing; an identical repeat
// changes nothing and another reason on the same pair is a conflict.
func TestTeamQueueWaitPathlessSetAndRefusals(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	for name, c := range map[string]struct {
		edit func(*api.TeamQueueRequest)
		kind error
		text string
	}{
		"neither a path nor a reason": {func(r *api.TeamQueueRequest) { r.WaitReason = "" }, api.ErrInvalid, "a wait needs at least one path, or a reason for a pause that shares no path"},
		"a reason of only spaces":     {func(r *api.TeamQueueRequest) { r.WaitReason = "   " }, api.ErrInvalid, "at least one path, or a reason"},
		"both paths and a reason":     {func(r *api.TeamQueueRequest) { r.WaitPaths = []string{waitPath} }, api.ErrInvalid, "a wait names shared paths or a reason, not both"},
		"a reason over 500 bytes":     {func(r *api.TeamQueueRequest) { r.WaitReason = strings.Repeat("x", 501) }, api.ErrInvalid, "a wait reason is one line of at most 500 bytes"},
		"a reason of two lines":       {func(r *api.TeamQueueRequest) { r.WaitReason = "quiet host\nfor a release" }, api.ErrInvalid, "one line"},
		"an item lead":                {func(r *api.TeamQueueRequest) { r.LeadAgentID, r.LeadRunID = f.lead.ID, f.lead.RunID }, api.ErrConflict, "only the owner or a database handler"},
	} {
		req := f.setPause(api.TeamQueueWaitReleased, waitPause)
		c.edit(&req)
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req); !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.text) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var rows int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("refused waits stored %d rows %v", rows, err)
	}

	req := f.setPause(api.TeamQueueWaitReleased, "  "+waitPause+" ")
	req.HandlerAgentID, req.HandlerRunID = f.handler.ID, f.handler.RunID
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req)
	if err != nil || len(q.Waits) != 1 {
		t.Fatalf("handler pathless set %+v %v", q, err)
	}
	w := q.Waits[0]
	if w.Paths == nil || len(w.Paths) != 0 || w.Reason != waitPause || w.Until != api.TeamQueueWaitReleased || w.State != api.TeamQueueWaitWaiting || w.OnItemID != f.items[0].ID {
		t.Fatalf("wait %+v", w)
	}
	var pathsJSON, reason, by, setAt string
	if err := f.s.db.QueryRow(`SELECT paths_json,reason,set_by,set_at FROM team_queue_waits`).Scan(&pathsJSON, &reason, &by, &setAt); err != nil || pathsJSON != "[]" || reason != waitPause || by != f.handler.ID {
		t.Fatalf("row %q %q %q %v", pathsJSON, reason, by, err)
	}
	sentence := fmt.Sprintf("waits on %s for %s until released", f.items[0].ID, waitPause)
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) || listed.Revision != f.waiting.Revision {
		t.Fatalf("listed %+v reason %q", listed.Waits, listed.BlockReason)
	}
	f.clock = f.clock.Add(time.Minute)
	if again, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitReleased, waitPause)); err != nil || len(again.Waits) != 1 || again.Waits[0].SetAt != setAt {
		t.Fatalf("identical repeat changed the wait: %+v %v", again.Waits, err)
	}
	clearCommand := fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on %s", f.task.ID, f.waiting.ID, f.pred.ID)
	for name, other := range map[string]api.TeamQueueRequest{
		"another reason":    f.setPause(api.TeamQueueWaitReleased, "another pause"),
		"another condition": f.setPause(api.TeamQueueWaitAccepted, waitPause),
		"paths instead":     f.setRequest(api.TeamQueueWaitReleased),
	} {
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, other); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), clearCommand) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// wi_b787a95c1757f554 h2, h3: a pathless wait on a predecessor's release
// tells the waiting lead exactly once when the release job is released,
// naming the reason where a path wait names its paths.
func TestTeamQueueWaitPathlessReleasedNotifiesOnce(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitReleased, waitPause)); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'verified',1,'{}')`, f.task.ID, api.NewID("rel"), f.pred.ID)
	before := f.messageCount(t)
	if steps := f.sweep(t); len(steps) != 0 || f.messageCount(t) != before {
		t.Fatalf("steps while the release runs: %v", steps)
	}
	f.clock = f.clock.Add(time.Minute)
	f.meet(t, api.TeamQueueWaitReleased)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("steps at the release: %v", steps)
	}
	got := f.notices(t, f.lead, queueWaitMetSubject)
	if len(got) != 1 {
		t.Fatalf("%d notices to the lead", len(got))
	}
	text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
	for _, want := range []string{f.items[0].ID, f.pred.ID, "until it was released", "released commit " + waitReleased, "Paused for: " + waitPause + ".", "Resume the paused work."} {
		if !strings.Contains(text, want) {
			t.Fatalf("notice lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "Paths now free") || strings.Contains(text, "these paths") {
		t.Fatalf("a pathless notice names paths: %s", text)
	}
	if refs["activity"] != "queue_wait" || refs["condition"] != api.TeamQueueWaitReleased || refs["commit"] != waitReleased || refs["predecessorEntry"] != f.pred.ID {
		t.Fatalf("refs %v", refs)
	}
	sentence := fmt.Sprintf("wait on %s met (released, commit %s): resume the work paused for %s", f.items[0].ID, waitReleased, waitPause)
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].State != api.TeamQueueWaitMet || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) {
		t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
	}
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(30 * time.Second)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("sweep %d repeated: %v", i, steps)
		}
	}
	f.reopen(t)
	f.clock = f.clock.Add(30 * time.Second)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("sweep after reopen repeated: %v", steps)
	}
	if got := f.notices(t, f.lead, queueWaitMetSubject); len(got) != 1 {
		t.Fatalf("%d notices to the lead after more sweeps and a reopen", len(got))
	}
}

// wi_b787a95c1757f554 h2: a met pathless wait whose team stays idle is
// reported once to the owner helper and the handler, and a pathless wait
// whose predecessor can no longer meet it is reported once to the handler,
// each naming the reason.
func TestTeamQueueWaitPathlessOverdueAndOrphaned(t *testing.T) {
	t.Run("overdue", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		helper := f.helper(t)
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitReleased, waitPause)); err != nil {
			t.Fatal(err)
		}
		f.meet(t, api.TeamQueueWaitReleased)
		f.sweep(t)
		f.clock = f.clock.Add(queueWaitIdleBound())
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
			t.Fatalf("at the bound: %v", steps)
		}
		for _, to := range []api.Agent{helper, f.handler} {
			got := f.notices(t, to, queueWaitOverdueSubject)
			if len(got) != 1 {
				t.Fatalf("%d overdue notices to %s", len(got), to.Name)
			}
			text := got[0].Envelope.Body.Text
			if !strings.Contains(text, "Paused for: "+waitPause+".") || strings.Contains(text, "Paths free") || !strings.Contains(text, f.waiting.ID) {
				t.Fatalf("overdue notice %s", text)
			}
		}
		for i := 0; i < 3; i++ {
			f.clock = f.clock.Add(time.Minute)
			if steps := f.sweep(t); len(steps) != 0 {
				t.Fatalf("sweep %d reported again: %v", i, steps)
			}
		}
	})
	t.Run("orphaned", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitReleased, waitPause)); err != nil {
			t.Fatal(err)
		}
		f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-orphaned" {
			t.Fatalf("steps %v", steps)
		}
		got := f.notices(t, f.handler, queueWaitOrphanedSubject)
		if len(got) != 1 {
			t.Fatalf("%d notices to the handler", len(got))
		}
		text := got[0].Envelope.Body.Text
		for _, want := range []string{"for " + waitPause + " until it is released", "the predecessor entry finished without a release job", "--owns PATH|--reason TEXT --until"} {
			if !strings.Contains(text, want) {
				t.Fatalf("handler notice lacks %q: %s", want, text)
			}
		}
		if got := f.notices(t, f.lead, queueWaitMetSubject); len(got) != 0 {
			t.Fatalf("the lead was told of an orphaned wait")
		}
		sentence := fmt.Sprintf("wait on %s needs a handler decision: the predecessor entry finished without a release job", f.items[0].ID)
		if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence {
			t.Fatalf("listed %+v", listed.Waits)
		}
		f.clock = f.clock.Add(time.Minute)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("reported again: %v", steps)
		}
	})
}

// wi_b787a95c1757f554 h3: a pathless wait clears like a path wait, and the
// pair can then be set again with another reason or with paths.
func TestTeamQueueWaitPathlessSetClearRoundTrip(t *testing.T) {
	f := newWaitFixture(t)
	if q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitDone, waitPause)); err != nil || len(q.Waits) != 1 {
		t.Fatalf("set %+v %v", q, err)
	}
	if q := f.clear(t); len(q.Waits) != 0 {
		t.Fatalf("clear result still waits: %+v", q.Waits)
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 0 || strings.Contains(listed.BlockReason, "waits on") {
		t.Fatalf("cleared wait still listed: %+v %q", listed.Waits, listed.BlockReason)
	}
	var state, reason string
	if err := f.s.db.QueryRow(`SELECT state,reason FROM team_queue_waits`).Scan(&state, &reason); err != nil || state != api.TeamQueueWaitCleared || reason != "sequencing changed" {
		t.Fatalf("cleared row %s %q %v", state, reason, err)
	}
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitAccepted, "another pause"))
	if err != nil || len(q.Waits) != 1 || q.Waits[0].Reason != "another pause" || q.Waits[0].Until != api.TeamQueueWaitAccepted {
		t.Fatalf("set after clear %+v %v", q.Waits, err)
	}
	f.clear(t)
	if q := f.set(t, api.TeamQueueWaitAccepted); len(q.Waits) != 1 || len(q.Waits[0].Paths) != 1 || q.Waits[0].Reason != "" {
		t.Fatalf("path wait after a pathless one: %+v", q.Waits)
	}
}

// wi_b787a95c1757f554 h2: a 500-byte reason is cut in the listing sentence
// to the path list's bound on a rune boundary, so BlockReason stays small;
// the wait's Reason keeps the whole text.
func TestTeamQueueWaitPathlessSentenceIsBounded(t *testing.T) {
	f := newWaitFixture(t)
	long := "a" + strings.Repeat("é", 249) + "a"
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitAccepted, long)); err != nil {
		t.Fatal(err)
	}
	listed := f.waitingEntry(t)
	if len(listed.Waits) != 1 || listed.Waits[0].Reason != long {
		t.Fatalf("listed %+v", listed.Waits)
	}
	text := listed.Waits[0].Text()
	if len(text) > 600 || !utf8.ValidString(text) || !strings.HasSuffix(text, "... until accepted") || !strings.HasSuffix(listed.BlockReason, text) {
		t.Fatalf("sentence %d bytes: %q", len(text), text)
	}
}

// waitGate is a handler-gated pause reason like incident I-50483's: a
// physical host wait whose start needs the handler's explicit resume.
const waitGate = "matrix host held by another run; start only on the database handler's explicit resume after its host, ledger and plan checks"

// setGated is a wait with resume handler: pathless with a reason, or on paths.
func (f *waitFixture) setGated(t *testing.T, until, reason string, paths ...string) api.TeamQueueEntry {
	t.Helper()
	req := f.setPause(until, reason)
	if len(paths) > 0 {
		req = f.setRequest(until, paths...)
	}
	req.WaitResume = api.TeamQueueWaitResumeHandler
	req.HandlerAgentID, req.HandlerRunID = f.handler.ID, f.handler.RunID
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req)
	if err != nil {
		t.Fatalf("gated wait set: %v", err)
	}
	return q
}

func (f *waitFixture) resume(t *testing.T) string {
	t.Helper()
	var resume string
	if err := f.s.db.QueryRow(`SELECT resume FROM team_queue_waits WHERE task_id=? AND entry_id=? AND on_entry_id=?`, f.task.ID, f.waiting.ID, f.on).Scan(&resume); err != nil {
		t.Fatal(err)
	}
	return resume
}

// wi_99ce2fa485c23648 a1: resume handler is a typed field of the wait. The
// owner or a live handler stores it and the listing shows it; an omitted
// resume is automatic and left out of the JSON. Any other value, a resume on
// clear and an item lead are refused; an identical repeat changes nothing
// and a different resume on the same pair is a conflict naming wait clear.
func TestQueueWaitHandlerResumeSetAndRefusals(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	for name, c := range map[string]struct {
		edit func(*api.TeamQueueRequest)
		kind error
		text string
	}{
		"an unknown resume": {func(r *api.TeamQueueRequest) { r.WaitResume = "manual" }, api.ErrInvalid, "a wait's resume is handler, or omitted for an automatic resume"},
		"a resume in caps":  {func(r *api.TeamQueueRequest) { r.WaitResume = "Handler" }, api.ErrInvalid, "a wait's resume is handler"},
		"an item lead":      {func(r *api.TeamQueueRequest) { r.LeadAgentID, r.LeadRunID = f.lead.ID, f.lead.RunID }, api.ErrConflict, "only the owner or a database handler"},
	} {
		req := f.setPause(api.TeamQueueWaitAccepted, waitGate)
		req.WaitResume = api.TeamQueueWaitResumeHandler
		c.edit(&req)
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req); !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.text) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var rows int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("refused waits stored %d rows %v", rows, err)
	}

	q := f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
	if len(q.Waits) != 1 || q.Waits[0].Resume != api.TeamQueueWaitResumeHandler || q.Waits[0].Reason != waitGate {
		t.Fatalf("gated set %+v", q.Waits)
	}
	var by, setAt string
	if err := f.s.db.QueryRow(`SELECT set_by,set_at FROM team_queue_waits`).Scan(&by, &setAt); err != nil || by != f.handler.ID || f.resume(t) != api.TeamQueueWaitResumeHandler {
		t.Fatalf("row by %q resume %q %v", by, f.resume(t), err)
	}
	listed := f.waitingEntry(t)
	encoded, _ := json.Marshal(listed.Waits)
	sentence := fmt.Sprintf("waits on %s for %s until accepted, then a handler resume", f.items[0].ID, waitGate)
	if len(listed.Waits) != 1 || listed.Waits[0].Resume != api.TeamQueueWaitResumeHandler || !strings.Contains(string(encoded), `"resume":"handler"`) ||
		listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) {
		t.Fatalf("listed %s %q", encoded, listed.BlockReason)
	}

	// The owner repeats the identical wait: nothing changes.
	f.clock = f.clock.Add(time.Minute)
	same := f.setPause(api.TeamQueueWaitAccepted, waitGate)
	same.WaitResume = api.TeamQueueWaitResumeHandler
	if again, err := f.s.TeamQueueAction(f.ctx, f.task.ID, same); err != nil || len(again.Waits) != 1 || again.Waits[0].SetAt != setAt || again.Waits[0].Resume != api.TeamQueueWaitResumeHandler {
		t.Fatalf("identical repeat changed the wait: %+v %v", again.Waits, err)
	}
	// The same pair as an automatic wait is a different wait.
	clearCommand := fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on %s", f.task.ID, f.waiting.ID, f.pred.ID)
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitAccepted, waitGate)); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), clearCommand) {
		t.Fatalf("an automatic repeat of a gated wait: %v", err)
	}
	if f.resume(t) != api.TeamQueueWaitResumeHandler {
		t.Fatalf("a refused repeat changed the resume to %q", f.resume(t))
	}
	// wait clear takes no resume.
	clearResume := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID, WaitResume: api.TeamQueueWaitResumeHandler}
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, clearResume); !errors.Is(err, api.ErrInvalid) || !strings.Contains(err.Error(), "no resume") {
		t.Fatalf("clear with a resume: %v", err)
	}
	if f.state(t) != api.TeamQueueWaitWaiting {
		t.Fatalf("a refused clear changed the state to %s", f.state(t))
	}
	f.clear(t)

	// An omitted resume is automatic: stored empty and left out of the JSON.
	if q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, f.setPause(api.TeamQueueWaitAccepted, waitGate)); err != nil || len(q.Waits) != 1 || q.Waits[0].Resume != "" {
		t.Fatalf("automatic set %+v %v", q, err)
	}
	listed = f.waitingEntry(t)
	encoded, _ = json.Marshal(listed.Waits)
	if f.resume(t) != "" || strings.Contains(string(encoded), `"resume"`) || listed.Waits[0].Text() != fmt.Sprintf("waits on %s for %s until accepted", f.items[0].ID, waitGate) {
		t.Fatalf("automatic wait %q %s", f.resume(t), encoded)
	}
	// The same pair as a gated wait is again a conflict.
	gated := f.setPause(api.TeamQueueWaitAccepted, waitGate)
	gated.WaitResume = api.TeamQueueWaitResumeHandler
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, gated); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), clearCommand) {
		t.Fatalf("a gated repeat of an automatic wait: %v", err)
	}
}

// wi_99ce2fa485c23648 a2, incident I-50483 reproduced: a pathless wait until
// accepted whose team must wait for the handler's explicit resume. Once the
// predecessor is accepted the lead alone gets exactly one notice that names
// the condition, the whole reason and the outstanding handler resume, and
// never says to resume the paused work. More sweeps and a reopen post nothing.
func TestQueueWaitHandlerResumeMetNamesTheGate(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
	before := f.messageCount(t)
	if steps := f.sweep(t); len(steps) != 0 || f.messageCount(t) != before {
		t.Fatalf("steps before acceptance: %v", steps)
	}
	f.clock = f.clock.Add(time.Minute)
	f.meet(t, api.TeamQueueWaitAccepted)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("steps at acceptance: %v", steps)
	}
	// The lead's notice and the handler's (wi_ec424e58eb611c2b h5).
	if posted := f.messageCount(t) - before; posted != 2 || len(f.notices(t, f.handler, queueWaitHandlerMetSubject)) != 1 {
		t.Fatalf("%d messages posted at acceptance", posted)
	}
	if got := f.notices(t, f.lead, queueWaitMetSubject); len(got) != 0 {
		t.Fatalf("a gated wait sent the automatic notice: %s", got[0].Envelope.Body.Text)
	}
	got := f.notices(t, f.lead, queueWaitGatedSubject)
	if len(got) != 1 {
		t.Fatalf("%d gated notices to the lead", len(got))
	}
	text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
	for _, want := range []string{f.waiting.ID, f.items[1].ID, f.items[0].ID, f.pred.ID, "until it was accepted", "That condition is now met", "accepted commit " + waitAccepted,
		"Paused for: " + waitGate + ".", "needs an explicit resume from the database handler", "do not start on this notice"} {
		if !strings.Contains(text, want) {
			t.Fatalf("notice lacks %q: %s", want, text)
		}
	}
	for _, unwanted := range []string{"Resume the paused work", queueWaitMetSubject, "Paths now free"} {
		if strings.Contains(text, unwanted) {
			t.Fatalf("notice says %q: %s", unwanted, text)
		}
	}
	if refs["resume"] != api.TeamQueueWaitResumeHandler || refs["activity"] != "queue_wait" || refs["condition"] != api.TeamQueueWaitAccepted || refs["commit"] != waitAccepted ||
		refs["entry"] != f.waiting.ID || refs["predecessorEntry"] != f.pred.ID {
		t.Fatalf("refs %v", refs)
	}
	sentence := fmt.Sprintf("wait on %s met (accepted, commit %s): still paused for %s until the database handler resumes it", f.items[0].ID, waitAccepted, waitGate)
	listed := f.waitingEntry(t)
	if len(listed.Waits) != 1 || listed.Waits[0].State != api.TeamQueueWaitMet || listed.Waits[0].NoticeSeq != got[0].Seq || listed.Waits[0].Resume != api.TeamQueueWaitResumeHandler ||
		listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) || strings.Contains(listed.BlockReason, "resume the work paused") {
		t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
	}
	after := f.messageCount(t)
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(30 * time.Second)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("sweep %d repeated: %v", i, steps)
		}
	}
	f.reopen(t)
	f.clock = f.clock.Add(30 * time.Second)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("sweep after reopen repeated: %v", steps)
	}
	if got := f.notices(t, f.lead, queueWaitGatedSubject); len(got) != 1 || f.messageCount(t) != after {
		t.Fatalf("%d gated notices and %d more messages after sweeps and a reopen", len(got), f.messageCount(t)-after)
	}
}

// wi_99ce2fa485c23648 a2: a gated wait on paths gets one notice naming the
// free paths and the handler resume, with the rebase only after that resume,
// and it fits the envelope with many paths.
func TestQueueWaitHandlerResumePathWaitNamesTheGate(t *testing.T) {
	var many []string
	for i := 0; i < 200; i++ {
		many = append(many, fmt.Sprintf("hub/internal/store/a_rather_long_generated_file_name_%03d_test.go", i))
	}
	for _, c := range []struct {
		name, until, shown, then string
		paths                    []string
	}{
		{"released", api.TeamQueueWaitReleased, "released commit " + waitReleased, "Once the handler resumes this team, rebase onto that commit before editing these paths.", []string{waitPath}},
		{"done without a commit", api.TeamQueueWaitDone, "Commit: none recorded", "Once the handler resumes this team, rebase onto the integrated branch before editing these paths.", []string{waitPath}},
		{"many paths", api.TeamQueueWaitAccepted, "accepted commit " + waitAccepted, "Once the handler resumes this team, rebase onto that commit before editing these paths.", many},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			f.setGated(t, c.until, "", c.paths...)
			f.meet(t, c.until)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
				t.Fatalf("steps %v", steps)
			}
			got := f.notices(t, f.lead, queueWaitGatedSubject)
			if len(got) != 1 || len(f.notices(t, f.lead, queueWaitMetSubject)) != 0 {
				t.Fatalf("%d gated notices", len(got))
			}
			text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
			for _, want := range []string{c.shown, "Paths now free: " + c.paths[0], "needs an explicit resume from the database handler: do not start on this notice", c.then} {
				if !strings.Contains(text, want) {
					t.Fatalf("notice lacks %q: %s", want, text)
				}
			}
			// No unconditional rebase: the only rebase follows the resume.
			if strings.Count(text, "ebase") != 1 || strings.Contains(text, "Resume the paused work") || len(text) > api.MaxEnvelopeBodyBytes || refs["resume"] != api.TeamQueueWaitResumeHandler {
				t.Fatalf("notice %d bytes %v: %s", len(text), refs, text)
			}
			listed := f.waitingEntry(t)
			if len(listed.Waits) != 1 || !strings.Contains(listed.Waits[0].Text(), "): the database handler resumes the team before it edits "+c.paths[0]) || strings.Contains(listed.BlockReason, "rebase before editing") {
				t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
			}
			for i := 0; i < 3; i++ {
				f.clock = f.clock.Add(30 * time.Second)
				if steps := f.sweep(t); len(steps) != 0 {
					t.Fatalf("sweep %d repeated: %v", i, steps)
				}
			}
		})
	}
}

// wi_99ce2fa485c23648 a3: a gated met wait whose team stays idle is reported
// once to the owner helper and once to the handler, naming the handler
// resume still owed rather than asking them to wake the lead. The met record
// holds the condition only. wi_01c344b8a065887f a1: the report leaves the
// wait met and listed; only the handler's clear closes it.
func TestQueueWaitHandlerResumeOverdueNamesTheGate(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
	f.meet(t, api.TeamQueueWaitAccepted)
	if steps := f.sweep(t); len(steps) != 1 {
		t.Fatalf("steps at acceptance: %v", steps)
	}
	var metAt, metCommit string
	if err := f.s.db.QueryRow(`SELECT met_at,met_commit FROM team_queue_waits`).Scan(&metAt, &metCommit); err != nil || metAt != ts(f.clock) || metCommit != waitAccepted || f.state(t) != api.TeamQueueWaitMet {
		t.Fatalf("met record %q %q %s %v", metAt, metCommit, f.state(t), err)
	}
	f.clock = f.clock.Add(queueWaitIdleBound())
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at the bound: %v", steps)
	}
	notice := f.notices(t, f.lead, queueWaitGatedSubject)[0]
	for _, to := range []api.Agent{helper, f.handler} {
		if got := f.notices(t, to, queueWaitOverdueSubject); len(got) != 0 {
			t.Fatalf("a gated wait sent %s the idle report", to.Name)
		}
		got := f.notices(t, to, queueWaitGateSubject)
		if len(got) != 1 {
			t.Fatalf("%d overdue notices to %s", len(got), to.Name)
		}
		text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
		for _, want := range []string{f.waiting.ID, "Paused for: " + waitGate + ".", "this wait needs the database handler's explicit resume", "send the resume to the waiting lead, or clear the wait", "Nothing was restarted or signalled."} {
			if !strings.Contains(text, want) {
				t.Fatalf("overdue notice lacks %q: %s", want, text)
			}
		}
		if strings.Contains(text, "wake or message the waiting lead") || refs["resume"] != api.TeamQueueWaitResumeHandler || refs["notice"] != fmt.Sprint(notice.Seq) {
			t.Fatalf("overdue notice %v: %s", refs, text)
		}
	}
	if got := f.notices(t, f.lead, queueWaitGateSubject); len(got) != 0 {
		t.Fatalf("the waiting lead got the overdue report")
	}
	sentence := fmt.Sprintf("wait on %s met (accepted, commit %s): still paused for %s until the database handler resumes it", f.items[0].ID, waitAccepted, waitGate)
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(time.Minute)
		if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitMet {
			t.Fatalf("sweep %d reported again: %v, state %s", i, steps, f.state(t))
		}
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) {
		t.Fatalf("after the report the gate is not listed: %+v %q", listed.Waits, listed.BlockReason)
	}
}

// wi_99ce2fa485c23648 a4: a store whose wait table predates resume gains the
// column with an empty default on open, its waiting row is swept as an
// automatic wait, and a second open changes nothing.
func TestQueueWaitResumeColumnMigrates(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	old := strings.Replace(teamQueueWaitsSQL, "\n resume TEXT NOT NULL DEFAULT '' CHECK(resume IN ('','handler')),", "", 1)
	if old == teamQueueWaitsSQL {
		t.Fatal("the old table text still has resume")
	}
	columns := func() int {
		t.Helper()
		var n int
		if err := f.s.db.QueryRow(`SELECT count(*) FROM pragma_table_info('team_queue_waits') WHERE name='resume'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	f.exec(t, `DROP TABLE team_queue_waits`)
	f.exec(t, old)
	if columns() != 0 {
		t.Fatal("the old table has resume")
	}
	f.exec(t, `INSERT INTO team_queue_waits(task_id,entry_id,item_id,on_entry_id,on_item_id,paths_json,until,state,set_by,set_at,reason) VALUES(?,?,?,?,?,'[]','accepted','waiting','owner',?,?)`,
		f.task.ID, f.waiting.ID, f.items[1].ID, f.pred.ID, f.items[0].ID, ts(f.clock), waitPause)
	f.reopen(t)
	if columns() != 1 || f.resume(t) != "" {
		t.Fatalf("migrated %d resume columns, resume %q", columns(), f.resume(t))
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Resume != "" || listed.Waits[0].Reason != waitPause {
		t.Fatalf("listed %+v", listed.Waits)
	}
	f.meet(t, api.TeamQueueWaitAccepted)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
		t.Fatalf("steps %v", steps)
	}
	got := f.notices(t, f.lead, queueWaitMetSubject)
	if len(got) != 1 || !strings.HasSuffix(got[0].Envelope.Body.Text, "Paused for: "+waitPause+". Resume the paused work.") || len(f.notices(t, f.lead, queueWaitGatedSubject)) != 0 {
		t.Fatalf("notices %+v", got)
	}
	f.reopen(t)
	if columns() != 1 || f.state(t) != api.TeamQueueWaitMet {
		t.Fatalf("second open: %d resume columns, state %s", columns(), f.state(t))
	}
}

// wi_99ce2fa485c23648 review 50961 f2: team activity after a gated met
// notice never ends the wait as resumed. It stays met with its gate sentence
// and no further notice until the handler clears it. wi_01c344b8a065887f a1
// (review 50984 f3): past the bound the gate gets its one overdue report
// whether the team posted or only worked, and the wait stays met.
func TestQueueWaitHandlerResumeActivityKeepsTheGate(t *testing.T) {
	for name, c := range map[string]struct {
		act     func(*testing.T, *waitFixture)
		overdue int
	}{
		"a member posts": {func(t *testing.T, f *waitFixture) {
			if _, err := f.s.PostMessage(f.ctx, f.task.ID, api.PostMessageRequest{AgentID: f.member.ID, Text: "condition seen, waiting for the handler", RequestID: api.NewID("req")}, f.by); err != nil {
				t.Fatal(err)
			}
		}, 1},
		"a member is working": {func(t *testing.T, f *waitFixture) {
			f.exec(t, `UPDATE agents SET status='running' WHERE id=?`, f.lead.ID)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
			f.meet(t, api.TeamQueueWaitAccepted)
			if steps := f.sweep(t); len(steps) != 1 {
				t.Fatalf("steps at acceptance: %v", steps)
			}
			f.clock = f.clock.Add(time.Minute)
			c.act(t, f)
			after := f.messageCount(t)
			sentence := fmt.Sprintf("wait on %s met (accepted, commit %s): still paused for %s until the database handler resumes it", f.items[0].ID, waitAccepted, waitGate)
			for i := 0; i < 3; i++ {
				f.clock = f.clock.Add(30 * time.Second)
				if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitMet {
					t.Fatalf("sweep %d after activity: %v, state %s", i, steps, f.state(t))
				}
			}
			listed := f.waitingEntry(t)
			if len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) || f.messageCount(t) != after {
				t.Fatalf("listed %+v %q, %d more messages", listed.Waits, listed.BlockReason, f.messageCount(t)-after)
			}
			// Idle again, long past the bound.
			f.exec(t, `UPDATE agents SET status='done' WHERE id=?`, f.lead.ID)
			f.clock = f.clock.Add(time.Hour)
			f.sweep(t)
			for _, to := range []api.Agent{helper, f.handler} {
				got := f.notices(t, to, queueWaitGateSubject)
				if len(got) != c.overdue || (c.overdue == 1 && !strings.Contains(got[0].Envelope.Body.Text, "this wait needs the database handler's explicit resume")) {
					t.Fatalf("%d overdue notices to %s, want %d", len(got), to.Name, c.overdue)
				}
			}
			if f.state(t) != api.TeamQueueWaitMet {
				t.Fatalf("a reported gated wait left met: %s", f.state(t))
			}
			if n := len(f.notices(t, f.lead, queueWaitGatedSubject)) + len(f.notices(t, f.lead, queueWaitMetSubject)); n != 1 {
				t.Fatalf("%d wait notices to the lead", n)
			}
			// The handler ends the wait with wait clear, alongside its resume.
			clear := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID, WaitReason: "handler resumed the team",
				HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}
			if q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, clear); err != nil || len(q.Waits) != 0 || f.state(t) != api.TeamQueueWaitCleared {
				t.Fatalf("handler clear %+v %v, state %s", q.Waits, err, f.state(t))
			}
			if listed := f.waitingEntry(t); len(listed.Waits) != 0 || strings.Contains(listed.BlockReason, "handler resumes") {
				t.Fatalf("cleared gate still listed: %+v %q", listed.Waits, listed.BlockReason)
			}
			cleared := f.messageCount(t)
			f.clock = f.clock.Add(time.Minute)
			if steps := f.sweep(t); len(steps) != 0 || f.messageCount(t) != cleared {
				t.Fatalf("sweep after clear: %v", steps)
			}
		})
	}
}

// releaseJob records a release job of the predecessor entry for item 0 in
// state with record fields, as the release path leaves it, and returns its ID.
func (f *waitFixture) releaseJob(t *testing.T, state string, fields map[string]any) string {
	t.Helper()
	id := api.NewID("rel")
	record := map[string]any{"id": id, "taskId": f.task.ID, "entryId": f.pred.ID, "itemId": f.items[0].ID, "state": state, "generation": 1, "commit": waitAccepted}
	for k, v := range fields {
		record[k] = v
	}
	encoded, _ := json.Marshal(record)
	f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,?,1,?)`, f.task.ID, id, f.pred.ID, state, string(encoded))
	return id
}

// jobState moves a release job, record and row together.
func (f *waitFixture) jobState(t *testing.T, id, state string, fields map[string]any) {
	t.Helper()
	var raw string
	if err := f.s.db.QueryRow(`SELECT record_json FROM release_jobs WHERE task_id=? AND id=?`, f.task.ID, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	record := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatal(err)
	}
	record["state"] = state
	for k, v := range fields {
		record[k] = v
	}
	encoded, _ := json.Marshal(record)
	f.exec(t, `UPDATE release_jobs SET state=?,record_json=? WHERE task_id=? AND id=?`, state, string(encoded), f.task.ID, id)
}

// setOn records a pathless wait on a release job or on host admission.
func (f *waitFixture) setOn(t *testing.T, on, until, resume string) api.TeamQueueEntry {
	t.Helper()
	req := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.waiting.ID, WaitOnEntryID: on, WaitUntil: until, WaitReason: waitPause, WaitResume: resume,
		HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}
	q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req)
	if err != nil {
		t.Fatalf("wait set on %s: %v", on, err)
	}
	f.on = on
	return q
}

// wi_01c344b8a065887f a1 (review 50984 f3): a gated met wait whose team
// posts and works after the met notice, or stays idle, gets exactly one
// overdue report to the owner helper and the handler at met_at plus the
// bound, naming the gate. It is never ended as resumed or closed as overdue:
// it stays met and listed through later sweeps and a reopen, and only the
// handler's wait clear closes it.
func TestQueueWaitHandlerGateOverdueWhileTeamActive(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run(fmt.Sprintf("active=%v", active), func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
			f.meet(t, api.TeamQueueWaitAccepted)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
				t.Fatalf("steps at acceptance: %v", steps)
			}
			metAt := f.clock
			notice := f.notices(t, f.lead, queueWaitGatedSubject)[0]
			sentence := fmt.Sprintf("wait on %s met (accepted, commit %s): still paused for %s until the database handler resumes it", f.items[0].ID, waitAccepted, waitGate)
			// Before the bound, posts and work change nothing.
			for f.clock.Add(2 * time.Minute).Before(metAt.Add(queueWaitIdleBound())) {
				f.clock = f.clock.Add(2 * time.Minute)
				if active {
					if _, err := f.s.PostMessage(f.ctx, f.task.ID, api.PostMessageRequest{AgentID: f.member.ID, Text: "still waiting for the handler's resume", RequestID: api.NewID("req")}, f.by); err != nil {
						t.Fatal(err)
					}
					f.exec(t, `UPDATE agents SET status='running' WHERE id=?`, f.lead.ID)
				}
				if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitMet {
					t.Fatalf("before the bound: %v, state %s", steps, f.state(t))
				}
			}
			f.clock = metAt.Add(queueWaitIdleBound())
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
				t.Fatalf("at the bound: %v", steps)
			}
			for _, to := range []api.Agent{helper, f.handler} {
				got := f.notices(t, to, queueWaitGateSubject)
				if len(got) != 1 || len(f.notices(t, to, queueWaitOverdueSubject)) != 0 {
					t.Fatalf("%d gate reports to %s", len(got), to.Name)
				}
				text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
				for _, want := range []string{f.waiting.ID, f.items[0].ID, f.pred.ID, fmt.Sprintf("told in message %d at %s", notice.Seq, ts(metAt)), "the database handler has not resumed the team or cleared the wait",
					"Paused for: " + waitGate + ".", "this wait needs the database handler's explicit resume", "send the resume to the waiting lead, or clear the wait",
					fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on %s", f.task.ID, f.waiting.ID, f.pred.ID), "only that clear ends this wait", "Nothing was restarted or signalled."} {
					if !strings.Contains(text, want) {
						t.Fatalf("gate report lacks %q: %s", want, text)
					}
				}
				if strings.Contains(text, "idle") || refs["resume"] != api.TeamQueueWaitResumeHandler || refs["notice"] != fmt.Sprint(notice.Seq) || refs["activity"] != "queue_wait_gate" {
					t.Fatalf("gate report %v: %s", refs, text)
				}
			}
			after := f.messageCount(t)
			for i := 0; i < 3; i++ {
				f.clock = f.clock.Add(10 * time.Minute)
				if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitMet {
					t.Fatalf("sweep %d after the report: %v, state %s", i, steps, f.state(t))
				}
			}
			f.reopen(t)
			if steps := f.sweep(t); len(steps) != 0 || f.messageCount(t) != after {
				t.Fatalf("after a reopen: %v, %d more messages", steps, f.messageCount(t)-after)
			}
			listed := f.waitingEntry(t)
			if len(listed.Waits) != 1 || listed.Waits[0].State != api.TeamQueueWaitMet || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) {
				t.Fatalf("listed %+v %q", listed.Waits, listed.BlockReason)
			}
			clear := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.waiting.ID, WaitOnEntryID: f.pred.ID, WaitReason: "handler resumed the team",
				HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}
			if q, err := f.s.TeamQueueAction(f.ctx, f.task.ID, clear); err != nil || len(q.Waits) != 0 || f.state(t) != api.TeamQueueWaitCleared {
				t.Fatalf("handler clear %+v %v, state %s", q.Waits, err, f.state(t))
			}
			f.clock = f.clock.Add(time.Hour)
			if steps := f.sweep(t); len(steps) != 0 || f.messageCount(t) != after {
				t.Fatalf("after the clear: %v", steps)
			}
		})
	}
	// With no helper and no handler to tell, the due gate takes no write
	// lock and writes nothing; the report follows once someone can be told.
	f := newWaitFixture(t)
	f.team(t)
	f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
	f.meet(t, api.TeamQueueWaitAccepted)
	f.sweep(t)
	f.exec(t, `UPDATE agents SET status='closed' WHERE task_id=? AND role=?`, f.task.ID, api.AgentRoleDatabaseHandler)
	f.clock = f.clock.Add(queueWaitIdleBound())
	before := f.messageCount(t)
	f.s.writeMu.Lock()
	done := make(chan error, 1)
	go func() {
		steps, err := f.s.QueueWaitSweep(f.ctx, f.clock)
		if err == nil && len(steps) != 0 {
			err = fmt.Errorf("steps %v", steps)
		}
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		err = errors.New("the sweep waited for the write lock")
	}
	f.s.writeMu.Unlock()
	if err != nil {
		<-done
		t.Fatal(err)
	}
	if f.messageCount(t) != before || f.state(t) != api.TeamQueueWaitMet {
		t.Fatalf("no one to tell: %d messages, state %s", f.messageCount(t)-before, f.state(t))
	}
	f.exec(t, `UPDATE agents SET status='running' WHERE id=?`, f.handler.ID)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" || len(f.notices(t, f.handler, queueWaitGateSubject)) != 1 {
		t.Fatalf("handler back: %v", steps)
	}
}

// wi_01c344b8a065887f a3 (o4): a pathless wait on a release job, until its
// matrix departs or it settles, automatic or gated. The refusals come first
// and store nothing; then each condition is met by the rows the release path
// leaves, the lead is told once with the right subject, the listing shows
// the kind, reason and condition, and a removed job is orphaned to the
// handler.
func TestQueueWaitReleaseJobSetMetAndOrphaned(t *testing.T) {
	t.Run("refusals", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		live := f.releaseJob(t, "verified", nil)
		settled := f.releaseJob(t, "released", map[string]any{"integratedCommit": waitReleased})
		merged := f.releaseJob(t, "merged", nil)
		other, err := f.s.CreateTask(f.ctx, api.CreateTaskRequest{Name: "Another project"}, f.by)
		if err != nil {
			t.Fatal(err)
		}
		foreign := api.NewID("rel")
		f.exec(t, `INSERT INTO release_jobs(task_id,id,entry_id,state,generation,record_json) VALUES(?,?,?,'claimed',1,'{}')`, other.ID, foreign, f.pred.ID)
		for name, c := range map[string]struct {
			on, until, reason string
			paths             []string
			kind              error
			text              string
		}{
			"an unknown job":                   {api.NewID("rel"), api.TeamQueueWaitDeparted, waitPause, nil, api.ErrConflict, "is not one of this project's release jobs"},
			"another project's job":            {foreign, api.TeamQueueWaitDeparted, waitPause, nil, api.ErrConflict, "is not one of this project's release jobs"},
			"a settled job":                    {settled, api.TeamQueueWaitSettled, waitPause, nil, api.ErrConflict, "has already settled (state released)"},
			"a departed job":                   {merged, api.TeamQueueWaitDeparted, waitPause, nil, api.ErrConflict, "has already departed the matrix (state merged)"},
			"paths":                            {live, api.TeamQueueWaitDeparted, "", []string{waitPath}, api.ErrInvalid, "names a reason, not paths"},
			"paths and a reason":               {live, api.TeamQueueWaitDeparted, waitPause, []string{waitPath}, api.ErrInvalid, "names a reason, not paths"},
			"no reason":                        {live, api.TeamQueueWaitDeparted, "", nil, api.ErrInvalid, "names a reason, not paths"},
			"an entry condition":               {live, api.TeamQueueWaitReleased, waitPause, nil, api.ErrInvalid, "departed or settled"},
			"the host condition":               {live, api.TeamQueueWaitHandler, waitPause, nil, api.ErrInvalid, "departed or settled"},
			"no condition":                     {live, "", waitPause, nil, api.ErrInvalid, "departed or settled"},
			"a malformed job":                  {"rel_nope", api.TeamQueueWaitDeparted, waitPause, nil, api.ErrInvalid, "a release job rel_ID or host"},
			"a departed condition on an entry": {f.pred.ID, api.TeamQueueWaitDeparted, waitPause, nil, api.ErrInvalid, "accepted, done or released"},
		} {
			req := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.waiting.ID, WaitOnEntryID: c.on, WaitUntil: c.until, WaitReason: c.reason, WaitPaths: c.paths}
			if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req); !errors.Is(err, c.kind) || !strings.Contains(err.Error(), c.text) {
				t.Fatalf("%s: %v", name, err)
			}
		}
		var rows int
		if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("refused waits stored %d rows %v", rows, err)
		}
		// A live job is accepted, automatic or gated; an identical repeat
		// changes nothing and another resume on the same pair conflicts.
		q := f.setOn(t, live, api.TeamQueueWaitDeparted, "")
		if len(q.Waits) != 1 || q.Waits[0].OnKind != api.TeamQueueWaitOnRelease || q.Waits[0].OnEntryID != live || q.Waits[0].OnItemID != f.items[0].ID || q.Waits[0].Until != api.TeamQueueWaitDeparted {
			t.Fatalf("set %+v", q.Waits)
		}
		f.setOn(t, live, api.TeamQueueWaitDeparted, "")
		gated := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.waiting.ID, WaitOnEntryID: live, WaitUntil: api.TeamQueueWaitDeparted, WaitReason: waitPause, WaitResume: api.TeamQueueWaitResumeHandler}
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, gated); !errors.Is(err, api.ErrConflict) || !strings.Contains(err.Error(), "--on "+live) {
			t.Fatalf("a gated repeat of an automatic release wait: %v", err)
		}
		var kind string
		if err := f.s.db.QueryRow(`SELECT on_kind FROM team_queue_waits`).Scan(&kind); err != nil || kind != api.TeamQueueWaitOnRelease {
			t.Fatalf("stored kind %q %v", kind, err)
		}
	})
	for _, c := range []struct {
		name, until, resume string
		start               string
		move                func(*testing.T, *waitFixture, string)
		commit, shown       string
	}{
		{"departed on the integrated matrix", api.TeamQueueWaitDeparted, "", "claimed", func(t *testing.T, f *waitFixture, id string) {
			f.jobState(t, id, "claimed", map[string]any{"integratedCommit": waitReleased, "integratedVerification": map[string]any{"commit": waitReleased}})
		}, waitReleased, "integrated commit " + waitReleased},
		{"departed on merge without a verification", api.TeamQueueWaitDeparted, api.TeamQueueWaitResumeHandler, "claimed", func(t *testing.T, f *waitFixture, id string) {
			f.jobState(t, id, "merged", nil)
		}, "", "Commit: none recorded"},
		{"departed on block", api.TeamQueueWaitDeparted, "", "verified", func(t *testing.T, f *waitFixture, id string) {
			f.jobState(t, id, "blocked", nil)
		}, "", "Commit: none recorded"},
		{"settled on release", api.TeamQueueWaitSettled, api.TeamQueueWaitResumeHandler, "merged", func(t *testing.T, f *waitFixture, id string) {
			f.jobState(t, id, "released", map[string]any{"integratedCommit": waitReleased})
		}, waitReleased, "integrated commit " + waitReleased},
		{"settled on release without an integrated commit", api.TeamQueueWaitSettled, "", "claimed", func(t *testing.T, f *waitFixture, id string) {
			f.jobState(t, id, "released", nil)
		}, waitAccepted, "released commit " + waitAccepted},
		{"settled on refusal", api.TeamQueueWaitSettled, "", "claimed", func(t *testing.T, f *waitFixture, id string) { f.jobState(t, id, "refused", nil) }, "", "Commit: none recorded"},
		{"settled on rollback", api.TeamQueueWaitSettled, "", "claimed", func(t *testing.T, f *waitFixture, id string) { f.jobState(t, id, "rolled_back", nil) }, "", "Commit: none recorded"},
		{"settled on supersession", api.TeamQueueWaitSettled, api.TeamQueueWaitResumeHandler, "claimed", func(t *testing.T, f *waitFixture, id string) {
			f.jobState(t, id, "superseded", nil)
		}, "", "Commit: none recorded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			id := f.releaseJob(t, c.start, nil)
			f.setOn(t, id, c.until, c.resume)
			until := "its matrix departs"
			if c.until == api.TeamQueueWaitSettled {
				until = "it settles"
			}
			waiting := fmt.Sprintf("waits on release %s (item %s) for %s until %s", id, f.items[0].ID, waitPause, until)
			if c.resume != "" {
				waiting += ", then a handler resume"
			}
			listed := f.waitingEntry(t)
			encoded, _ := json.Marshal(listed.Waits)
			if len(listed.Waits) != 1 || listed.Waits[0].Text() != waiting || !strings.HasSuffix(listed.BlockReason, waiting) || !strings.Contains(string(encoded), `"onKind":"release"`) {
				t.Fatalf("listed %s %q", encoded, listed.BlockReason)
			}
			// A live job, or one reset to verified, meets nothing.
			f.jobState(t, id, "verified", nil)
			for i := 0; i < 2; i++ {
				f.clock = f.clock.Add(time.Minute)
				if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
					t.Fatalf("a live job: %v, state %s", steps, f.state(t))
				}
			}
			c.move(t, f, id)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
				t.Fatalf("steps when met: %v", steps)
			}
			subject, other := queueWaitMetSubject, queueWaitGatedSubject
			if c.resume != "" {
				subject, other = other, subject
			}
			got := f.notices(t, f.lead, subject)
			if len(got) != 1 || len(f.notices(t, f.lead, other)) != 0 {
				t.Fatalf("%d %q notices to the lead", len(got), subject)
			}
			past := "its matrix departed"
			if c.until == api.TeamQueueWaitSettled {
				past = "it settled"
			}
			text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
			for _, want := range []string{fmt.Sprintf("waited on release job %s (item %s) until %s. That condition is now met.", id, f.items[0].ID, past), c.shown, "Paused for: " + waitPause + "."} {
				if !strings.Contains(text, want) {
					t.Fatalf("notice lacks %q: %s", want, text)
				}
			}
			wantCommit := c.commit
			if wantCommit == "" {
				wantCommit = queueWaitNoCommit
			}
			if refs["predecessorKind"] != api.TeamQueueWaitOnRelease || refs["predecessorEntry"] != id || refs["condition"] != c.until || refs["commit"] != wantCommit {
				t.Fatalf("refs %v", refs)
			}
			shownCommit := c.commit
			if shownCommit == "" {
				shownCommit = "none recorded"
			}
			met := fmt.Sprintf("wait on release %s met (%s, commit %s): resume the work paused for %s", id, c.until, shownCommit, waitPause)
			if c.resume != "" {
				met = fmt.Sprintf("wait on release %s met (%s, commit %s): still paused for %s until the database handler resumes it", id, c.until, shownCommit, waitPause)
			}
			if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != met {
				t.Fatalf("listed %+v", listed.Waits)
			}
			for i := 0; i < 2; i++ {
				f.clock = f.clock.Add(30 * time.Second)
				if steps := f.sweep(t); len(steps) != 0 {
					t.Fatalf("sweep %d repeated: %v", i, steps)
				}
			}
		})
	}
	t.Run("orphaned when the job is removed", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		id := f.releaseJob(t, "claimed", nil)
		f.setOn(t, id, api.TeamQueueWaitSettled, api.TeamQueueWaitResumeHandler)
		// The predecessor entry finishing does not orphan a job wait.
		f.exec(t, `UPDATE team_queue_entries SET state='finished' WHERE id=?`, f.pred.ID)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("a finished entry with a live job: %v", steps)
		}
		f.exec(t, `DELETE FROM release_jobs WHERE task_id=? AND id=?`, f.task.ID, id)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-orphaned" {
			t.Fatalf("steps %v", steps)
		}
		got := f.notices(t, f.handler, queueWaitOrphanedSubject)
		if len(got) != 1 || !strings.Contains(got[0].Envelope.Body.Text, fmt.Sprintf("waits on release job %s (item %s) for %s until it settles, but the release job was removed", id, f.items[0].ID, waitPause)) {
			t.Fatalf("orphaned notices %+v", got)
		}
		// Review 51637 f1: the re-set form is the release one, not the entry one.
		reset := fmt.Sprintf("set a new one with tt team queue wait set --task %s --entry %s --on RELEASE_JOB --reason TEXT --until departed|settled [--resume handler].", f.task.ID, f.waiting.ID)
		if text := got[0].Envelope.Body.Text; !strings.Contains(text, reset) || strings.Contains(text, "PREDECESSOR_ENTRY") || strings.Contains(text, "accepted|done|released") {
			t.Fatalf("orphaned notice re-set form: %s", text)
		}
		if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != fmt.Sprintf("wait on release %s needs a handler decision: the release job was removed", id) {
			t.Fatalf("listed %+v", listed.Waits)
		}
	})
}

// wi_01c344b8a065887f a4 (o4): a wait on host admission names a reason and
// resumes only by the handler. It is stored as condition handler and resume
// handler, is never met, is reported once to the owner helper and the
// handler at set_at plus the 60 min host bound, stays waiting and listed,
// and only the handler's clear ends it.
func TestQueueWaitHostAdmissionSetReportAndClear(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	host := api.TeamQueueWaitHostKey
	for name, c := range map[string]struct {
		until, resume, reason string
		paths                 []string
		text                  string
	}{
		"paths":                  {"", "", "", []string{waitPath}, "names a reason, not paths"},
		"no reason":              {"", "", "", nil, "names a reason, not paths"},
		"an entry condition":     {api.TeamQueueWaitAccepted, "", waitPause, nil, "omit --until or give handler"},
		"a release condition":    {api.TeamQueueWaitSettled, "", waitPause, nil, "omit --until or give handler"},
		"another resume":         {"", "automatic", waitPause, nil, "omit --resume or give handler"},
		"a host key in capitals": {"", "", waitPause, nil, "a release job rel_ID or host"},
	} {
		on := host
		if name == "a host key in capitals" {
			on = "HOST"
		}
		req := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.waiting.ID, WaitOnEntryID: on, WaitUntil: c.until, WaitResume: c.resume, WaitReason: c.reason, WaitPaths: c.paths}
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, req); !errors.Is(err, api.ErrInvalid) || !strings.Contains(err.Error(), c.text) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	var rows int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM team_queue_waits`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("refused waits stored %d rows %v", rows, err)
	}
	setAt := f.clock
	q := f.setOn(t, host, "", "")
	var until, resume, item, kind string
	if err := f.s.db.QueryRow(`SELECT until,resume,on_item_id,on_kind FROM team_queue_waits`).Scan(&until, &resume, &item, &kind); err != nil ||
		until != api.TeamQueueWaitHandler || resume != api.TeamQueueWaitResumeHandler || item != "" || kind != api.TeamQueueWaitOnHost {
		t.Fatalf("stored until %q resume %q item %q kind %q %v", until, resume, item, kind, err)
	}
	// The explicit form is the identical wait.
	if again := f.setOn(t, host, api.TeamQueueWaitHandler, api.TeamQueueWaitResumeHandler); len(again.Waits) != 1 || again.Waits[0].SetAt != q.Waits[0].SetAt {
		t.Fatalf("explicit repeat %+v", again.Waits)
	}
	sentence := "waits on host admission for " + waitPause + " until the database handler resumes it"
	listed := f.waitingEntry(t)
	encoded, _ := json.Marshal(listed.Waits)
	if len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence || !strings.HasSuffix(listed.BlockReason, sentence) || !strings.Contains(string(encoded), `"onKind":"host"`) {
		t.Fatalf("listed %s %q", encoded, listed.BlockReason)
	}
	// Never met, whatever the predecessor entry does, and quiet before the bound.
	f.meet(t, api.TeamQueueWaitAccepted)
	f.meet(t, api.TeamQueueWaitReleased)
	for f.clock.Add(10 * time.Minute).Before(setAt.Add(queueWaitHostBound)) {
		f.clock = f.clock.Add(10 * time.Minute)
		if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
			t.Fatalf("before the host bound: %v, state %s", steps, f.state(t))
		}
	}
	if len(f.notices(t, f.lead, queueWaitMetSubject))+len(f.notices(t, f.lead, queueWaitGatedSubject)) != 0 {
		t.Fatal("a host wait was met")
	}
	f.clock = setAt.Add(queueWaitHostBound)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at the host bound: %v", steps)
	}
	for _, to := range []api.Agent{helper, f.handler} {
		got := f.notices(t, to, queueWaitGateSubject)
		if len(got) != 1 {
			t.Fatalf("%d gate reports to %s", len(got), to.Name)
		}
		text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
		for _, want := range []string{"has waited on host admission since " + ts(setAt) + ", 60 minutes or more", "Paused for: " + waitPause + ".", "this wait needs the database handler's explicit resume",
			fmt.Sprintf("--entry %s --on host", f.waiting.ID), "Nothing was restarted or signalled."} {
			if !strings.Contains(text, want) {
				t.Fatalf("host report lacks %q: %s", want, text)
			}
		}
		if refs["predecessorKind"] != api.TeamQueueWaitOnHost || refs["resume"] != api.TeamQueueWaitResumeHandler || refs["predecessor"] != "" || refs["condition"] != api.TeamQueueWaitHandler {
			t.Fatalf("refs %v", refs)
		}
	}
	after := f.messageCount(t)
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(20 * time.Minute)
		if steps := f.sweep(t); len(steps) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
			t.Fatalf("sweep %d after the report: %v, state %s", i, steps, f.state(t))
		}
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].Text() != sentence || f.messageCount(t) != after {
		t.Fatalf("after the report %+v, %d more messages", listed.Waits, f.messageCount(t)-after)
	}
	if q := f.clear(t); len(q.Waits) != 0 || f.state(t) != api.TeamQueueWaitCleared {
		t.Fatalf("clear %+v, state %s", q.Waits, f.state(t))
	}
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("after the clear: %v", steps)
	}
}

// teamQueueWaitsSQL11c9e63a is the wait table as it was before on_kind.
const teamQueueWaitsSQL11c9e63a = `CREATE TABLE IF NOT EXISTS team_queue_waits(
 task_id TEXT NOT NULL REFERENCES tasks(id),
 entry_id TEXT NOT NULL,
 item_id TEXT NOT NULL,
 on_entry_id TEXT NOT NULL,
 on_item_id TEXT NOT NULL,
 paths_json TEXT NOT NULL,
 until TEXT NOT NULL CHECK(until IN ('accepted','done','released')),
 state TEXT NOT NULL CHECK(state IN ('waiting','met','resumed','overdue','orphaned','cleared')),
 set_by TEXT NOT NULL DEFAULT '', set_at TEXT NOT NULL,
 met_at TEXT NOT NULL DEFAULT '', met_commit TEXT NOT NULL DEFAULT '', notice_seq INTEGER NOT NULL DEFAULT 0,
 helper_seq INTEGER NOT NULL DEFAULT 0, handler_seq INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '', closed_at TEXT NOT NULL DEFAULT '',
 resume TEXT NOT NULL DEFAULT '' CHECK(resume IN ('','handler')),
 PRIMARY KEY(task_id,entry_id,on_entry_id));
 CREATE INDEX IF NOT EXISTS team_queue_waits_open ON team_queue_waits(task_id) WHERE state IN ('waiting','met','orphaned');`

// wi_01c344b8a065887f a6: a store whose wait table predates on_kind, with or
// without resume, is rebuilt on open: every row and state is kept as an
// entry wait, the partial index is made again, the new kind checks refuse a
// bad pair, and a second open changes nothing.
func TestQueueWaitOnKindMigrates(t *testing.T) {
	for _, shape := range []string{"without resume", "with resume"} {
		t.Run(shape, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			old := teamQueueWaitsSQL11c9e63a
			if shape == "without resume" {
				old = strings.Replace(old, "\n resume TEXT NOT NULL DEFAULT '' CHECK(resume IN ('','handler')),", "", 1)
			}
			f.exec(t, `DROP TABLE team_queue_waits`)
			f.exec(t, old)
			states := []string{"waiting", "met", "resumed", "overdue", "orphaned", "cleared"}
			for i, state := range states {
				pred := fmt.Sprintf("tqe_%016x", i+1)
				if shape == "with resume" {
					f.exec(t, `INSERT INTO team_queue_waits(task_id,entry_id,item_id,on_entry_id,on_item_id,paths_json,until,state,set_by,set_at,reason,notice_seq,resume) VALUES(?,?,?,?,?,'[]','accepted',?,'owner',?,?,?,?)`,
						f.task.ID, f.waiting.ID, f.items[1].ID, pred, f.items[0].ID, state, ts(f.clock), waitPause, i+10, []string{"", api.TeamQueueWaitResumeHandler}[i%2])
				} else {
					f.exec(t, `INSERT INTO team_queue_waits(task_id,entry_id,item_id,on_entry_id,on_item_id,paths_json,until,state,set_by,set_at,reason,notice_seq) VALUES(?,?,?,?,?,'[]','released',?,'owner',?,?,?)`,
						f.task.ID, f.waiting.ID, f.items[1].ID, pred, f.items[0].ID, state, ts(f.clock), waitPause, i+10)
				}
			}
			dump := func() string {
				t.Helper()
				rows, err := f.s.db.Query(`SELECT on_entry_id,until,state,reason,notice_seq,resume,on_kind FROM team_queue_waits ORDER BY on_entry_id`)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var b strings.Builder
				for rows.Next() {
					var on, until, state, reason, resume, kind string
					var seq int
					if err := rows.Scan(&on, &until, &state, &reason, &seq, &resume, &kind); err != nil {
						t.Fatal(err)
					}
					fmt.Fprintf(&b, "%s %s %s %s %d %q %s\n", on, until, state, reason, seq, resume, kind)
				}
				return b.String()
			}
			schema := func() string {
				t.Helper()
				var out string
				if err := f.s.db.QueryRow(`SELECT group_concat(type||':'||name||':'||COALESCE(sql,''),'|') FROM (SELECT * FROM sqlite_master WHERE tbl_name LIKE 'team_queue_waits%' ORDER BY name)`).Scan(&out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			f.reopen(t)
			got := dump()
			for i, state := range states {
				until, resume := "released", ""
				if shape == "with resume" {
					until, resume = "accepted", []string{"", api.TeamQueueWaitResumeHandler}[i%2]
				}
				want := fmt.Sprintf("tqe_%016x %s %s %s %d %q entry\n", i+1, until, state, waitPause, i+10, resume)
				if !strings.Contains(got, want) {
					t.Fatalf("migrated rows lack %q:\n%s", want, got)
				}
			}
			if strings.Count(got, "\n") != len(states) {
				t.Fatalf("migrated %d rows:\n%s", strings.Count(got, "\n"), got)
			}
			s := schema()
			if !strings.Contains(s, "index:team_queue_waits_open:CREATE INDEX team_queue_waits_open ON team_queue_waits(task_id) WHERE state IN ('waiting','met','orphaned')") ||
				!strings.Contains(s, "on_kind TEXT NOT NULL DEFAULT 'entry'") || strings.Contains(s, "team_queue_waits_v2") {
				t.Fatalf("schema after migration: %s", s)
			}
			// The open waits are listed from the rebuilt index.
			if listed := f.waitingEntry(t); len(listed.Waits) != 3 {
				t.Fatalf("listed %d open waits: %+v", len(listed.Waits), listed.Waits)
			}
			for name, c := range map[string][2]string{"a release with an entry condition": {"release", "accepted"}, "a host with a release condition": {"host", "released"},
				"an entry with a release condition": {"entry", "departed"}, "an unknown kind": {"queue", "accepted"}} {
				if _, err := f.s.db.Exec(`INSERT INTO team_queue_waits(task_id,entry_id,item_id,on_entry_id,on_item_id,paths_json,on_kind,until,state,set_at) VALUES(?,?,?,'rel_0000000000000099','','[]',?,?,'waiting',?)`,
					f.task.ID, f.waiting.ID, f.items[1].ID, c[0], c[1], ts(f.clock)); err == nil || !strings.Contains(err.Error(), "CHECK") {
					t.Fatalf("%s was stored: %v", name, err)
				}
			}
			f.reopen(t)
			if again := dump(); again != got || schema() != s {
				t.Fatalf("a second open changed the table:\n%s\n%s", again, schema())
			}
		})
	}
}

// hostRun adds a live agent on host that is not bound to the waiting item, as
// another team's run in the host's matrix lock is.
func (f *waitFixture) hostRun(t *testing.T, name, host string) api.Agent {
	t.Helper()
	a, err := f.s.AddAgent(f.ctx, f.task.ID, api.AddAgentRequest{Name: name, AgentID: api.NewID("agt"), Host: host, Session: name}, f.by)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE agents SET status='running',last_seen_at=? WHERE id=?`, ts(f.clock), a.ID)
	return a
}

// lockReport saves the run's place in the host's matrix lock at the fixture
// clock, as its relay reports it; a nil wait ends the run's place.
func (f *waitFixture) lockReport(t *testing.T, a api.Agent, w *api.MatrixWait) {
	t.Helper()
	activity := api.AgentActivity{State: "idle", ObservedAt: f.clock, MatrixWait: w}
	if _, err := f.s.ReportActivity(f.ctx, f.task.ID, a.ID, api.ActivityReport{RequestID: api.NewID("req"), RunID: a.RunID, Activity: activity}); err != nil {
		t.Fatal(err)
	}
}

// hostSweep runs one wait sweep and returns the waiting entry's actions; a
// step for another entry's wait is left to its own test.
func (f *waitFixture) hostSweep(t *testing.T) []string {
	t.Helper()
	steps, err := f.s.QueueWaitSweep(f.ctx, f.clock)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	var out []string
	for _, step := range steps {
		if step.EntryID == f.waiting.ID {
			out = append(out, step.Action)
		}
	}
	return out
}

// hostReported is the number of host gate reports about the waiting entry.
func (f *waitFixture) hostReported(t *testing.T, to api.Agent) []api.Message {
	t.Helper()
	var out []api.Message
	for _, m := range f.notices(t, to, queueWaitGateSubject) {
		if m.Envelope.Refs["entry"] == f.waiting.ID {
			out = append(out, m)
		}
	}
	return out
}

func holderWait(item string, since time.Time) *api.MatrixWait {
	return &api.MatrixWait{Role: api.MatrixWaitRunning, Item: item, Since: since}
}

// wi_ec424e58eb611c2b h1: a host wait's 60 min bound restarts each time it
// moves up the host queue, and it is reported only once nothing is ahead. The
// queue is read from rows the hub stores: earlier host waits of the project
// and the runs each relay saves from the host's matrix lock.
func TestQueueWaitHostQueueBoundRestartsOnEachMove(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	holder := f.hostRun(t, "holder-verifier", "mini")
	f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
	// An earlier host wait, of the predecessor entry, then this one.
	earlier := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.pred.ID, WaitOnEntryID: api.TeamQueueWaitHostKey, WaitReason: "behind the holder",
		HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, earlier); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(time.Minute)
	setAt := f.clock
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	place := func() hostPlace {
		t.Helper()
		hq, err := readHostQueue(f.ctx, f.s.db, f.task.ID, f.waiting.ID, f.items[1].ID, ts(setAt))
		if err != nil {
			t.Fatal(err)
		}
		return hq.at(f.clock)
	}
	if p := place(); p.position != 3 || len(p.holders) != 1 || len(p.earlier) != 1 || p.earlier[0].entry != f.pred.ID || !p.movedAt.Equal(setAt) {
		t.Fatalf("place %+v", p)
	}
	for _, after := range []time.Duration{60, 90, 120} {
		f.clock = setAt.Add(after * time.Minute)
		if steps := f.hostSweep(t); len(steps) != 0 || len(f.hostReported(t, helper)) != 0 {
			t.Fatalf("queued %v after the set: %v", after, steps)
		}
	}
	// The earlier wait clears: the wait moves up, still behind the holder.
	f.clock = setAt.Add(125 * time.Minute)
	moved := f.clock
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.pred.ID, WaitOnEntryID: api.TeamQueueWaitHostKey}); err != nil {
		t.Fatal(err)
	}
	if p := place(); p.position != 2 || len(p.earlier) != 0 || !p.movedAt.Equal(moved) || !p.due.Equal(moved.Add(queueWaitHostBound)) {
		t.Fatalf("after the clear %+v", p)
	}
	f.clock = moved.Add(queueWaitHostBound)
	if steps := f.hostSweep(t); len(steps) != 0 {
		t.Fatalf("still behind the holder: %v", steps)
	}
	// The holder leaves the lock: nothing is ahead, and the bound restarts.
	f.clock = moved.Add(100 * time.Minute)
	ended := f.clock
	f.lockReport(t, holder, nil)
	if p := place(); p.queued() || p.position != 1 || !p.movedAt.Equal(ended) {
		t.Fatalf("after the holder left %+v", p)
	}
	// The primary handler is told on that tick (wi_ded4f8b27ffaf172); the
	// gate report still waits for the bound.
	if steps := f.hostSweep(t); len(steps) != 1 || steps[0] != "wait-host-free" || len(f.hostReported(t, helper)) != 0 {
		t.Fatalf("the tick the holder left: %v", steps)
	}
	f.clock = ended.Add(59 * time.Minute)
	if steps := f.hostSweep(t); len(steps) != 0 {
		t.Fatalf("59 minutes after the last move: %v", steps)
	}
	f.clock = ended.Add(queueWaitHostBound)
	if steps := f.hostSweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at the restarted bound: %v", steps)
	}
	for _, to := range []api.Agent{helper, f.handler} {
		got := f.hostReported(t, to)
		if len(got) != 1 {
			t.Fatalf("%d reports to %s", len(got), to.Name)
		}
		text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
		for _, want := range []string{"has waited on host admission since " + ts(setAt), "last moved up the host queue at " + ts(ended), "60 minutes or more after that move nothing is ahead of it", "Paused for: " + waitPause + "."} {
			if !strings.Contains(text, want) {
				t.Fatalf("report lacks %q: %s", want, text)
			}
		}
		if refs["movedAt"] != ts(ended) || refs["predecessorKind"] != api.TeamQueueWaitOnHost {
			t.Fatalf("refs %v", refs)
		}
	}
	f.clock = f.clock.Add(time.Hour)
	if steps := f.hostSweep(t); len(steps) != 0 {
		t.Fatalf("reported twice: %v", steps)
	}

	// The place itself, from stored rows only.
	at := f.clock
	mw := func(role, item string, since time.Time, agentless bool) *api.AgentActivity {
		w := &api.MatrixWait{Role: role, Item: item, Since: since, Agentless: agentless}
		if role == api.MatrixWaitWaiting {
			w.Position, w.Length = 1, 2
		}
		return &api.AgentActivity{ObservedAt: since, MatrixWait: w}
	}
	recent := at.Add(-10 * time.Minute)
	for _, c := range []struct {
		name            string
		q               hostQueue
		position, ahead int
		queued          bool
		movedAt         time.Time
	}{
		{"nothing ahead", hostQueue{setAt: setAt}, 1, 0, false, setAt},
		{"a holder and a waiter", hostQueue{setAt: setAt, runs: []hostQueueRun{{agent: "a", status: "running", activity: mw("running", f.items[0].ID, recent, false)}, {agent: "b", status: "running", activity: mw("waiting", f.items[1].ID, recent, false)}}}, 3, 1, true, setAt},
		{"one agentless entry reported by two members", hostQueue{setAt: setAt, runs: []hostQueueRun{{agent: "a", status: "running", activity: mw("running", f.items[0].ID, recent, true)}, {agent: "b", status: "done", activity: mw("running", f.items[0].ID, recent, true)}}}, 2, 1, true, setAt},
		{"a retired run is not counted", hostQueue{setAt: setAt, runs: []hostQueueRun{{agent: "a", status: api.AgentRetired, activity: mw("running", f.items[0].ID, recent, false)}}}, 1, 0, false, setAt},
		{"a stale wait left at its bound", hostQueue{setAt: setAt, runs: []hostQueueRun{{agent: "a", status: "running", activity: mw("running", f.items[0].ID, setAt.Add(-time.Hour), false)}}}, 1, 0, false, setAt.Add(-time.Hour).Add(defaultQueueMatrixWaitBound)},
		{"a move in the future is not a move", hostQueue{setAt: setAt, closed: []time.Time{at.Add(time.Minute)}, ended: []time.Time{setAt.Add(-time.Minute)}}, 1, 0, false, setAt},
	} {
		p := c.q.at(at)
		if p.position != c.position || len(p.holders) != c.ahead || p.queued() != c.queued || !p.movedAt.Equal(c.movedAt) {
			t.Fatalf("%s: %+v", c.name, p)
		}
	}
	// A run on another host is not read, nor is the waiting team's own run.
	other := f.hostRun(t, "air-verifier", "air")
	f.lockReport(t, other, holderWait(f.items[0].ID, at))
	f.lockReport(t, f.member, holderWait(f.items[1].ID, at))
	if p := place(); p.queued() {
		t.Fatalf("another host's run or the team's own run counted: %+v", p)
	}
}

// wi_1aef3492e5f2161a h2, h3: a release run holding the host is ahead of a
// host wait for as long as it holds it, and the wait's ahead text names it as
// the release run with its item and agent. The deployer has no relay binding:
// it saves its own place in the lock on each runner poll (tt deployment
// progress), as a working report. When the run leaves the lock, the wait's
// last move up is that departure and the gate report is due the bound after
// it, never before.
func TestQueueWaitHostQueueReleaseRunHolds(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	deployer := f.hostRun(t, "deployer", "mini")
	f.exec(t, `UPDATE agents SET role=? WHERE id=?`, api.AgentRoleDeployment, deployer.ID)
	report := func(w *api.MatrixWait) {
		t.Helper()
		activity := api.AgentActivity{State: "working", ObservedAt: f.clock, MatrixWait: w}
		if _, err := f.s.ReportActivity(f.ctx, f.task.ID, deployer.ID, api.ActivityReport{RequestID: api.NewID("req"), RunID: deployer.RunID, Activity: activity}); err != nil {
			t.Fatal(err)
		}
	}
	// The release run for another item took the host before the wait was set.
	release := "wi_06f39b93792cba61"
	held := f.clock
	report(holderWait(release, held))
	f.clock = f.clock.Add(5 * time.Second)
	setAt := f.clock
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	place := func() hostPlace {
		t.Helper()
		hq, err := readHostQueue(f.ctx, f.s.db, f.task.ID, f.waiting.ID, f.items[1].ID, ts(setAt))
		if err != nil {
			t.Fatal(err)
		}
		return hq.at(f.clock)
	}
	want := "the release run for item " + release + " (agent deployer), holding since " + held.UTC().Format(time.RFC3339)
	for _, after := range []time.Duration{59, 60, 61, 120} {
		f.clock = setAt.Add(after * time.Minute)
		p := place()
		if !p.queued() || p.position != 2 || len(p.holders) != 1 || p.holders[0].role != api.AgentRoleDeployment || !p.movedAt.Equal(setAt) {
			t.Fatalf("%v minutes in: %+v", after, p)
		}
		if got := p.aheadText(); got != want {
			t.Fatalf("%v minutes in, ahead text %q, want %q", after, got, want)
		}
		if steps := f.hostSweep(t); len(steps) != 0 || len(f.hostReported(t, helper)) != 0 {
			t.Fatalf("queued behind the release run %v minutes in: %v", after, steps)
		}
	}
	// A release run the lock names no item for is still named by its agent.
	if text := (hostPlace{holders: []hostQueueRun{{name: "deployer", role: api.AgentRoleDeployment, activity: &api.AgentActivity{MatrixWait: holderWait("", held)}}}}).aheadText(); text != "the release run, agent deployer, holding since "+held.UTC().Format(time.RFC3339) {
		t.Fatalf("itemless release run: %q", text)
	}

	// The run leaves the lock; the deployer's next poll ends its wait.
	f.clock = setAt.Add(130 * time.Minute)
	departed := f.clock
	report(nil)
	if p := place(); p.queued() || p.position != 1 || !p.movedAt.Equal(departed) || !p.due.Equal(departed.Add(queueWaitHostBound)) {
		t.Fatalf("after the release run left: %+v", p)
	}
	// A later poll with no wait sends nothing new and moves nothing.
	f.clock = departed.Add(30 * time.Second)
	report(nil)
	if p := place(); !p.movedAt.Equal(departed) {
		t.Fatalf("a repeat report moved the wait: %+v", p)
	}
	// The primary handler is told on the next tick (wi_ded4f8b27ffaf172).
	if steps := f.hostSweep(t); len(steps) != 1 || steps[0] != "wait-host-free" || len(f.hostReported(t, helper)) != 0 {
		t.Fatalf("the tick after the departure: %v", steps)
	}
	if got := f.hostFree(t, f.waiting.ID); len(got) != 1 || got[0].Envelope.Refs["freedAt"] != ts(departed) {
		t.Fatalf("host-free notices %+v", got)
	}
	f.clock = departed.Add(queueWaitHostBound - time.Minute)
	if steps := f.hostSweep(t); len(steps) != 0 || len(f.hostReported(t, helper)) != 0 {
		t.Fatalf("a minute before the bound after the departure: %v", steps)
	}
	f.clock = departed.Add(queueWaitHostBound)
	if steps := f.hostSweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at the bound after the departure: %v", steps)
	}
	for _, to := range []api.Agent{helper, f.handler} {
		got := f.hostReported(t, to)
		if len(got) != 1 {
			t.Fatalf("%d reports to %s", len(got), to.Name)
		}
		if text := got[0].Envelope.Body.Text; !strings.Contains(text, "last moved up the host queue at "+ts(departed)) || got[0].Envelope.Refs["movedAt"] != ts(departed) {
			t.Fatalf("report to %s: %s %v", to.Name, text, got[0].Envelope.Refs)
		}
	}
}

// wi_ec424e58eb611c2b h2 (wait sweep side): a host wait past its bound while
// host work is still ahead of it posts and writes nothing.
func TestQueueWaitHostQueuedSendsNoGateReport(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.helper(t)
	holder := f.hostRun(t, "holder-verifier", "mini")
	f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
	setAt := f.clock
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	before := f.messageCount(t)
	for _, after := range []time.Duration{60, 61, 120, 180, 240} {
		f.clock = setAt.Add(after * time.Minute)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("%v minutes in: %v", after, steps)
		}
	}
	var helperSeq, handlerSeq int64
	if err := f.s.db.QueryRow(`SELECT helper_seq,handler_seq FROM team_queue_waits WHERE entry_id=?`, f.waiting.ID).Scan(&helperSeq, &handlerSeq); err != nil || helperSeq != 0 || handlerSeq != 0 {
		t.Fatalf("seqs %d %d %v", helperSeq, handlerSeq, err)
	}
	if f.messageCount(t) != before || f.state(t) != api.TeamQueueWaitWaiting {
		t.Fatalf("%d messages posted, state %s", f.messageCount(t)-before, f.state(t))
	}
}

// wi_ec424e58eb611c2b h3: with nothing ahead, because the holder closed or
// exited without an ending report, a host wait is reported at its set time
// plus the bound, as before.
func TestQueueWaitHostNothingAheadReportsAtBound(t *testing.T) {
	for _, gone := range []string{api.AgentClosed, api.AgentExited} {
		t.Run(gone, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			holder := f.hostRun(t, "holder-verifier", "mini")
			f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
			setAt := f.clock
			f.setOn(t, api.TeamQueueWaitHostKey, "", "")
			f.clock = setAt.Add(20 * time.Minute)
			f.exec(t, `UPDATE agents SET status=? WHERE id=?`, gone, holder.ID)
			f.clock = setAt.Add(59 * time.Minute)
			if steps := f.sweep(t); len(steps) != 0 {
				t.Fatalf("before the bound: %v", steps)
			}
			f.clock = setAt.Add(queueWaitHostBound)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
				t.Fatalf("at the bound: %v", steps)
			}
			got := f.notices(t, helper, queueWaitGateSubject)
			if len(got) != 1 || !strings.Contains(got[0].Envelope.Body.Text, "has waited on host admission since "+ts(setAt)+", 60 minutes or more") || got[0].Envelope.Refs["movedAt"] != "" {
				t.Fatalf("reports %+v", got)
			}
		})
	}
}

// wi_ec424e58eb611c2b h5: a handler-gated wait whose condition is met tells
// the primary handler at once, in one directed notice per wait: the same
// transaction as the lead's notice and the met state, so repeated sweeps and
// a hub restart post nothing again. An automatic wait does not tell the
// handler, and with no handler to tell the lead is still told and the overdue
// report stays the backstop.
func TestQueueWaitHandlerGatedMetTellsHandlerOnce(t *testing.T) {
	t.Run("gated", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
		f.clock = f.clock.Add(time.Minute)
		f.meet(t, api.TeamQueueWaitAccepted)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
			t.Fatalf("steps %v", steps)
		}
		lead := f.notices(t, f.lead, queueWaitGatedSubject)
		told := f.notices(t, f.handler, queueWaitHandlerMetSubject)
		if len(lead) != 1 || len(told) != 1 {
			t.Fatalf("%d lead and %d handler notices", len(lead), len(told))
		}
		text, refs := told[0].Envelope.Body.Text, told[0].Envelope.Refs
		for _, want := range []string{f.waiting.ID, f.items[1].ID, f.pred.ID, "until it was accepted", "That condition is now met", "accepted commit " + waitAccepted, "Paused for: " + waitGate + ".",
			fmt.Sprintf("told in message %d", lead[0].Seq), "run the gate's checks", fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on %s", f.task.ID, f.waiting.ID, f.pred.ID)} {
			if !strings.Contains(text, want) {
				t.Fatalf("handler notice lacks %q: %s", want, text)
			}
		}
		if refs["activity"] != "queue_wait_handler_met" || refs["resume"] != api.TeamQueueWaitResumeHandler || refs["commit"] != waitAccepted || refs["notice"] != fmt.Sprint(lead[0].Seq) ||
			refs["entry"] != f.waiting.ID || refs["predecessorEntry"] != f.pred.ID || refs["obligation"] != "" {
			t.Fatalf("refs %v", refs)
		}
		for i := 0; i < 3; i++ {
			f.clock = f.clock.Add(30 * time.Second)
			if steps := f.sweep(t); len(steps) != 0 {
				t.Fatalf("sweep %d: %v", i, steps)
			}
		}
		f.reopen(t)
		f.clock = f.clock.Add(30 * time.Second)
		f.sweep(t)
		if n := len(f.notices(t, f.handler, queueWaitHandlerMetSubject)); n != 1 {
			t.Fatalf("%d handler notices after sweeps and a reopen", n)
		}
		// A sweep that read the wait as waiting before another tick met it
		// writes and posts nothing: the write re-reads the state.
		before := f.messageCount(t)
		stale := queueWaitRow{task: f.task.ID, entry: f.waiting.ID, item: f.items[1].ID, onEntry: f.pred.ID, onItem: f.items[0].ID, onKind: api.TeamQueueWaitOnEntry,
			until: api.TeamQueueWaitAccepted, state: api.TeamQueueWaitWaiting, reason: waitGate, resume: api.TeamQueueWaitResumeHandler, hasLead: true}
		if step, err := f.s.queueWaitMet(f.ctx, stale, waitAccepted, "accepted", f.clock); err != nil || step != nil || f.messageCount(t) != before {
			t.Fatalf("stale met: %+v %v, %d more messages", step, err, f.messageCount(t)-before)
		}
	})
	t.Run("automatic", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		f.set(t, api.TeamQueueWaitAccepted)
		f.meet(t, api.TeamQueueWaitAccepted)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
			t.Fatalf("steps %v", steps)
		}
		if n := len(f.notices(t, f.handler, queueWaitHandlerMetSubject)); n != 0 {
			t.Fatalf("an automatic wait told the handler %d times", n)
		}
	})
	t.Run("no handler", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		helper := f.helper(t)
		f.setGated(t, api.TeamQueueWaitAccepted, waitGate)
		f.exec(t, `UPDATE agents SET status='retired' WHERE id=?`, f.handler.ID)
		f.meet(t, api.TeamQueueWaitAccepted)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-met" {
			t.Fatalf("steps %v", steps)
		}
		if len(f.notices(t, f.lead, queueWaitGatedSubject)) != 1 || f.count(t, `SELECT count(*) FROM messages WHERE task_id=? AND from_node=? AND json_extract(envelope,'$.subject')=?`, f.task.ID, api.BrokerNode, queueWaitHandlerMetSubject) != 0 {
			t.Fatal("lead not told, or a handler notice went somewhere")
		}
		f.clock = f.clock.Add(queueWaitIdleBound())
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" || len(f.notices(t, helper, queueWaitGateSubject)) != 1 {
			t.Fatalf("backstop %v", steps)
		}
	})
}

func (f *waitFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := f.s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// predTeam gives the predecessor item a live lead on the waiting team's host,
// bound to its item and recorded as its team lead, as a team that holds the
// host's matrix lock has.
func (f *waitFixture) predTeam(t *testing.T) api.Agent {
	t.Helper()
	ref := api.MessageReference{TaskID: f.task.ID, Seq: f.orders[0].Seq}
	a, err := f.s.AddAgent(f.ctx, f.task.ID, api.AddAgentRequest{Name: "pred-lead", AgentID: api.NewID("agt"), Host: "mini", Session: "pred-lead",
		WorkItem: &api.AgentWorkItemRequest{ItemTaskID: f.task.ID, ItemID: f.items[0].ID, ItemRevision: f.items[0].Revision, WorkOrderMessage: ref, ContextBundle: syntheticPreparedContext(t, f.items[0], ref, syntheticHistory(f.items[0], f.orders[0]))}}, f.by)
	if err != nil {
		t.Fatalf("admit pred-lead: %v", err)
	}
	f.exec(t, `UPDATE agents SET status='running',last_seen_at=? WHERE id=?`, ts(f.clock), a.ID)
	f.exec(t, `INSERT INTO item_team_leads(task_id,item_id,agent_id,run_id,revision,state) VALUES(?,?,?,?,1,'running')`, f.task.ID, f.items[0].ID, a.ID, a.RunID)
	return a
}

// closeTeam closes an item's team as tt close --team leaves it: the lead row
// closed and its runs closed.
func (f *waitFixture) closeTeam(t *testing.T, item string, runs ...api.Agent) {
	t.Helper()
	f.exec(t, `UPDATE item_team_leads SET state='closed',revision=revision+1 WHERE task_id=? AND item_id=?`, f.task.ID, item)
	for _, a := range runs {
		f.exec(t, `UPDATE agents SET status='closed' WHERE id=?`, a.ID)
	}
}

// grantHost saves an active host schedule holding a grant for each item, as
// schedule set and grant leave the stored lane policy.
func (f *waitFixture) grantHost(t *testing.T, items ...string) {
	t.Helper()
	h := &api.TeamHostSchedule{Reason: "one matrix at a time", SetBy: f.handler.ID, SetAt: ts(f.clock), ExpiresAt: ts(f.clock.Add(24 * time.Hour))}
	for _, item := range items {
		h.Grants = append(h.Grants, api.TeamHostTurnGrant{ItemID: item, By: f.handler.ID, At: ts(f.clock), Reason: "turn for " + item})
	}
	raw, err := json.Marshal(api.TeamQueueLanePolicy{HostSchedule: h})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO team_queue_settings(task_id,lane_policy_json) VALUES(?,?) ON CONFLICT(task_id) DO UPDATE SET lane_policy_json=excluded.lane_policy_json`, f.task.ID, string(raw))
}

// hostFree is the host-free notices about one entry sent to the handler.
func (f *waitFixture) hostFree(t *testing.T, entry string) []api.Message {
	t.Helper()
	var out []api.Message
	for _, m := range f.notices(t, f.handler, queueWaitHostFreeSubject) {
		if m.Envelope.Refs["entry"] == entry {
			out = append(out, m)
		}
	}
	return out
}

// hostFreeAll counts the hub's host-free notices to anyone.
func (f *waitFixture) hostFreeAll(t *testing.T) int {
	t.Helper()
	msgs, err := f.s.ListMessages(f.ctx, f.task.ID, 0, "", 500)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, m := range msgs {
		if m.Envelope != nil && m.Envelope.Subject == queueWaitHostFreeSubject && m.From.Node == api.BrokerNode {
			n++
		}
	}
	return n
}

// sweepAll runs one wait sweep and returns each entry's actions.
func (f *waitFixture) sweepAll(t *testing.T) map[string][]string {
	t.Helper()
	steps, err := f.s.QueueWaitSweep(f.ctx, f.clock)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	out := map[string][]string{}
	for _, step := range steps {
		if step.MessageSeq == 0 {
			t.Fatalf("step %+v", step)
		}
		out[step.EntryID] = append(out[step.EntryID], step.Action)
	}
	return out
}

// hostRecord is the waiting entry's host-free columns.
func (f *waitFixture) hostRecord(t *testing.T, entry string) (seen, freed string, seq int64) {
	t.Helper()
	if err := f.s.db.QueryRow(`SELECT host_seen_moved_at,host_freed_at,host_freed_seq FROM team_queue_waits WHERE task_id=? AND entry_id=? AND on_entry_id=?`, f.task.ID, entry, api.TeamQueueWaitHostKey).Scan(&seen, &freed, &seq); err != nil {
		t.Fatal(err)
	}
	return seen, freed, seq
}

// sweepWithoutWriteLock runs one sweep while the write lock is held and
// fails if the sweep waits for it or takes a step.
func (f *waitFixture) sweepWithoutWriteLock(t *testing.T) {
	t.Helper()
	f.s.writeMu.Lock()
	done := make(chan error, 1)
	go func() {
		steps, err := f.s.QueueWaitSweep(f.ctx, f.clock)
		if err == nil && len(steps) != 0 {
			err = fmt.Errorf("steps %v", steps)
		}
		done <- err
	}()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		err = errors.New("the sweep waited for the write lock")
	}
	f.s.writeMu.Unlock()
	if err != nil {
		<-done
		t.Fatal(err)
	}
}

func (f *waitFixture) itemStatus(t *testing.T, item string) string {
	t.Helper()
	var status string
	if err := f.s.db.QueryRow(`SELECT status FROM work_items WHERE task_id=? AND id=?`, f.task.ID, item).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// wi_ded4f8b27ffaf172 h1, h3, h4, h5 (the incident of 2026-12-23): the host
// holder's matrix run ends, then its team closes, while one entry waits on
// host admission. The primary handler is told on the next tick, once, in a
// directed notice naming the waiting entry and item, when the host freed up
// and each live grant with its item's status and closed team. Nothing is
// granted, cleared, resumed or revoked, the waiting lead and the owner helper
// are not told, repeated ticks and a restart post nothing more, and the
// 60 minute report still follows the bound after the move.
func TestQueueWaitHostFreeTellsHandlerOnNextTick(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	predLead := f.predTeam(t)
	holder := f.hostRun(t, "holder-verifier", "mini")
	f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
	f.grantHost(t, f.items[0].ID)
	f.clock = f.clock.Add(time.Minute)
	setAt := f.clock
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	before := f.messageCount(t)
	for _, after := range []time.Duration{1, 10, 20} {
		f.clock = setAt.Add(after * time.Minute)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("queued %v minutes in: %v", after, steps)
		}
	}
	if seen, freed, seq := f.hostRecord(t, f.waiting.ID); seen != ts(setAt) || freed != "" || seq != 0 || f.messageCount(t) != before {
		t.Fatalf("while queued: seen %q freed %q seq %d, %d messages", seen, freed, seq, f.messageCount(t)-before)
	}
	// The holder's matrix ends, then its team is closed with no handoff.
	f.clock = setAt.Add(30 * time.Minute)
	ended := f.clock
	f.lockReport(t, holder, nil)
	f.clock = ended.Add(5 * time.Second)
	f.closeTeam(t, f.items[0].ID, holder, predLead)
	// The holder's own run-ended notice (postMatrixRunEnded) is already
	// posted; from here only the host-free notice may be added.
	before = f.messageCount(t)
	f.clock = ended.Add(15 * time.Second)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-host-free" {
		t.Fatalf("next tick after the matrix ended: %v", steps)
	}
	got := f.hostFree(t, f.waiting.ID)
	if len(got) != 1 {
		t.Fatalf("%d host-free notices", len(got))
	}
	text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
	for _, want := range []string{
		"Queue entry " + f.waiting.ID + " (item " + f.items[1].ID + ") waits on host admission (Paused for: " + waitPause + ")",
		"nothing the hub can see is ahead of it any more",
		"The host freed up at " + ts(ended) + ", when what was ahead of it left the host queue.",
		"Live host turn grants (1): " + f.items[0].ID + " (item status " + f.itemStatus(t, f.items[0].ID) + ", team closed, granted at " + ts(setAt.Add(-time.Minute)) + ").",
		"This notice grants nothing: a granted team may still be running checks outside the host lock, so check each grant's team before the next grant",
		fmt.Sprintf("tt team queue wait clear --task %s --entry %s --on host", f.task.ID, f.waiting.ID),
		"Nothing was cleared, resumed, granted or revoked, and the waiting lead was not told.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("notice lacks %q: %s", want, text)
		}
	}
	if got[0].To != f.handler.ID || refs["activity"] != "queue_wait_host_free" || refs["freedAt"] != ts(ended) || refs["freedBy"] != "" || refs["predecessorKind"] != api.TeamQueueWaitOnHost ||
		refs["entry"] != f.waiting.ID || refs["item"] != f.items[1].ID || refs["resume"] != api.TeamQueueWaitResumeHandler {
		t.Fatalf("to %s refs %v", got[0].To, refs)
	}
	if seen, freed, seq := f.hostRecord(t, f.waiting.ID); seen != "" || freed != ts(ended) || seq != got[0].Seq {
		t.Fatalf("after the notice: seen %q freed %q seq %d", seen, freed, seq)
	}
	// Nothing else was told or changed.
	if f.messageCount(t) != before+1 || len(f.notices(t, helper, queueWaitHostFreeSubject)) != 0 || f.state(t) != api.TeamQueueWaitWaiting {
		t.Fatalf("%d messages, state %s", f.messageCount(t)-before, f.state(t))
	}
	if policy, err := loadQueueLanePolicy(f.ctx, f.s.db, f.task.ID); err != nil || policy.HostSchedule.Grant(f.items[0].ID) == nil {
		t.Fatalf("the grant changed: %+v %v", policy, err)
	}
	if listed := f.waitingEntry(t); len(listed.Waits) != 1 || listed.Waits[0].OnKind != api.TeamQueueWaitOnHost {
		t.Fatalf("the wait changed: %+v", listed.Waits)
	}
	for i := 0; i < 3; i++ {
		f.clock = f.clock.Add(15 * time.Second)
		f.sweepWithoutWriteLock(t)
	}
	f.reopen(t)
	f.clock = f.clock.Add(15 * time.Second)
	if steps := f.sweep(t); len(steps) != 0 || len(f.hostFree(t, f.waiting.ID)) != 1 {
		t.Fatalf("after a reopen: %v", steps)
	}
	// The 60 minute report is unchanged: the bound after the move.
	f.clock = ended.Add(queueWaitHostBound - time.Minute)
	if steps := f.sweep(t); len(steps) != 0 {
		t.Fatalf("before the bound: %v", steps)
	}
	f.clock = ended.Add(queueWaitHostBound)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
		t.Fatalf("at the bound: %v", steps)
	}
	for _, to := range []api.Agent{helper, f.handler} {
		if got := f.hostReported(t, to); len(got) != 1 || got[0].Envelope.Refs["movedAt"] != ts(ended) {
			t.Fatalf("gate reports to %s: %+v", to.Name, got)
		}
	}
	if len(f.hostFree(t, f.waiting.ID)) != 1 {
		t.Fatal("a second host-free notice")
	}
}

// wi_ded4f8b27ffaf172 h1, h5: two host waits in order. When the holder's run
// ends only the front wait is told; the second is told once it reaches the
// front, when the first is cleared, at the clear's time.
func TestQueueWaitHostFreeTellsOnlyTheFrontWait(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.predTeam(t)
	holder := f.hostRun(t, "holder-verifier", "mini")
	f.lockReport(t, holder, holderWait("wi_0000000000000077", f.clock))
	first := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.pred.ID, WaitOnEntryID: api.TeamQueueWaitHostKey, WaitReason: "behind the holder",
		HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, first); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(time.Minute)
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	f.clock = f.clock.Add(time.Minute)
	if steps := f.sweepAll(t); len(steps) != 0 {
		t.Fatalf("both queued: %v", steps)
	}
	f.clock = f.clock.Add(10 * time.Minute)
	ended := f.clock
	f.lockReport(t, holder, nil)
	f.clock = ended.Add(15 * time.Second)
	if steps := f.sweepAll(t); len(steps) != 1 || len(steps[f.pred.ID]) != 1 || steps[f.pred.ID][0] != "wait-host-free" {
		t.Fatalf("after the holder left: %v", steps)
	}
	if front, second := f.hostFree(t, f.pred.ID), f.hostFree(t, f.waiting.ID); len(front) != 1 || len(second) != 0 || front[0].Envelope.Refs["freedAt"] != ts(ended) {
		t.Fatalf("%d front and %d second notices", len(front), len(second))
	}
	// The second moved up behind the first: recorded, not told.
	if seen, freed, _ := f.hostRecord(t, f.waiting.ID); seen != ts(ended) || freed != "" {
		t.Fatalf("second record: seen %q freed %q", seen, freed)
	}
	f.clock = f.clock.Add(15 * time.Second)
	if steps := f.sweepAll(t); len(steps) != 0 {
		t.Fatalf("repeat: %v", steps)
	}
	f.clock = f.clock.Add(5 * time.Minute)
	cleared := f.clock
	if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.pred.ID, WaitOnEntryID: api.TeamQueueWaitHostKey,
		HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}); err != nil {
		t.Fatal(err)
	}
	f.clock = cleared.Add(15 * time.Second)
	if steps := f.sweepAll(t); len(steps) != 1 || len(steps[f.waiting.ID]) != 1 || steps[f.waiting.ID][0] != "wait-host-free" {
		t.Fatalf("after the front cleared: %v", steps)
	}
	second := f.hostFree(t, f.waiting.ID)
	if len(second) != 1 || second[0].Envelope.Refs["freedAt"] != ts(cleared) || !strings.Contains(second[0].Envelope.Body.Text, "The host freed up at "+ts(cleared)) ||
		!strings.Contains(second[0].Envelope.Body.Text, "No host schedule is set, so no host turn grant is live.") {
		t.Fatalf("second notice %+v", second)
	}
	f.clock = f.clock.Add(15 * time.Second)
	if steps := f.sweepAll(t); len(steps) != 0 || len(f.hostFree(t, f.pred.ID)) != 1 {
		t.Fatalf("after both: %v", steps)
	}
}

// wi_ded4f8b27ffaf172 h3, h5: a run that ends while its item's grant and team
// are still live. The handler is told, the notice names the grant with its
// team open and says the granted team may still run checks outside the host
// lock, and the grant stays.
func TestQueueWaitHostFreeWithALiveGrantAndTeam(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.predTeam(t)
	holder := f.hostRun(t, "holder-verifier", "mini")
	f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
	f.grantHost(t, f.items[0].ID, "wi_0000000000000077")
	granted := f.clock
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	f.clock = f.clock.Add(time.Minute)
	f.sweep(t)
	f.clock = f.clock.Add(20 * time.Minute)
	ended := f.clock
	f.lockReport(t, holder, nil)
	f.clock = ended.Add(15 * time.Second)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-host-free" {
		t.Fatalf("steps %v", steps)
	}
	got := f.hostFree(t, f.waiting.ID)
	if len(got) != 1 {
		t.Fatalf("%d notices", len(got))
	}
	want := fmt.Sprintf("Live host turn grants (2): %s (item status %s, team open, granted at %s); wi_0000000000000077 (item status not found, no team launched, granted at %s).",
		f.items[0].ID, f.itemStatus(t, f.items[0].ID), ts(granted), ts(granted))
	if text := got[0].Envelope.Body.Text; !strings.Contains(text, want) || !strings.Contains(text, "a granted team may still be running checks outside the host lock") {
		t.Fatalf("notice lacks %q: %s", want, text)
	}
	if policy, err := loadQueueLanePolicy(f.ctx, f.s.db, f.task.ID); err != nil || len(policy.HostSchedule.Grants) != 2 {
		t.Fatalf("grants changed: %+v %v", policy, err)
	}
	// An expired schedule has no live grant.
	text, err := queueWaitHostGrantsText(f.ctx, f.s.db, f.task.ID, granted.Add(25*time.Hour))
	if err != nil || text != "The host schedule is expired, so no host turn grant is live." {
		t.Fatalf("expired: %q %v", text, err)
	}
}

// wi_ded4f8b27ffaf172 h2, h5: a holder that closed, exited or was retired
// with no ending report moves nothing, but it leaves nothing ahead of a wait
// a tick saw queued: the handler is told once, saying so. The 60 minute
// report still runs from the set time, as before. After an earlier move that
// left the wait still queued, such a holder's leaving is told the same way,
// not dated at that earlier move.
func TestQueueWaitHostFreeHolderGoneWithoutEndingReport(t *testing.T) {
	for _, gone := range []string{api.AgentClosed, api.AgentExited, api.AgentRetired} {
		t.Run(gone, func(t *testing.T) {
			f := newWaitFixture(t)
			f.team(t)
			helper := f.helper(t)
			holder := f.hostRun(t, "holder-verifier", "mini")
			f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
			setAt := f.clock
			f.setOn(t, api.TeamQueueWaitHostKey, "", "")
			f.clock = setAt.Add(time.Minute)
			if steps := f.sweep(t); len(steps) != 0 {
				t.Fatalf("queued: %v", steps)
			}
			f.clock = setAt.Add(20 * time.Minute)
			f.exec(t, `UPDATE agents SET status=? WHERE id=?`, gone, holder.ID)
			f.clock = setAt.Add(20*time.Minute + 15*time.Second)
			seen := f.clock
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-host-free" {
				t.Fatalf("after the holder went: %v", steps)
			}
			got := f.hostFree(t, f.waiting.ID)
			if len(got) != 1 {
				t.Fatalf("%d notices", len(got))
			}
			text, refs := got[0].Envelope.Body.Text, got[0].Envelope.Refs
			for _, want := range []string{"closed, exited or was retired with no ending report, which moves nothing in the host queue",
				"a tick saw it ahead after the wait's last move up at " + ts(setAt), "this tick, at " + ts(seen) + ", saw nothing ahead", "No host schedule is set"} {
				if !strings.Contains(text, want) {
					t.Fatalf("notice lacks %q: %s", want, text)
				}
			}
			if refs["freedAt"] != ts(seen) || refs["freedBy"] != "no-ending-report" {
				t.Fatalf("refs %v", refs)
			}
			for i := 0; i < 3; i++ {
				f.clock = f.clock.Add(time.Minute)
				f.sweepWithoutWriteLock(t)
			}
			f.clock = setAt.Add(queueWaitHostBound)
			if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" {
				t.Fatalf("at the bound: %v", steps)
			}
			if got := f.hostReported(t, helper); len(got) != 1 || got[0].Envelope.Refs["movedAt"] != "" {
				t.Fatalf("gate reports %+v", got)
			}
			if len(f.hostFree(t, f.waiting.ID)) != 1 {
				t.Fatal("told twice")
			}
		})
	}
	t.Run("after an earlier move", func(t *testing.T) {
		f := newWaitFixture(t)
		f.team(t)
		holder := f.hostRun(t, "holder-verifier", "mini")
		f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
		earlier := api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_set", EntryID: f.pred.ID, WaitOnEntryID: api.TeamQueueWaitHostKey, WaitReason: "first in line",
			HandlerAgentID: f.handler.ID, HandlerRunID: f.handler.RunID}
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, earlier); err != nil {
			t.Fatal(err)
		}
		f.clock = f.clock.Add(time.Minute)
		f.setOn(t, api.TeamQueueWaitHostKey, "", "")
		f.clock = f.clock.Add(time.Minute)
		f.sweep(t)
		f.clock = f.clock.Add(5 * time.Minute)
		moved := f.clock
		if _, err := f.s.TeamQueueAction(f.ctx, f.task.ID, api.TeamQueueRequest{RequestID: api.NewID("req"), Operation: "wait_clear", EntryID: f.pred.ID, WaitOnEntryID: api.TeamQueueWaitHostKey}); err != nil {
			t.Fatal(err)
		}
		f.clock = moved.Add(15 * time.Second)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("moved up, still behind the holder: %v", steps)
		}
		if seen, _, _ := f.hostRecord(t, f.waiting.ID); seen != ts(moved) {
			t.Fatalf("seen %q after the move", seen)
		}
		f.clock = moved.Add(10 * time.Minute)
		f.exec(t, `UPDATE agents SET status='closed' WHERE id=?`, holder.ID)
		f.clock = moved.Add(10*time.Minute + 15*time.Second)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-host-free" {
			t.Fatalf("after the holder closed: %v", steps)
		}
		got := f.hostFree(t, f.waiting.ID)
		if len(got) != 1 || got[0].Envelope.Refs["freedBy"] != "no-ending-report" || got[0].Envelope.Refs["freedAt"] != ts(f.clock) ||
			!strings.Contains(got[0].Envelope.Body.Text, "last move up at "+ts(moved)) {
			t.Fatalf("notice %+v", got)
		}
	})
}

// wi_ded4f8b27ffaf172 h4, h5: a wait set while nothing is ahead posts and
// writes nothing, tick after tick, until a later move; each later move that
// leaves nothing ahead is told once, across repeated ticks and hub restarts;
// a queued tick that sees no new move writes nothing; and with no primary
// handler nothing is read for the notice or written, and the 60 minute report
// is unchanged.
func TestQueueWaitHostFreeOncePerMove(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	helper := f.helper(t)
	setAt := f.clock
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	before := f.messageCount(t)
	for _, after := range []time.Duration{1, 15, 30, 59} {
		f.clock = setAt.Add(after * time.Minute)
		f.sweepWithoutWriteLock(t)
	}
	if seen, freed, seq := f.hostRecord(t, f.waiting.ID); seen != "" || freed != "" || seq != 0 || f.messageCount(t) != before {
		t.Fatalf("set while free: seen %q freed %q seq %d, %d messages", seen, freed, seq, f.messageCount(t)-before)
	}
	// The gate report at the set time's bound is unchanged.
	f.clock = setAt.Add(queueWaitHostBound)
	if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-overdue" || len(f.hostReported(t, helper)) != 1 || len(f.hostFree(t, f.waiting.ID)) != 0 {
		t.Fatalf("at the bound: %v", steps)
	}
	// A later holder comes: the first queued tick records it, later queued
	// ticks write nothing.
	holder := f.hostRun(t, "holder-verifier", "mini")
	for move := 1; move <= 2; move++ {
		f.clock = f.clock.Add(time.Minute)
		f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
		f.clock = f.clock.Add(15 * time.Second)
		if steps := f.sweep(t); len(steps) != 0 {
			t.Fatalf("move %d queued: %v", move, steps)
		}
		f.clock = f.clock.Add(15 * time.Second)
		f.sweepWithoutWriteLock(t)
		f.clock = f.clock.Add(10 * time.Minute)
		ended := f.clock
		f.lockReport(t, holder, nil)
		// A restart between the move and the next tick loses nothing.
		f.reopen(t)
		f.clock = ended.Add(15 * time.Second)
		if steps := f.sweep(t); len(steps) != 1 || steps[0] != "wait-host-free" {
			t.Fatalf("move %d: %v", move, steps)
		}
		got := f.hostFree(t, f.waiting.ID)
		if len(got) != move || got[move-1].Envelope.Refs["freedAt"] != ts(ended) {
			t.Fatalf("move %d: %d notices", move, len(got))
		}
		f.reopen(t)
		for i := 0; i < 2; i++ {
			f.clock = f.clock.Add(15 * time.Second)
			f.sweepWithoutWriteLock(t)
		}
		if n := len(f.hostFree(t, f.waiting.ID)); n != move {
			t.Fatalf("move %d: %d notices after repeats", move, n)
		}
	}
	// With no primary handler the move is not told, and nothing is written.
	f.exec(t, `UPDATE agents SET status='retired' WHERE id=?`, f.handler.ID)
	f.clock = f.clock.Add(time.Minute)
	f.lockReport(t, holder, holderWait(f.items[0].ID, f.clock))
	f.clock = f.clock.Add(15 * time.Second)
	f.sweepWithoutWriteLock(t)
	f.clock = f.clock.Add(10 * time.Minute)
	f.lockReport(t, holder, nil)
	f.clock = f.clock.Add(15 * time.Second)
	f.sweepWithoutWriteLock(t)
	if seen, _, _ := f.hostRecord(t, f.waiting.ID); seen != "" || f.hostFreeAll(t) != 2 || len(f.hostFree(t, f.waiting.ID)) != 2 || len(f.notices(t, helper, queueWaitHostFreeSubject)) != 0 {
		t.Fatalf("no handler: seen %q, %d host-free notices in all", seen, f.hostFreeAll(t))
	}
}

// wi_ded4f8b27ffaf172: a wait table made before the host-free columns gains
// them on open, its rows kept with empty records, and a second open changes
// nothing.
func TestQueueWaitHostFreeColumnsMigrate(t *testing.T) {
	f := newWaitFixture(t)
	f.team(t)
	f.setOn(t, api.TeamQueueWaitHostKey, "", "")
	f.exec(t, `ALTER TABLE team_queue_waits DROP COLUMN host_seen_moved_at`)
	f.exec(t, `ALTER TABLE team_queue_waits DROP COLUMN host_freed_at`)
	f.exec(t, `ALTER TABLE team_queue_waits DROP COLUMN host_freed_seq`)
	for i := 0; i < 2; i++ {
		f.reopen(t)
		if seen, freed, seq := f.hostRecord(t, f.waiting.ID); seen != "" || freed != "" || seq != 0 || f.state(t) != api.TeamQueueWaitWaiting {
			t.Fatalf("open %d: seen %q freed %q seq %d", i, seen, freed, seq)
		}
	}
}
