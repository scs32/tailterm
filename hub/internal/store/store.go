// Package store persists tasks, agents, messages, and events in SQLite and
// notifies long-poll waiters when a task changes.
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/scs32/tailterm/hub/internal/api"
)

// Global is the notifier key for changes to any task.
const Global = "*"

type Store struct {
	// writeMu serializes writes; it times how long each Lock waited so the
	// hub's minute timing line can report write-lock contention.
	writeMu    timedMutex
	jevEnabled atomic.Bool
	MaxAgents  int
	db         *sql.DB
	mu         sync.Mutex
	waiters    map[string]chan struct{}
	now        func() time.Time
	// Stall explainer thresholds; zero uses the defaults. Tests inject them.
	queueIdleThreshold time.Duration
	queueStallGrace    time.Duration
}

// The page cache (128 MiB, of the hub container's 512) and the memory map keep
// repeated reads of a multi-gigabyte database out of the kernel: with SQLite's
// 2 MiB default the hub spent most of a CPU re-reading cached pages while every
// request waited for the one connection. Mapped pages are reclaimable file
// memory; SQLite lowers the map size to its compiled limit.
const schema = `
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
PRAGMA foreign_keys=ON;
PRAGMA cache_size=-131072;
PRAGMA mmap_size=8589934592;
CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY, name TEXT NOT NULL, goal TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL, created_at TEXT NOT NULL, created_node TEXT NOT NULL,
  created_user TEXT NOT NULL, closed_at TEXT
);
CREATE TABLE IF NOT EXISTS agents (
  id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES tasks(id),
  name TEXT NOT NULL, host TEXT NOT NULL, session TEXT NOT NULL,
  runtime TEXT NOT NULL DEFAULT '', cwd TEXT NOT NULL DEFAULT '',
  parent_agent_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, last_event_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS agents_task ON agents(task_id);
CREATE TABLE IF NOT EXISTS messages (
  seq INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL REFERENCES tasks(id),
  from_agent TEXT NOT NULL DEFAULT '', from_node TEXT NOT NULL, from_user TEXT NOT NULL,
  to_agent TEXT NOT NULL DEFAULT '', text TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_task ON messages(task_id, seq);
CREATE INDEX IF NOT EXISTS messages_task_to ON messages(task_id, to_agent, seq);
CREATE TABLE IF NOT EXISTS events (
  seq INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL,
  kind TEXT NOT NULL, agent_id TEXT NOT NULL DEFAULT '', text TEXT NOT NULL DEFAULT '',
  data TEXT NOT NULL DEFAULT '', by_node TEXT NOT NULL, by_user TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS events_task ON events(task_id, seq);
CREATE TABLE IF NOT EXISTS read_cursors (
  task_id TEXT NOT NULL, agent_id TEXT NOT NULL, up_to INTEGER NOT NULL,
  PRIMARY KEY (task_id, agent_id)
);
`

// Open opens or creates the database at path. Use ":memory:" for tests.
func Open(path string) (*Store, error) {
	dsn := path
	if path == ":memory:" {
		dsn = "file::memory:?cache=shared"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{MaxAgents: api.MaxAgentsPerTask, db: db, waiters: map[string]chan struct{}{}, now: func() time.Time { return time.Now().UTC() }}
	// Broker phase 3: close the legacy follow-through once, with provenance.
	if err := s.retireLegacyFollowThrough(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("retire legacy follow-through: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// timedMutex is a sync.Mutex that counts its Lock calls and sums how long each
// waited for the lock.
type timedMutex struct {
	mu        sync.Mutex
	locks     atomic.Int64
	waitNanos atomic.Int64
}

func (m *timedMutex) Lock() {
	start := time.Now()
	m.mu.Lock()
	m.waitNanos.Add(int64(time.Since(start)))
	m.locks.Add(1)
}

func (m *timedMutex) Unlock() { m.mu.Unlock() }

// PoolStats are cumulative counters for the store's one database connection
// and its write lock, read by the hub's minute timing line, which diffs them.
type PoolStats struct {
	// WaitCount and WaitDuration are database/sql's waits for the connection;
	// InUse is whether the connection is checked out now.
	WaitCount    int64
	WaitDuration time.Duration
	InUse        int
	// WriteLocks counts write-lock acquisitions and WriteLockWait sums the
	// time each waited for the lock.
	WriteLocks    int64
	WriteLockWait time.Duration
}

// PoolStats reads the connection pool and write-lock counters.
func (s *Store) PoolStats() PoolStats {
	db := s.db.Stats()
	return PoolStats{WaitCount: db.WaitCount, WaitDuration: db.WaitDuration, InUse: db.InUse,
		WriteLocks: s.writeMu.locks.Load(), WriteLockWait: time.Duration(s.writeMu.waitNanos.Load())}
}

// Changed returns a channel closed the next time the given task (or Global) changes.
func (s *Store) Changed(key string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.waiters[key]
	if !ok {
		ch = make(chan struct{})
		s.waiters[key] = ch
	}
	return ch
}

func (s *Store) notify(taskID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range []string{taskID, Global} {
		if ch, ok := s.waiters[key]; ok {
			close(ch)
			delete(s.waiters, key)
		}
	}
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func validRunID(id string) bool {
	if len(id) != 20 || !strings.HasPrefix(id, "run_") {
		return false
	}
	for _, r := range id[4:] {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

// Tasks

// goalItemRE matches a work-item id in a project goal, with its project when
// written in the qualified form tsk_X/wi_Y.
var goalItemRE = regexp.MustCompile(`\b(?:(tsk_[0-9a-f]{16})/)?(wi_[0-9a-f]{16})\b`)

// checkGoalItems refuses a goal that names another project's work item
// without its project, so no briefing sends an agent to a 404. A qualified
// tsk_X/wi_Y is accepted as written: X may live on another hub, and an item's
// existence can change after the goal is saved.
func (s *Store) checkGoalItems(ctx context.Context, taskID, goal string) error {
	for _, m := range goalItemRE.FindAllStringSubmatch(goal, -1) {
		if m[1] != "" {
			continue
		}
		var local int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM work_items WHERE id=? AND task_id=?`, m[2], taskID).Scan(&local); err != nil {
			return err
		}
		if local == 0 {
			return fmt.Errorf("%w: goal names work item %s, which is not an item of this project; write it with its project as tsk_X/%s", api.ErrInvalid, m[2], m[2])
		}
	}
	return nil
}

func (s *Store) CreateTask(ctx context.Context, req api.CreateTaskRequest, by api.Caller) (api.Task, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !api.ValidTaskName(req.Name) || !api.ValidText(req.Goal, api.MaxTextLen) {
		return api.Task{}, api.ErrInvalid
	}
	if err := s.checkGoalItems(ctx, "", req.Goal); err != nil {
		return api.Task{}, err
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE status='open'`).Scan(&count); err != nil {
		return api.Task{}, err
	}
	if count >= api.MaxTasks {
		return api.Task{}, api.ErrLimit
	}
	maxNewAgents := 2
	if req.MaxNewAgents != nil {
		maxNewAgents = *req.MaxNewAgents
	}
	if maxNewAgents < 0 || maxNewAgents > api.MaxAgentsPerTask {
		return api.Task{}, api.ErrInvalid
	}
	if req.Orchestrator != "" && !api.ValidName(req.Orchestrator) {
		return api.Task{}, api.ErrInvalid
	}
	t := api.Task{PauseState: api.ProjectPauseActive, Orchestrator: req.Orchestrator, Swarm: req.Swarm, MaxNewAgents: maxNewAgents, AllowAgentSpawn: req.AllowAgentSpawn, ID: api.NewID("tsk"), Name: req.Name, Goal: req.Goal, Status: api.TaskOpen, CreatedAt: s.now(), CreatedBy: by}
	_, err := s.db.ExecContext(ctx, `INSERT INTO tasks (id,name,goal,status,created_at,created_node,created_user,allow_agent_spawn,max_new_agents,swarm,orchestrator) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Name, t.Goal, t.Status, ts(t.CreatedAt), by.Node, by.User, t.AllowAgentSpawn, t.MaxNewAgents, t.Swarm, t.Orchestrator)
	if err != nil {
		return api.Task{}, err
	}
	if _, err := s.addEvent(ctx, t.ID, api.EventTaskCreated, "", t.Name, nil, by); err != nil {
		return api.Task{}, err
	}
	return t, nil
}

func scanTask(row interface{ Scan(...any) error }) (api.Task, error) {
	var t api.Task
	var created, paused string
	var closed sql.NullString
	err := row.Scan(&t.ID, &t.Name, &t.Goal, &t.Status, &created, &t.CreatedBy.Node, &t.CreatedBy.User, &closed, &t.AllowAgentSpawn, &t.MaxNewAgents, &t.Swarm, &t.Orchestrator, &t.LeadRevision, &t.CleanupPending, &t.PauseState, &t.LifecycleGeneration, &t.PauseGeneration, &t.PauseCleanupPending, &t.PauseHandoffPending, &paused, &t.PrimaryHandlerID, &t.HandlerRevision)
	if err != nil {
		return t, err
	}
	t.CreatedAt = parseTS(created)
	if closed.Valid {
		c := parseTS(closed.String)
		t.ClosedAt = &c
	}
	if paused != "" {
		p := parseTS(paused)
		t.PausedAt = &p
	}
	return t, nil
}

const taskCols = `tasks.id,tasks.name,tasks.goal,tasks.status,tasks.created_at,tasks.created_node,tasks.created_user,tasks.closed_at,tasks.allow_agent_spawn,tasks.max_new_agents,tasks.swarm,tasks.orchestrator,tasks.lead_revision,
CASE WHEN tasks.status='closed' THEN (SELECT count(*) FROM agents WHERE task_id=tasks.id AND cleanup_done=0) ELSE 0 END,
tasks.pause_state,tasks.lifecycle_generation,tasks.pause_generation,
CASE WHEN tasks.pause_state<>'active' THEN (SELECT count(*) FROM project_pause_targets pt JOIN project_pause_cycles pc ON pc.id=pt.cycle_id JOIN agents pa ON pa.id=pt.agent_id AND pa.run_id=pt.run_id WHERE pc.task_id=tasks.id AND pc.pause_generation=tasks.pause_generation AND pa.cleanup_done=0) ELSE 0 END,
CASE WHEN tasks.pause_state<>'active' THEN (SELECT count(*) FROM project_pause_targets pt JOIN project_pause_cycles pc ON pc.id=pt.cycle_id WHERE pc.task_id=tasks.id AND pc.pause_generation=tasks.pause_generation AND (pt.service_verified=0 OR pt.service_disposition='unresolved')) ELSE 0 END,
tasks.paused_at,tasks.primary_handler_id,tasks.handler_revision`

func (s *Store) GetTask(ctx context.Context, id string) (api.Task, error) {
	t, err := scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, api.ErrNotFound
	}
	return t, err
}

func (s *Store) ListTasks(ctx context.Context) ([]api.Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTask(ctx context.Context, id string, req api.UpdateTaskRequest, by api.Caller) (api.Task, error) {
	if req.Status != nil && *req.Status == api.TaskClosed {
		return s.CloseTask(ctx, id, by)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return t, err
	}
	if req.Name != nil {
		if !api.ValidTaskName(*req.Name) {
			return t, api.ErrInvalid
		}
		t.Name = *req.Name
	}
	if req.Goal != nil {
		if !api.ValidText(*req.Goal, api.MaxTextLen) {
			return t, api.ErrInvalid
		}
		// Settings saves resend the goal unchanged; only a new goal is checked.
		if *req.Goal != t.Goal {
			if err := s.checkGoalItems(ctx, id, *req.Goal); err != nil {
				return t, err
			}
		}
		t.Goal = *req.Goal
	}
	if req.Status != nil {
		switch *req.Status {
		case api.TaskOpen:
			t.Status = api.TaskOpen
			t.ClosedAt = nil
		default:
			return t, api.ErrInvalid
		}
	}
	if req.Orchestrator != nil {
		if t.PauseState != api.ProjectPauseActive {
			return t, fmt.Errorf("%w: project lead changes are blocked while the project is paused", api.ErrConflict)
		}
		if *req.Orchestrator != "" && !api.ValidName(*req.Orchestrator) {
			return api.Task{}, api.ErrInvalid
		}
		if *req.Orchestrator != "" && *req.Orchestrator != t.Orchestrator {
			var token string
			var entryID string
			var reservedItem, reservationState string
			var generation int64
			err := s.db.QueryRowContext(ctx, `SELECT token,pause_generation,entry_id,item_id,state FROM team_launch_reservations WHERE task_id=?`, id).Scan(&token, &generation, &entryID, &reservedItem, &reservationState)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return t, err
			}
			allowSameItemLead := false
			if err == nil && generation == t.PauseGeneration && req.TeamLaunchToken == "" {
				itemID := reservedItem
				eligible := entryID == "" && reservationState == "launching"
				if entryID != "" {
					var state string
					if scanErr := s.db.QueryRowContext(ctx, `SELECT item_id,state FROM team_queue_entries WHERE task_id=? AND id=?`, id, entryID).Scan(&itemID, &state); scanErr != nil {
						return t, scanErr
					}
					eligible = state == "running"
				}
				if eligible {
					var bound int
					if scanErr := s.db.QueryRowContext(ctx, `SELECT count(*) FROM agents a JOIN agent_work_item_bindings b ON b.agent_id=a.id AND b.run_id=a.run_id WHERE a.task_id=? AND a.name=? COLLATE NOCASE AND a.status NOT IN ('closed','exited','retired') AND b.item_task_id=? AND b.item_id=?`, id, *req.Orchestrator, id, itemID).Scan(&bound); scanErr != nil {
						return t, scanErr
					}
					allowSameItemLead = bound == 1
				}
			}
			if err == nil && !allowSameItemLead && (token != req.TeamLaunchToken || generation != t.PauseGeneration) {
				return t, fmt.Errorf("%w: project team launch is reserved by another actor", api.ErrConflict)
			}
			if err == nil && entryID != "" && !allowSameItemLead {
				var frozen string
				if err := s.db.QueryRowContext(ctx, `SELECT launch_json FROM team_queue_entries WHERE task_id=? AND id=? AND state='launching'`, id, entryID).Scan(&frozen); err != nil {
					return t, fmt.Errorf("%w: queue launch plan is not frozen", api.ErrConflict)
				}
				var plan struct {
					Members []struct {
						Fields struct {
							Name string `json:"name"`
						} `json:"fields"`
					} `json:"members"`
				}
				if json.Unmarshal([]byte(frozen), &plan) != nil || len(plan.Members) == 0 || plan.Members[0].Fields.Name != *req.Orchestrator {
					return t, fmt.Errorf("%w: queued lead differs from frozen plan", api.ErrConflict)
				}
			}
		}
		if t.Orchestrator != *req.Orchestrator {
			t.LeadRevision++
		}
		t.Orchestrator = *req.Orchestrator
	}
	if req.Swarm != nil {
		t.Swarm = *req.Swarm
	}
	if req.AllowAgentSpawn != nil {
		t.AllowAgentSpawn = *req.AllowAgentSpawn
	}
	if req.MaxNewAgents != nil {
		if *req.MaxNewAgents < 0 || *req.MaxNewAgents > api.MaxAgentsPerTask {
			return t, api.ErrInvalid
		}
		t.MaxNewAgents = *req.MaxNewAgents
	}
	var closedAt any
	if t.ClosedAt != nil {
		closedAt = ts(*t.ClosedAt)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return t, err
	}
	defer tx.Rollback()
	var previousLead api.Agent
	if req.Orchestrator != nil {
		var oldName string
		if err = tx.QueryRowContext(ctx, `SELECT orchestrator FROM tasks WHERE id=?`, id).Scan(&oldName); err != nil {
			return t, err
		}
		if previousLead, err = outgoingLead(ctx, tx, id, oldName); err != nil {
			return t, err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET name=?, goal=?, status=?, closed_at=?, allow_agent_spawn=?,max_new_agents=?,swarm=?,orchestrator=?,lead_revision=? WHERE id=?`, t.Name, t.Goal, t.Status, closedAt, t.AllowAgentSpawn, t.MaxNewAgents, t.Swarm, t.Orchestrator, t.LeadRevision, id); err != nil {
		return t, err
	}
	if req.Orchestrator != nil && *req.Orchestrator != "" && req.TeamLaunchToken != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE team_launch_reservations SET state='launching' WHERE task_id=? AND token=? AND entry_id=''`, id, req.TeamLaunchToken); err != nil {
			return t, err
		}
	}
	// Broker phase 3: work sent to role:lead follows the lead.
	if req.Orchestrator != nil && previousLead.ID != "" {
		newLead, leadErr := leadAgent(ctx, tx, id, t.Orchestrator)
		if leadErr != nil {
			return t, leadErr
		}
		if newLead.ID != "" && newLead.ID != previousLead.ID {
			var itemID, state string
			var revision int64
			mappingErr := tx.QueryRowContext(ctx, `SELECT item_id,revision,state FROM item_team_leads WHERE task_id=? AND agent_id=? AND run_id=? AND state<>'closed'`, id, previousLead.ID, previousLead.RunID).Scan(&itemID, &revision, &state)
			if mappingErr != nil && !errors.Is(mappingErr, sql.ErrNoRows) {
				return t, mappingErr
			}
			if mappingErr == nil {
				var bound int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agent_work_item_bindings WHERE agent_id=? AND run_id=? AND item_task_id=? AND item_id=?`, newLead.ID, newLead.RunID, id, itemID).Scan(&bound); err != nil {
					return t, err
				}
				if bound != 1 || state != "running" || !newLead.Online || newLead.Status == api.AgentRetired {
					return t, fmt.Errorf("%w: replacement lead is not a live member of the same item", api.ErrConflict)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE item_team_leads SET agent_id=?,run_id=?,revision=revision+1 WHERE task_id=? AND item_id=? AND agent_id=? AND run_id=? AND revision=?`, newLead.ID, newLead.RunID, id, itemID, previousLead.ID, previousLead.RunID, revision); err != nil {
					return t, err
				}
			}
		}
		if err = s.handOffRoleObligations(ctx, tx, t, previousLead, newLead); err != nil {
			return t, err
		}
	}
	if err = tx.Commit(); err == nil {
		_, err = s.addEvent(ctx, id, "task_updated", "", t.Name, nil, by)
	}
	return t, err
}

// CloseTask closes every open agent and then the task.
func (s *Store) CloseTask(ctx context.Context, id string, by api.Caller) (api.Task, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return t, err
	}
	if t.Status == api.TaskClosed {
		return t, nil
	}
	agents, err := s.ListAgents(ctx, id)
	if err != nil {
		return t, err
	}
	for _, a := range agents {
		if a.Status != api.AgentClosed {
			if _, err := s.writeAgentStatus(ctx, a.ID, api.AgentClosed, by, true); err != nil {
				return t, err
			}
		}
	}
	for _, a := range agents {
		if !a.CleanupDone {
			t.CleanupPending++
		}
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return t, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET status=?, closed_at=? WHERE id=?`, api.TaskClosed, ts(now), id); err != nil {
		return t, err
	}
	t.Status = api.TaskClosed
	t.ClosedAt = &now
	affectedQueues, err := s.cancelQueuesForProjectTx(ctx, tx, id, by)
	if err != nil {
		return t, err
	}
	if _, err = s.insertEvent(ctx, tx, id, api.EventTaskClosed, "", t.Name, nil, by); err != nil {
		return t, err
	}
	if err = tx.Commit(); err == nil {
		s.notify(id)
		for _, targetID := range affectedQueues {
			if targetID != id {
				s.notify(targetID)
			}
		}
	}
	return t, err
}

// Agents

const agentCols = `id,task_id,name,host,session,runtime,cwd,parent_agent_id,role,status,title,created_at,last_event_at,run_id,last_seen_at,blocked_reason,blocked_text,cleanup_done,cleanup_error`

func scanAgent(row interface{ Scan(...any) error }) (api.Agent, error) {
	var a api.Agent
	var created, last, seen string
	err := row.Scan(&a.ID, &a.TaskID, &a.Name, &a.Host, &a.Session, &a.Runtime, &a.Cwd, &a.ParentAgentID, &a.Role, &a.Status, &a.Title, &created, &last, &a.RunID, &seen, &a.BlockedReason, &a.BlockedText, &a.CleanupDone, &a.CleanupError)
	a.CreatedAt, a.LastEventAt = parseTS(created), parseTS(last)
	a.LastSeenAt = parseTS(seen)
	a.Online = !a.LastSeenAt.IsZero() && time.Since(a.LastSeenAt) < 90*time.Second && a.Status != api.AgentExited && a.Status != api.AgentClosed
	return a, err
}

func (s *Store) AddAgent(ctx context.Context, taskID string, req api.AddAgentRequest, by api.Caller) (api.Agent, error) {
	if err := validRunRecord(req); err != nil {
		return api.Agent{}, err
	}
	return s.addAgent(ctx, taskID, req, by)
}

// recordRun keeps a handler or steward run's template digest, model and
// reasoning in the transaction that starts the run. Handler rotation compares
// a run's template with the current one; only a call that starts a run
// records, so replaying the launch of an existing legacy run never marks its
// older prompt current.
func recordRun(ctx context.Context, tx execer, a api.Agent, req api.AddAgentRequest, now time.Time) error {
	if err := recordHandlerRun(ctx, tx, a, req, now); err != nil {
		return err
	}
	return recordStewardRun(ctx, tx, a, req.TemplateDigest, now)
}

func (s *Store) addAgent(ctx context.Context, taskID string, req api.AddAgentRequest, by api.Caller) (api.Agent, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return api.Agent{}, err
	}
	if t.Status != api.TaskOpen {
		return api.Agent{}, api.ErrClosed
	}
	if t.PauseState == api.ProjectPauseActive && req.ResumeReceiptID != "" {
		var plan pendingResumeAdmission
		var admittedAt, state string
		err = s.db.QueryRowContext(ctx, `SELECT id,resume_receipt_id,resume_agent_id,resume_run_id,resume_name,selected_team_id,resume_admitted_at,state FROM project_pause_cycles WHERE task_id=? AND pause_generation=? AND resume_receipt_id=?`, taskID, t.PauseGeneration, req.ResumeReceiptID).Scan(
			&plan.CycleID, &plan.ReceiptID, &plan.AgentID, &plan.RunID, &plan.Name, &plan.SelectedTeam, &admittedAt, &state)
		if err != nil || state != "resumed" || admittedAt == "" || req.AgentID != plan.AgentID || req.ExpectedRunID != plan.RunID || req.Name != plan.Name || req.ParentAgentID != "" || req.Role != "" || req.WorkItem != nil || req.ExpectedLifecycleGeneration != t.LifecycleGeneration {
			return api.Agent{}, fmt.Errorf("%w: resume admission replay does not match the consumed exact lead run", api.ErrConflict)
		}
		existing, getErr := s.GetAgent(ctx, req.AgentID)
		if getErr != nil || existing.TaskID != taskID || existing.RunID != req.ExpectedRunID || existing.Name != req.Name {
			return api.Agent{}, fmt.Errorf("%w: resumed orchestrator run is not the saved exact admission", api.ErrConflict)
		}
		return existing, nil
	}
	var resumeAdmission *pendingResumeAdmission
	if t.PauseState == api.ProjectPauseResuming {
		plan, planErr := loadPendingResumeAdmission(ctx, s.db, taskID, t.PauseGeneration)
		if planErr != nil {
			return api.Agent{}, planErr
		}
		if req.ResumeReceiptID == "" || req.ResumeReceiptID != plan.ReceiptID || req.AgentID != plan.AgentID || req.ExpectedRunID != plan.RunID || req.Name != plan.Name || req.ParentAgentID != "" || req.Role != "" || req.WorkItem != nil {
			return api.Agent{}, fmt.Errorf("%w: only the exact planned fresh orchestrator may enter a resuming project", api.ErrConflict)
		}
		resumeAdmission = &plan
	} else if t.PauseState != api.ProjectPauseActive {
		return api.Agent{}, fmt.Errorf("%w: project is paused", api.ErrConflict)
	}
	if t.LifecycleGeneration != req.ExpectedLifecycleGeneration {
		return api.Agent{}, fmt.Errorf("%w: project lifecycle generation changed; refresh before admission", api.ErrConflict)
	}
	if req.Role != "" && !api.PersistentAgentRole(req.Role) {
		return api.Agent{}, api.ErrInvalid
	}
	if api.PersistentAgentRole(req.Role) && req.ParentAgentID != "" {
		return api.Agent{}, api.ErrInvalid
	}
	if api.PersistentAgentRole(req.Role) && req.WorkItem != nil {
		return api.Agent{}, api.ErrInvalid
	}
	if api.PersistentAgentRole(req.Role) && !api.ValidID(req.AgentID, "agt") {
		return api.Agent{}, api.ErrInvalid
	}
	if req.ExpectedRunID != "" && (!api.ValidID(req.AgentID, "agt") || !validRunID(req.ExpectedRunID)) {
		return api.Agent{}, api.ErrInvalid
	}
	queuePreallocated := false
	if req.ParentAgentID != "" {
		parent, err := s.GetAgent(ctx, req.ParentAgentID)
		if err != nil || parent.TaskID != taskID || parent.Status == api.AgentClosed || parent.Status == api.AgentExited || parent.Status == api.AgentRetired {
			return api.Agent{}, api.ErrInvalid
		}
		// AllowAgentSpawn gates extra-helper launches and unbound parented
		// requests (checked below, once this request's team-role
		// classification is known); a regular team member bound to a work
		// item (TeamRoleMember) is not an "extra" and may be admitted even
		// while extra spawning is disabled for the task.
	}
	if req.WorkItem != nil {
		if err := validatePreparedContextBundle(req.WorkItem); err != nil {
			return api.Agent{}, err
		}
		var reservedItem string
		var reservedEntry string
		var generation int64
		err := s.db.QueryRowContext(ctx, `SELECT item_id,pause_generation,entry_id FROM team_launch_reservations WHERE task_id=? AND item_id=?`, taskID, req.WorkItem.ItemID).Scan(&reservedItem, &generation, &reservedEntry)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return api.Agent{}, err
		}
		if errors.Is(err, sql.ErrNoRows) {
			var otherReservations int
			if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM team_launch_reservations WHERE task_id=?`, taskID).Scan(&otherReservations); err != nil {
				return api.Agent{}, err
			}
			if otherReservations != 0 {
				return api.Agent{}, fmt.Errorf("%w: item has no matching reserved team", api.ErrConflict)
			}
		}
		if err == nil && (reservedItem != req.WorkItem.ItemID || generation != t.PauseGeneration) {
			return api.Agent{}, fmt.Errorf("%w: agent admission conflicts with reserved team", api.ErrConflict)
		}
		if req.ExpectedRunID != "" && req.Role == "" && resumeAdmission == nil && req.ParentAgentID == "" && reservedEntry != "" {
			var frozen string
			if err := s.db.QueryRowContext(ctx, `SELECT launch_json FROM team_queue_entries WHERE task_id=? AND id=? AND state='launching'`, taskID, reservedEntry).Scan(&frozen); err != nil {
				return api.Agent{}, fmt.Errorf("%w: queue launch plan is not frozen", api.ErrConflict)
			}
			var plan struct {
				Members []struct {
					Fields struct {
						AgentID string `json:"agentId"`
						Name    string `json:"name"`
						Cwd     string `json:"cwd"`
					} `json:"fields"`
					State string `json:"state"`
					RunID string `json:"runId"`
				} `json:"members"`
			}
			if json.Unmarshal([]byte(frozen), &plan) != nil {
				return api.Agent{}, api.ErrConflict
			}
			for _, member := range plan.Members {
				if member.Fields.AgentID == req.AgentID && member.Fields.Name == req.Name && member.Fields.Cwd == req.Cwd && member.State == "uncertain" && member.RunID == req.ExpectedRunID {
					queuePreallocated = true
					break
				}
			}
			if !queuePreallocated {
				return api.Agent{}, fmt.Errorf("%w: exact queued member attempt is missing", api.ErrConflict)
			}
		}
	}
	if req.ExpectedRunID != "" && !api.PersistentAgentRole(req.Role) && resumeAdmission == nil && !queuePreallocated {
		return api.Agent{}, api.ErrInvalid
	}
	if req.AgentID != "" {
		if !api.ValidID(req.AgentID, "agt") {
			return api.Agent{}, api.ErrInvalid
		}
		if existing, err := s.GetAgent(ctx, req.AgentID); err == nil {
			if existing.TaskID != taskID {
				return api.Agent{}, api.ErrInvalid
			}
			if exact, retryErr := exactExistingQueueAdmission(s.db, ctx, taskID, req, existing); retryErr != nil {
				return api.Agent{}, retryErr
			} else if exact {
				return existing, nil
			}
			if existing.WorkItem != nil || (req.WorkItem != nil && req.Role == "") {
				return api.Agent{}, fmt.Errorf("%w: item-bound agents require a fresh name and identity", api.ErrConflict)
			}
			if (api.PersistentAgentRole(existing.Role) || api.PersistentAgentRole(req.Role)) &&
				(existing.Name != req.Name || existing.Host != req.Host || existing.Session != req.Session || existing.Runtime != req.Runtime || existing.Cwd != req.Cwd || existing.ParentAgentID != req.ParentAgentID || existing.Role != req.Role) {
				return api.Agent{}, fmt.Errorf("%w: database handler launch settings changed", api.ErrConflict)
			}
			if api.PersistentAgentRole(existing.Role) {
				if existing.Status == api.AgentClosed {
					return api.Agent{}, api.ErrClosed
				}
				if req.ExpectedRunID != "" && req.ExpectedRunID != existing.RunID {
					return api.Agent{}, fmt.Errorf("%w: database handler run changed; refresh before restarting", api.ErrConflict)
				}
				if existing.Status == api.AgentExited {
					if req.ExpectedRunID == "" {
						return api.Agent{}, fmt.Errorf("%w: exited database handler requires expectedRunId", api.ErrConflict)
					}
					var active int
					if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE task_id=? AND status NOT IN ('closed','exited')`, taskID).Scan(&active); err != nil {
						return api.Agent{}, err
					}
					if active >= s.MaxAgents {
						return api.Agent{}, api.ErrLimit
					}
					runID := api.NewID("run")
					tx, err := s.db.BeginTx(ctx, nil)
					if err != nil {
						return api.Agent{}, err
					}
					defer tx.Rollback()
					result, err := tx.ExecContext(ctx, `UPDATE agents SET run_id=?,status='starting',last_seen_at='',cleanup_done=0,cleanup_error='' WHERE id=? AND run_id=? AND status='exited'`, runID, existing.ID, req.ExpectedRunID)
					if err != nil {
						return api.Agent{}, err
					}
					changed, err := result.RowsAffected()
					if err != nil {
						return api.Agent{}, err
					}
					if changed != 1 {
						return api.Agent{}, fmt.Errorf("%w: database handler run changed during restart", api.ErrConflict)
					}
					if _, err = s.insertEvent(ctx, tx, taskID, api.EventAgentAdded, existing.ID, existing.Name, map[string]any{"runId": runID, "role": existing.Role}, by); err != nil {
						return api.Agent{}, err
					}
					restarted := existing
					restarted.RunID = runID
					if err = recordRun(ctx, tx, restarted, req, s.now()); err != nil {
						return api.Agent{}, err
					}
					if err = tx.Commit(); err != nil {
						return api.Agent{}, err
					}
					s.notify(taskID)
					return s.GetAgent(ctx, existing.ID)
				}
			}
			return existing, nil
		}
	}
	if !api.ValidName(req.Name) || !api.ValidName(req.Session) || req.Host == "" ||
		!api.ValidText(req.Host, 253) || !api.ValidText(req.Runtime, 128) || !api.ValidText(req.Cwd, 1024) {
		return api.Agent{}, api.ErrInvalid
	}
	if req.ParentAgentID != "" && !api.ValidID(req.ParentAgentID, "agt") {
		return api.Agent{}, api.ErrInvalid
	}
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents WHERE task_id=? AND status NOT IN ('closed','exited')`, taskID).Scan(&count); err != nil {
		return api.Agent{}, err
	}
	if count >= s.MaxAgents {
		return api.Agent{}, api.ErrLimit
	}
	// An exited participant may start a new run, retaining identity and inbox.
	var previousID string
	err = s.db.QueryRowContext(ctx, `SELECT id FROM agents WHERE task_id=? AND name=? AND status<>'closed' ORDER BY created_at LIMIT 1`, taskID, req.Name).Scan(&previousID)
	if err == nil {
		previous, e := s.GetAgent(ctx, previousID)
		if e != nil {
			return api.Agent{}, e
		}
		if api.PersistentAgentRole(req.Role) {
			return api.Agent{}, fmt.Errorf("%w: database handler restart requires its stable agentId and expectedRunId", api.ErrConflict)
		}
		if req.WorkItem != nil {
			return api.Agent{}, fmt.Errorf("%w: item-bound replacement requires a new agent name and identity", api.ErrConflict)
		}
		var priorBindings int
		if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_work_item_bindings WHERE agent_id=?`, previousID).Scan(&priorBindings); err != nil {
			return api.Agent{}, err
		}
		if priorBindings > 0 {
			return api.Agent{}, fmt.Errorf("%w: item-bound agents cannot restart into an unscoped session; create a fresh replacement", api.ErrConflict)
		}
		if previous.Status != api.AgentExited || previous.Host != req.Host || previous.ParentAgentID != req.ParentAgentID || previous.Role != req.Role {
			return api.Agent{}, api.ErrLimit
		}
		runID := api.NewID("run")
		_, err = s.db.ExecContext(ctx, `UPDATE agents SET session=?,runtime=?,cwd=?,run_id=?,status='starting',last_seen_at='',cleanup_done=0,cleanup_error='' WHERE id=?`, req.Session, req.Runtime, req.Cwd, runID, previousID)
		if err != nil {
			return api.Agent{}, err
		}
		_, err = s.addEvent(ctx, taskID, api.EventAgentAdded, previousID, req.Name, map[string]any{"runId": runID}, by)
		if err != nil {
			return api.Agent{}, err
		}
		return s.GetAgent(ctx, previousID)
	}
	if err != sql.ErrNoRows {
		return api.Agent{}, err
	}
	if req.ParentAgentID != "" && req.WorkItem == nil {
		// A parented agent with no work-item binding has no item to
		// classify a builder-vs-extra membership against, and no explicit
		// declaration is possible for it (TeamRole lives on the work-item
		// request). This is a known, disclosed limitation of the extra
		// allowance model, not silently resolved: such requests fall back
		// to task-wide accounting under AllowAgentSpawn, excluding closed
		// rows so a closed one frees its slot. It cannot benefit from
		// per-item isolation. Prefer a work-item-bound, explicitly
		// classified launch whenever one is possible.
		if !t.AllowAgentSpawn {
			return api.Agent{}, api.ErrAgentSpawnDisabled
		}
		var existing int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents a
WHERE a.task_id=? AND a.parent_agent_id<>'' AND a.status<>'closed'
AND NOT EXISTS (SELECT 1 FROM agent_work_item_bindings b WHERE b.agent_id=a.id)`,
			taskID).Scan(&existing); err != nil {
			return api.Agent{}, err
		}
		if existing >= t.MaxNewAgents {
			return api.Agent{}, api.ErrAgentSpawnLimit
		}
	}
	now := s.now()
	a := api.Agent{ID: req.AgentID, TaskID: taskID, Name: req.Name, Host: req.Host, Session: req.Session, Runtime: req.Runtime,
		Cwd: req.Cwd, ParentAgentID: req.ParentAgentID, Role: req.Role, Status: api.AgentStarting, CreatedAt: now, LastEventAt: now}
	if a.ID == "" {
		a.ID = api.NewID("agt")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, err
	}
	defer tx.Rollback()
	contextThrough, resolvedTeamRole, err := validateAgentWorkItemRequest(tx, ctx, taskID, req.ParentAgentID, req.WorkItem)
	if err != nil {
		return a, err
	}
	freshParentedItemBound := req.WorkItem != nil && req.ParentAgentID != "" && req.WorkItem.ReplacesAgentID == ""
	var intent *api.AllocationIntent
	if resumeAdmission != nil {
		a.RunID = resumeAdmission.RunID
	} else if freshParentedItemBound {
		// Independent review #2300/#2771/#2840/#2916 finding 5: a fresh
		// parented member OR extra admission must be authorized by a
		// durable, handler/lead-authored allocation intent recorded BEFORE
		// this call, bound to the exact preallocated agent identity, target
		// task, item, revision, work-order message, prepared context,
		// declared team role and a preallocated expected run ID that
		// becomes this admission's actual run (not merely a generated one
		// consumed incidentally). Self-declaration on the launch request
		// alone is not sufficient; absence, any mismatch, or a legacy
		// (pre-#2916) intent whose new fields are empty is rejected, not
		// silently bypassed. A replacement is exempt: it inherits its
		// predecessor's already-authorized classification, not a fresh one.
		if req.AgentID == "" {
			return a, fmt.Errorf("%w: a fresh parented member/extra admission requires a preallocated --agent-id bound to a recorded allocation intent", api.ErrConflict)
		}
		loaded, ierr := loadAllocationIntent(tx, ctx, req.AgentID)
		if ierr != nil {
			return a, ierr
		}
		if loaded == nil || loaded.ConsumedAt != nil || loaded.InvalidatedAt != nil {
			return a, fmt.Errorf("%w: no unconsumed allocation intent recorded for this agent identity", api.ErrConflict)
		}
		if loaded.TargetTaskID == "" || loaded.ContextDigest == "" || loaded.AuthorAgentID == "" || loaded.AuthorRunID == "" || loaded.ExpectedRunID == "" ||
			loaded.ExpectedLauncherAgentID == "" || loaded.ExpectedLauncherRunID == "" {
			return a, fmt.Errorf("%w: allocation intent predates the required expected-run/context/author/launcher binding and cannot authorize admission", api.ErrConflict)
		}
		contextDigestBytes := sha256.Sum256(req.WorkItem.ContextBundle)
		contextDigest := hex.EncodeToString(contextDigestBytes[:])
		if loaded.TargetTaskID != taskID || loaded.ItemTaskID != req.WorkItem.ItemTaskID || loaded.ItemID != req.WorkItem.ItemID ||
			loaded.ItemRevision != req.WorkItem.ItemRevision || loaded.WorkOrderMessage != req.WorkItem.WorkOrderMessage ||
			loaded.ContextDigest != contextDigest || loaded.TeamRole != resolvedTeamRole {
			return a, fmt.Errorf("%w: recorded allocation intent does not match this admission's exact target task/item/revision/order/context/team role", api.ErrConflict)
		}
		// Independent review #3003/#3010 finding 1: the actual launcher
		// performing this admission (ParentAgentID and its live run) must
		// match the intent's expected launcher exactly -- not merely be
		// recorded after the fact once it has already consumed the intent.
		// Any other active agent on the task holding the preallocated
		// --agent-id could otherwise consume an intent it was never
		// authorized to launch.
		var actualLauncherRunID string
		if err := tx.QueryRowContext(ctx, `SELECT run_id FROM agents WHERE id=?`, req.ParentAgentID).Scan(&actualLauncherRunID); err != nil {
			return a, err
		}
		if loaded.ExpectedLauncherAgentID != req.ParentAgentID || loaded.ExpectedLauncherRunID != actualLauncherRunID {
			return a, fmt.Errorf("%w: this launcher is not the one authorized by the recorded allocation intent", api.ErrConflict)
		}
		intent = loaded
		a.RunID = intent.ExpectedRunID
	} else if queuePreallocated {
		var reused int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM agents WHERE run_id=?`, req.ExpectedRunID).Scan(&reused); err != nil {
			return a, err
		}
		if reused != 0 {
			return a, fmt.Errorf("%w: preallocated team run is already present", api.ErrConflict)
		}
		a.RunID = req.ExpectedRunID
	} else {
		a.RunID = api.NewID("run")
	}
	if req.WorkItem != nil && req.ParentAgentID != "" && resolvedTeamRole == api.TeamRoleExtra && req.WorkItem.ReplacesAgentID == "" {
		// Extra-agent capacity is accounted per work item, on top of that
		// item's allocated team member(s), per owner clarification
		// (#2045/#2048): the "extra" allowance belongs to a bug/feature,
		// not the project as a whole, and closing an extra frees its slot.
		// Classification is the explicit resolvedTeamRole above (declared
		// by the caller, or inherited by a replacement) — never inferred
		// from binding/creation order — so a regular team member bound to
		// this item, however many already exist, never counts here. A
		// replacement (ReplacesAgentID set) is exempt from this gate
		// entirely: it continues the same already-reserved slot rather
		// than creating a new one, so it neither needs a free slot nor
		// consumes an extra one, and is not newly blocked by AllowAgentSpawn
		// being disabled after the original extra was admitted.
		// AllowAgentSpawn gates only this genuine fresh extra-helper case.
		if !t.AllowAgentSpawn {
			return a, api.ErrAgentSpawnDisabled
		}
		// A binding that has since been superseded by a replacement (some
		// other binding's replaces_agent_id points at it) must not be
		// double-counted alongside its replacement: they are one logical
		// continued slot, not two (independent review #2300/#2771 finding
		// 2). Only the live end of any replacement chain counts.
		//
		// A legacy parented binding predating this correction has
		// team_role='' -- unknown, not "member". Independent review
		// #2300/#2771 finding 4: excluding it from this count entirely
		// would silently refund the item's already-consumed allowance,
		// letting maxNewAgents fresh extras stack on top of open legacy
		// ones the owner's ceiling was meant to include. The conservative,
		// owner-ceiling-preserving choice is to count it as an extra until
		// an authorized migration/classification decision reclassifies it;
		// a parentless legacy binding is unambiguous (never an extra, then
		// or now) and is excluded exactly as before.
		var activeExtras int
		if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM agents a
JOIN agent_work_item_bindings b ON b.agent_id=a.id
WHERE a.task_id=? AND a.status<>'closed' AND b.item_task_id=? AND b.item_id=?
AND (b.team_role=? OR (b.team_role='' AND a.parent_agent_id<>''))
AND NOT EXISTS (SELECT 1 FROM agent_work_item_bindings r JOIN agents ra ON ra.id=r.agent_id WHERE r.replaces_agent_id=b.agent_id AND ra.status<>'closed')`,
			taskID, req.WorkItem.ItemTaskID, req.WorkItem.ItemID, api.TeamRoleExtra).Scan(&activeExtras); err != nil {
			return a, err
		}
		if activeExtras >= t.MaxNewAgents {
			return a, api.ErrAgentSpawnLimit
		}
	}
	stewardPending := false
	if a.Role == api.AgentRoleBacklogSteward {
		if stewardPending, err = admitStewardTx(ctx, tx, taskID, a.ID); err != nil {
			return a, err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agents (`+agentCols+`,steward_pending) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.TaskID, a.Name, a.Host, a.Session, a.Runtime, a.Cwd, a.ParentAgentID, a.Role, a.Status, a.Title, ts(now), ts(now), a.RunID, "", "", "", false, "", stewardPending)
	if err != nil {
		if a.Role == api.AgentRoleBacklogSteward {
			return a, stewardUniqueViolation(ctx, tx, taskID, err)
		}
		return a, err
	}
	if a.WorkItem, err = insertAgentWorkItemBinding(ctx, tx, a, req.WorkItem, contextThrough, resolvedTeamRole); err != nil {
		return a, err
	}
	if freshParentedItemBound {
		// Consume the intent atomically in this same transaction: it
		// authorizes exactly this one fresh admission, never a later one.
		// Launcher identity (the actual ParentAgentID performing this
		// spawn) is recorded separately from author identity so authorship
		// and launch provenance remain distinguishable even when an author
		// delegates the actual launch to a different agent.
		if _, err = tx.ExecContext(ctx, `UPDATE agent_allocation_intents SET consumed_at=?, consumed_by_run_id=?, launcher_agent_id=?, launcher_run_id=(SELECT run_id FROM agents WHERE id=?) WHERE agent_id=?`,
			ts(now), a.RunID, req.ParentAgentID, req.ParentAgentID, req.AgentID); err != nil {
			return a, err
		}
	}
	if err = s.pinCrossProjectQueueAdmission(ctx, tx, taskID, req.WorkItem, a); err != nil {
		return a, err
	}
	if a.WorkItem != nil {
		a.ReadUpTo = contextThrough
	}
	// A rotation successor (handler or backlog steward) reads from its launch
	// on, as a new owner helper does: nothing is addressed to it before it
	// registers, and the project's earlier Board history is not new input for
	// it. Without this its cursor starts at 0 and the relay wakes it for the
	// whole backlog before its handoff (bugs wi_661eac81661da548,
	// wi_29bc8062c2d6ab11).
	rotations, prepared := "", ""
	switch a.Role {
	case api.AgentRoleDatabaseHandler:
		rotations, prepared = "handler_rotations", api.HandlerRotationPrepared
	case api.AgentRoleBacklogSteward:
		rotations, prepared = "steward_rotations", api.StewardRotationPrepared
	}
	if rotations != "" {
		var upTo int64
		err = tx.QueryRowContext(ctx, `INSERT INTO read_cursors (task_id,agent_id,up_to)
SELECT ?,?,(SELECT COALESCE(MAX(seq),0) FROM messages WHERE task_id=?)
WHERE EXISTS (SELECT 1 FROM `+rotations+` WHERE task_id=? AND successor_agent_id=? AND state=?)
ON CONFLICT(task_id,agent_id) DO UPDATE SET up_to=MAX(up_to,excluded.up_to)
RETURNING up_to`, taskID, a.ID, taskID, taskID, a.ID, prepared).Scan(&upTo)
		switch {
		case err == nil:
			a.ReadUpTo = upTo
		case errors.Is(err, sql.ErrNoRows):
			err = nil
		default:
			return a, err
		}
	}
	eventData := map[string]any{"host": a.Host, "session": a.Session, "runtime": a.Runtime, "parentAgentId": a.ParentAgentID, "role": a.Role, "runId": a.RunID}
	if a.WorkItem != nil {
		eventData["workItem"] = a.WorkItem
	}
	if _, err = s.insertEvent(ctx, tx, taskID, api.EventAgentAdded, a.ID, a.Name, eventData, by); err != nil {
		return a, err
	}
	if err = recordRun(ctx, tx, a, req, now); err != nil {
		return a, err
	}
	if err = tx.Commit(); err != nil {
		return a, err
	}
	s.notify(taskID)
	return a, nil
}

func (s *Store) GetAgent(ctx context.Context, id string) (api.Agent, error) {
	a, err := scanAgent(s.db.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return a, api.ErrNotFound
	}
	if err != nil {
		return a, err
	}
	if err = s.loadAgentWorkItem(ctx, &a); err != nil {
		return a, err
	}
	if err = s.loadActivity(ctx, &a); err != nil {
		return a, err
	}
	if err = s.loadSuccessor(ctx, &a); err != nil {
		return a, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT revision FROM item_team_leads WHERE task_id=? AND agent_id=? AND run_id=? AND state<>'closed'`, a.TaskID, a.ID, a.RunID).Scan(&a.ItemLeadRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return a, err
	}
	a.ItemLead = err == nil
	if a.ReadUpTo, err = s.ReadCursor(ctx, a.TaskID, a.ID); err != nil {
		return a, err
	}
	a.Unread, err = s.Unread(ctx, a.TaskID, a.ID)
	return a, err
}

func (s *Store) ListAgents(ctx context.Context, taskID string) ([]api.Agent, error) {
	// A single read snapshot keeps task membership and run identity coherent
	// while agents are admitted or replaced between the set queries.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+agentCols+` FROM agents WHERE task_id=? ORDER BY created_at`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Agent{}
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Finish the base scan before querying again: the store has one connection.
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, tx.Commit()
	}
	byID := make(map[string]*api.Agent, len(out))
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	// Every metadata query selects the task's agents and, where applicable,
	// only their current run. Historical runs and other tasks cannot leak in.
	load := func(query string, scan func(*sql.Rows) error) error {
		rows, err := tx.QueryContext(ctx, query, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	if err = load(`SELECT x.agent_id,x.payload FROM agents a
JOIN agent_activity x ON x.agent_id=a.id AND x.run_id=a.run_id WHERE a.task_id=?`, func(rows *sql.Rows) error {
		var id, payload string
		if err := rows.Scan(&id, &payload); err != nil {
			return err
		}
		var activity api.AgentActivity
		if err := json.Unmarshal([]byte(payload), &activity); err != nil {
			return fmt.Errorf("activity snapshot: %w", err)
		}
		byID[id].Activity = &activity
		return nil
	}); err != nil {
		return nil, err
	}
	if err = load(`SELECT `+agentWorkItemBindingCols+` FROM agent_work_item_bindings
WHERE (agent_id,run_id) IN (SELECT id,run_id FROM agents WHERE task_id=?)`, func(rows *sql.Rows) error {
		binding, err := scanAgentWorkItemBinding(rows)
		if err == nil {
			byID[binding.AgentID].WorkItem = binding
		}
		return err
	}); err != nil {
		return nil, err
	}
	if err = load(`SELECT r.old_agent_id,r.successor_agent_id FROM agents a
JOIN handler_rotations r ON r.old_agent_id=a.id AND r.state='committed'
WHERE a.task_id=? AND a.role='database_handler'`, func(rows *sql.Rows) error {
		var id, successor string
		if err := rows.Scan(&id, &successor); err != nil {
			return err
		}
		if a := byID[id]; a.SuccessorID == "" {
			a.SuccessorID = successor
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err = load(`SELECT l.agent_id,l.revision FROM agents a
JOIN item_team_leads l ON l.task_id=a.task_id AND l.agent_id=a.id AND l.run_id=a.run_id
WHERE a.task_id=? AND l.state<>'closed'`, func(rows *sql.Rows) error {
		var id string
		var revision int64
		if err := rows.Scan(&id, &revision); err != nil {
			return err
		}
		a := byID[id]
		// Match QueryRow's first row if one agent leads multiple items.
		if !a.ItemLead {
			a.ItemLead, a.ItemLeadRevision = true, revision
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err = load(`SELECT agent_id,up_to FROM read_cursors WHERE task_id=?`, func(rows *sql.Rows) error {
		var id string
		var cursor int64
		if err := rows.Scan(&id, &cursor); err != nil {
			return err
		}
		if a := byID[id]; a != nil {
			a.ReadUpTo = cursor
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for i := range out {
		a := &out[i]
		// Preserve the roster's zero unread count for closed/exited agents.
		// GetAgent still returns their exact count.
		if a.Status == api.AgentClosed || a.Status == api.AgentExited {
			continue
		}
		query, args := inboxUnreadQuery(taskID, a.ID, a.ReadUpTo, a.WorkItem)
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&a.Unread); err != nil {
			return nil, err
		}
	}
	return out, tx.Commit()
}

func (s *Store) UpdateAgent(ctx context.Context, id string, req api.UpdateAgentRequest, by api.Caller) (api.Agent, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	a, err := s.GetAgent(ctx, id)
	if err != nil {
		return a, err
	}
	if req.Title != nil {
		if !api.ValidText(*req.Title, 200) {
			return a, api.ErrInvalid
		}
		a.Title = *req.Title
		if _, err := s.db.ExecContext(ctx, `UPDATE agents SET title=? WHERE id=?`, a.Title, id); err != nil {
			return a, err
		}
		s.notify(a.TaskID)
	}
	if req.Status != nil {
		if (a.Status == api.AgentClosed || a.Status == api.AgentExited) && (*req.Status == api.AgentRetired || *req.Status == api.AgentDone) {
			return a, api.ErrClosed
		}
		task, err := s.GetTask(ctx, a.TaskID)
		if err != nil {
			return a, err
		}
		if task.Status != api.TaskOpen {
			return a, api.ErrClosed
		}
		if task.PauseState != api.ProjectPauseActive && *req.Status != api.AgentClosed && *req.Status != api.AgentExited {
			return a, fmt.Errorf("%w: agent lifecycle reactivation is blocked while the project is paused", api.ErrConflict)
		}
		switch *req.Status {
		case api.AgentRunning, api.AgentDone, api.AgentNeedsInput, api.AgentClosed, api.AgentExited, api.AgentRetired:
		default:
			return a, api.ErrInvalid
		}
		return s.setAgentStatus(ctx, id, *req.Status, by, true)
	}
	return a, nil
}

// CloseAgent marks an agent closed and emits a closed event.
func (s *Store) CloseAgent(ctx context.Context, id string, by api.Caller) (api.Agent, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.setAgentStatus(ctx, id, api.AgentClosed, by, true)
}

// setAgentStatus applies the handler floor (handler_floor.go) and the deployer
// guard (deployer_guard.go) and then writes the status. The caller holds
// s.writeMu.
func (s *Store) setAgentStatus(ctx context.Context, id, status string, by api.Caller, emit bool) (api.Agent, error) {
	a, err := s.GetAgent(ctx, id)
	if err != nil {
		return a, err
	}
	if a.Role == api.AgentRoleDeployment {
		task, err := s.GetTask(ctx, a.TaskID)
		if err != nil {
			return a, err
		}
		if err = deployerGuardCheck(ctx, s.db, task, a, status); err != nil {
			return a, err
		}
	}
	if a.Role == api.AgentRoleDatabaseHandler {
		task, err := s.GetTask(ctx, a.TaskID)
		if err != nil {
			return a, err
		}
		crossesZero, err := handlerFloorCheck(ctx, s.db, task, a, status)
		if err != nil {
			return a, err
		}
		if crossesZero {
			if err = s.escalateNoHandler(ctx, task, a, status); err != nil {
				return a, err
			}
		}
	}
	return s.writeAgentStatus(ctx, id, status, by, emit)
}

// writeAgentStatus writes the status without the handler floor or the deployer
// guard; only CloseTask, which closes the whole project, calls it directly.
func (s *Store) writeAgentStatus(ctx context.Context, id, status string, by api.Caller, emit bool) (api.Agent, error) {
	a, err := s.GetAgent(ctx, id)
	if err != nil {
		return a, err
	}
	previousStatus := a.Status
	now := s.now()
	if _, err := s.db.ExecContext(ctx, `UPDATE agents SET status=?, last_event_at=?,blocked_reason='',blocked_text='' WHERE id=?`, status, ts(now), id); err != nil {
		return a, err
	}
	a.Status, a.LastEventAt = status, now
	a.BlockedReason, a.BlockedText = "", ""
	if emit {
		kind := map[string]string{api.AgentRunning: api.EventRunning, api.AgentDone: api.EventDone, api.AgentRetired: api.EventRetired, api.AgentNeedsInput: api.EventNeedsInput, api.AgentClosed: api.EventClosed, api.AgentExited: api.EventExited}[status]
		if previousStatus == api.AgentRetired && status == api.AgentDone {
			kind = api.EventResumed
		}
		if _, err := s.addEvent(ctx, a.TaskID, kind, id, "", nil, by); err != nil {
			return a, err
		}
	} else {
		s.notify(a.TaskID)
	}
	return a, nil
}

// Messages

const selfAddressedMessage = "a directed message to yourself wakes nobody; the hub sends you a notice when your matrix run ends, and to wait for anything else run tt inbox --unread --wait 9m in your turn or ask a teammate to message you"

// messageHashForm is the request a post's retry identity hashes: the
// envelope without the fields the hub derives (evidence exit, flags). Hashing
// only what the sender wrote keeps a retry sent to an older hub, or from an
// older tt, replaying instead of conflicting. The stored message keeps them.
func messageHashForm(req api.PostMessageRequest) api.PostMessageRequest {
	if req.Envelope != nil {
		plain := api.WithoutDerived(*req.Envelope)
		req.Envelope = &plain
	}
	return req
}

func (s *Store) PostMessage(ctx context.Context, taskID string, req api.PostMessageRequest, by api.Caller) (api.Message, error) {
	if err := api.NormalizeEnvelopePost(&req); err != nil {
		return api.Message{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !api.ValidID(taskID, "tsk") || validateMessageRequestShape(req) != nil {
		return api.Message{}, api.ErrInvalid
	}
	// A bridged message is always a human's, never an agent's.
	if req.Source != nil && (req.AgentID != "" || req.RunID != "" || !api.ValidMessageSource(*req.Source)) {
		return api.Message{}, api.ErrInvalid
	}
	payload := ""
	if req.RequestID != "" {
		payload = requestHash(messageHashForm(req))
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.Message{}, err
	}
	defer tx.Rollback()
	if req.RequestID != "" {
		receipt, priorHash, receiptErr := findMessagePostReceipt(tx, ctx, taskID, req.RequestID, req.AgentID, by)
		if receiptErr == nil {
			if priorHash != payload {
				return api.Message{}, workItemConflict("request ID was already used with different message data")
			}
			message, loadErr := loadMessage(tx, ctx, taskID, receipt.MessageSeq)
			if loadErr != nil {
				return message, loadErr
			}
			message.PostReceipt = &receipt
			return message, nil
		}
		if !errors.Is(receiptErr, api.ErrNotFound) {
			return api.Message{}, receiptErr
		}
	}
	t, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return api.Message{}, api.ErrNotFound
	}
	if err != nil {
		return api.Message{}, err
	}
	if t.Status != api.TaskOpen {
		return api.Message{}, api.ErrClosed
	}
	// Broker phase 3.1: an agent holding unacknowledged work may only reply to
	// it, or send its scheduled owner report in the report's own shape.
	reportShape := req.Envelope == nil && req.To == "" && len(req.WorkItems) == 0
	if err := ackGatePost(ctx, tx, req.AgentID, req.RunID, req.ReplyTo, reportShape, s.now()); err != nil {
		return api.Message{}, err
	}
	if req.AgentID != "" && req.Envelope != nil && req.Envelope.Kind == api.EnvelopeKindAssign {
		if err := ensureLeadItemLinks(ctx, tx, taskID, req.AgentID, req.RunID, req.WorkItems, req.To); err != nil {
			return api.Message{}, err
		}
	}
	if req.Text == "" || !api.ValidText(req.Text, api.MaxTextLen) || req.ReplyTo < 0 {
		return api.Message{}, api.ErrInvalid
	}
	// Broker phase 3: a role recipient resolves to whoever holds the role now.
	if role := messageRole(req); role != "" {
		itemID := ""
		if len(req.WorkItems) == 1 && req.WorkItems[0].ItemTaskID == taskID {
			itemID = req.WorkItems[0].ItemID
		}
		holder, err := resolveRole(ctx, tx, t, role, itemID)
		if err != nil {
			return api.Message{}, err
		}
		if req.To != "" && req.To != holder.ID {
			return api.Message{}, fmt.Errorf("%w: to names %s, but role:%s is held by %s", api.ErrConflict, req.To, role, holder.Name)
		}
		req.To = holder.ID
	}
	if req.ReplyTo > 0 {
		var replyTask, replyAuthor, replyAuthorStatus string
		if err := tx.QueryRowContext(ctx, `SELECT m.task_id,m.from_agent,COALESCE(a.status,'') FROM messages m LEFT JOIN agents a ON a.id=m.from_agent WHERE m.seq=?`, req.ReplyTo).Scan(&replyTask, &replyAuthor, &replyAuthorStatus); err != nil || replyTask != taskID {
			return api.Message{}, api.ErrInvalid
		}
		// Store the inferred recipient so Board, inbox and obligations agree.
		// Closed/exited authors no longer have a live inbox, so their replies
		// remain board-wide. Explicit, person and self replies retain their To.
		if req.AgentID != "" && req.To == "" && (req.Envelope == nil || req.Envelope.To == "") && replyAuthor != "" && replyAuthor != req.AgentID && replyAuthorStatus != api.AgentClosed && replyAuthorStatus != api.AgentExited {
			req.To = replyAuthor
		}
		// A reply to a rotated handler goes to its live successor.
		if req.AgentID != "" && req.To == "" && (req.Envelope == nil || req.Envelope.To == "") && replyAuthor != "" && replyAuthorStatus == api.AgentClosed {
			successor, err := liveSuccessor(ctx, tx, replyAuthor)
			if err != nil {
				return api.Message{}, err
			}
			if successor != "" && successor != req.AgentID {
				req.To = successor
			}
		}
	}
	// Capture effective board-wide routing before normalizing the reserved owner.
	legacyOwnerRequest := isOwnerRequest(req) && req.To == "" && req.Envelope.To == ""
	if req.Envelope != nil && req.Envelope.To == "owner" && req.To != "" && req.To != "owner" {
		return api.Message{}, api.ErrInvalid
	}
	if req.To == "owner" {
		if req.AgentID == "" || req.Envelope == nil || req.Envelope.Kind != api.EnvelopeKindRequest {
			return api.Message{}, api.ErrInvalid
		}
		req.To = ""
	}
	if isOwnerRequest(req) && len(req.WorkItems) == 0 {
		binding, err := loadAgentWorkItemBinding(tx, ctx, req.AgentID, req.RunID)
		if err != nil {
			return api.Message{}, err
		}
		if binding != nil && binding.ItemTaskID == taskID {
			req.WorkItems = []api.MessageWorkItem{{ItemTaskID: binding.ItemTaskID, ItemID: binding.ItemID, ItemRevision: binding.ItemRevision, Relationship: "primary"}}
			req.WorkOrderMessage = &binding.WorkOrderMessage
			if req.RequestID == "" {
				req.RequestID = newObligationID("ownerrequest")
				payload = requestHash(messageHashForm(req))
			}
		}
	}
	ownerReply := false
	if req.AgentID == "" && req.ReplyTo > 0 && by.Node != api.BrokerNode && (req.Envelope == nil || req.Envelope.Kind == api.EnvelopeKindAnswer) {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM obligations WHERE task_id=? AND message_seq=? AND recipient_kind='owner' AND state<>'closed'`, taskID, req.ReplyTo).Scan(&n); err != nil {
			return api.Message{}, err
		}
		if n > 0 {
			ownerReply = true
			source, err := originalMessage(ctx, tx, taskID, req.ReplyTo)
			if err != nil {
				return api.Message{}, err
			}
			req.WorkItems, req.WorkOrderMessage = source.WorkItems, source.WorkOrderMessage
			if req.RequestID == "" {
				req.RequestID = newObligationID("ownerreply")
				payload = requestHash(messageHashForm(req))
			}
			if req.To == "" && source.From.AgentID != "" {
				var status string
				if err := tx.QueryRowContext(ctx, `SELECT status FROM agents WHERE id=?`, source.From.AgentID).Scan(&status); err == nil && status != api.AgentClosed && status != api.AgentExited {
					req.To = source.From.AgentID
				}
			}
		}
	}
	var target api.Agent
	for _, id := range []string{req.To, req.AgentID} {
		if id == "" {
			continue
		}
		a, agentErr := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents WHERE id=?`, id))
		if agentErr != nil || a.TaskID != taskID {
			return api.Message{}, api.ErrInvalid
		}
		if id == req.To {
			target = a
		}
	}
	// A typed message's stated recipient must be the one it is routed to.
	if e := req.Envelope; e != nil && e.To != "" && e.To != "owner" && !strings.HasPrefix(e.To, "role:") && (req.To == "" || (target.ID != e.To && target.Name != e.To)) {
		return api.Message{}, &api.EnvelopeError{Problems: []api.Problem{{Field: "to", Reason: "must name the agent the message is addressed to"}}}
	}
	// A message an agent addresses to itself, by name or through a role it
	// holds, is never unread, wakes nobody and obliges nobody. A conflict, so
	// the reason reaches the sender.
	if req.AgentID != "" && req.To == req.AgentID {
		return api.Message{}, workItemConflict(selfAddressedMessage)
	}
	// A typed message may cite only receipts the hub holds for its items.
	if err := checkReceiptRefs(ctx, tx, req); err != nil {
		return api.Message{}, err
	}
	m, err := s.insertMessageWithResume(ctx, tx, t, req, target, by, false, ownerReply, !ownerReply)
	if err != nil {
		return m, err
	}
	if err = insertMessageSource(ctx, tx, &m, req.Source); err != nil {
		return m, err
	}
	if err = s.applyReviewConvergence(ctx, tx, m, req, target, by); err != nil {
		return m, err
	}
	// Broker phase 2a: only posts through this public endpoint create or settle
	// obligations. System notices, decisions, dispatches and lead notices use
	// other insert paths and never oblige anyone.
	// Legacy board-wide requests remain stored when no exact obligation context
	// resolves. Explicit owner requests still fail through createOwnerObligation,
	// and actual obligations retain its current-run and primary-link checks.
	skipOwnerObligation := legacyOwnerRequest
	if legacyOwnerRequest && req.RunID != "" {
		runErr := s.requireCurrentRun(ctx, tx, taskID, req.AgentID, req.RunID)
		if runErr != nil && !errors.Is(runErr, api.ErrConflict) {
			return m, runErr
		}
		if runErr == nil {
			for _, link := range m.WorkItems {
				if link.ItemTaskID == taskID && link.Relationship == "primary" {
					skipOwnerObligation = false
				}
			}
		}
	}
	if !ownerReply && !skipOwnerObligation {
		if err = s.createObligations(ctx, tx, m, req, req.AgentID == "" && by.Node != api.BrokerNode); err != nil {
			return m, err
		}
	}
	// A reply from the recipient's current run acknowledges what it answers,
	// before the reply's own outcome (result, decline, block) applies.
	if err = acknowledgeByReply(ctx, tx, m, req); err != nil {
		return m, err
	}
	if err = s.applyOwnerReply(ctx, tx, &m, req, by); err != nil {
		return m, err
	}
	if err = s.applyReplyOutcome(ctx, tx, m, req); err != nil {
		return m, err
	}
	if err = s.copyReplyToItemLead(ctx, tx, t, m, req, target); err != nil {
		return m, err
	}
	if req.RequestID != "" {
		if err = insertMessagePostReceipt(ctx, tx, &m, req.RequestID, payload, by); err != nil {
			return m, err
		}
	}
	if err = tx.Commit(); err != nil {
		return m, err
	}
	s.notify(taskID)
	return m, nil
}

// copyReplyToItemLead tells an item's lead about a typed RESULT, BLOCK or
// DECLINE reply on its item that went to someone else, so a lead waiting on a
// teammate's gate is not left idle (wi_85bfbdaa5e09fb64). It runs in the
// reply's transaction and posts one hub notice to the lead with a
// delivery-only obligation, whose wake job wakes the lead once. The reply's
// own recipient gets nothing more, and a retried post returns before this
// point, so neither is told twice. A person's reply with no recipient gets no
// copy: it is already on the lead's page and the relay wakes every agent for
// it (wakeEligible), so a copy would tell the lead twice (wi_956f8d460d344f09).
func (s *Store) copyReplyToItemLead(ctx context.Context, tx *sql.Tx, task api.Task, m api.Message, req api.PostMessageRequest, target api.Agent) error {
	e := req.Envelope
	// On a swarm task the reply is broadcast and already reaches the lead, as
	// does a person's board-wide reply.
	if e == nil || req.ReplyTo <= 0 || m.Broadcast || (m.To == "" && m.From.AgentID == "" && m.From.Node != api.BrokerNode) {
		return nil
	}
	if e.Kind != api.EnvelopeKindResult && e.Kind != api.EnvelopeKindBlock && e.Kind != api.EnvelopeKindDecline {
		return nil
	}
	itemID := ""
	for _, link := range m.WorkItems {
		if link.Relationship == "primary" && link.ItemTaskID == task.ID {
			itemID = link.ItemID
			break
		}
	}
	if itemID == "" {
		return nil
	}
	// The exact running lead of the item, as BrokerEscalate resolves it.
	lead, err := scanAgent(tx.QueryRowContext(ctx, `SELECT `+agentCols+` FROM agents WHERE task_id=? AND status NOT IN ('closed','exited','retired') AND EXISTS (SELECT 1 FROM item_team_leads l WHERE l.task_id=? AND l.item_id=? AND l.state='running' AND l.agent_id=agents.id AND l.run_id=agents.run_id)`, task.ID, task.ID, itemID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if lead.ID == req.To || lead.ID == req.AgentID {
		return nil
	}
	sender := m.From.User
	if req.AgentID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT name FROM agents WHERE id=?`, req.AgentID).Scan(&sender); err != nil {
			return err
		}
	}
	const fallback = "A teammate received a reply on your item"
	subject, recipient := fallback, "the board"
	if target.ID != "" {
		subject, recipient = "Reply to "+target.Name+" on your item", target.Name
	}
	text := fmt.Sprintf("%s sent %s a %s on your item: %s. Read it with `tt inbox --seq %d`. No reply is needed.", sender, recipient, strings.ToUpper(e.Kind), e.Subject, m.Seq)
	env := &api.Envelope{Kind: api.EnvelopeKindNotice, To: lead.Name, Subject: subject, Body: api.EnvelopeBody{Text: text},
		Refs: map[string]string{"message": fmt.Sprint(m.Seq), "replyTo": fmt.Sprint(req.ReplyTo), "copy": "lead"}}
	// Only the trusted recipient name may pass the subject's hash rule.
	if err := api.NormalizeBrokerPost(&api.PostMessageRequest{Envelope: env}, target.Name); err != nil {
		env.Subject = fallback
	}
	// The copy keeps the reply's item links; a linked post needs a request ID.
	notice := api.PostMessageRequest{Envelope: env, To: lead.ID, WorkItems: m.WorkItems, WorkOrderMessage: m.WorkOrderMessage, RequestID: fmt.Sprintf("lead-copy-%d", m.Seq)}
	posted, err := s.insertBrokerMessage(ctx, tx, task, notice, lead, target.Name)
	if err != nil {
		return err
	}
	return s.createObligations(ctx, tx, posted, notice, false) // a directed notice needs delivery only
}

func (s *Store) insertMessage(ctx context.Context, tx *sql.Tx, task api.Task, req api.PostMessageRequest, target api.Agent, by api.Caller, allowCrossProject, allowHistoricalRevision bool) (api.Message, error) {
	return s.insertMessageWithResume(ctx, tx, task, req, target, by, allowCrossProject, allowHistoricalRevision, true)
}

// insertMessageWithResume keeps notification-only internal callers out of the
// explicit human resumption path. This policy is not exposed on the wire.
func (s *Store) insertMessageWithResume(ctx context.Context, tx *sql.Tx, task api.Task, req api.PostMessageRequest, target api.Agent, by api.Caller, allowCrossProject, allowHistoricalRevision, allowResume bool) (api.Message, error) {
	return s.insertMessageNormalized(ctx, tx, task, req, target, by, allowCrossProject, allowHistoricalRevision, allowResume, api.NormalizeEnvelopePost)
}

// insertBrokerMessage is limited to broker-authored notices and reassignments.
// The trusted name is read from the agent row by its caller, not from the wire.
func (s *Store) insertBrokerMessage(ctx context.Context, tx *sql.Tx, task api.Task, req api.PostMessageRequest, target api.Agent, agentName string) (api.Message, error) {
	// Historical item revisions are allowed: a reissue or linked notice copies
	// the links of a message written when the item was at an older revision.
	return s.insertMessageNormalized(ctx, tx, task, req, target, BrokerCaller, false, true, false, func(req *api.PostMessageRequest) error {
		return api.NormalizeBrokerPost(req, agentName)
	})
}

func (s *Store) insertMessageNormalized(ctx context.Context, tx *sql.Tx, task api.Task, req api.PostMessageRequest, target api.Agent, by api.Caller, allowCrossProject, allowHistoricalRevision, allowResume bool, normalize func(*api.PostMessageRequest) error) (api.Message, error) {
	taskID := task.ID
	// Every insert path enforces the envelope, not only PostMessage.
	if err := normalize(&req); err != nil {
		return api.Message{}, err
	}
	if err := validateMessageContext(tx, ctx, taskID, req, allowCrossProject, allowHistoricalRevision); err != nil {
		return api.Message{}, err
	}
	m := api.Message{Broadcast: task.Swarm, ReplyTo: req.ReplyTo, TaskID: taskID, From: api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User}, To: req.To, Text: req.Text, Envelope: req.Envelope, CreatedAt: s.now()}
	envelope := ""
	if req.Envelope != nil {
		raw, err := json.Marshal(req.Envelope)
		if err != nil {
			return m, err
		}
		envelope = string(raw)
	}
	fromRun := ""
	if req.AgentID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT run_id FROM agents WHERE id=?`, req.AgentID).Scan(&fromRun); err != nil {
			return m, err
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO messages (task_id,from_agent,from_node,from_user,to_agent,text,created_at,reply_to,broadcast,from_run_id,envelope) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		taskID, req.AgentID, by.Node, by.User, req.To, req.Text, ts(m.CreatedAt), req.ReplyTo, m.Broadcast, fromRun, envelope)
	if err != nil {
		return m, err
	}
	m.Seq, _ = res.LastInsertId()
	if err = insertMessageContext(ctx, tx, &m, req, allowCrossProject); err != nil {
		return m, err
	}
	if err = s.insertMessageCheck(ctx, tx, m, req); err != nil {
		return m, err
	}

	preview := req.Text
	if len(preview) > 200 {
		preview = preview[:200]
	}
	eventData := map[string]any{"seq": m.Seq, "to": req.To, "broadcast": m.Broadcast}
	if auditKind := auditClassificationForPost(req); auditKind != api.MessageAuditUnclassified {
		eventData["auditKind"] = auditKind
	}
	if len(m.WorkItems) > 0 {
		eventData["workItems"] = m.WorkItems
	}
	if m.WorkOrderMessage != nil {
		eventData["workOrderMessage"] = m.WorkOrderMessage
	}
	if _, err = s.insertEvent(ctx, tx, taskID, api.EventMessage, req.AgentID, preview, eventData, by); err != nil {
		return m, err
	}
	// A direct human message is an explicit request to continue an existing
	// retired run. The heartbeat-derived Online flag prevents recreating or
	// waking stale sessions; agent-authored and unaddressed messages do not resume.
	if allowResume && task.PauseState == api.ProjectPauseActive && req.AgentID == "" && req.To != "" && target.Status == api.AgentRetired && target.Online {
		now := s.now()
		result, err := tx.ExecContext(ctx, `UPDATE agents SET status=?,last_event_at=?,blocked_reason='',blocked_text='' WHERE id=? AND task_id=? AND status=?`,
			api.AgentDone, ts(now), target.ID, taskID, api.AgentRetired)
		if err != nil {
			return m, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return m, err
		}
		if changed == 1 {
			if _, err = s.insertEvent(ctx, tx, taskID, api.EventResumed, target.ID, "", nil, by); err != nil {
				return m, err
			}
		}
	}
	return m, nil
}

// ListMessages returns messages after seq, or the newest page when after is
// negative. When agentID is set, only what that agent's inbox shows is
// returned (inboxPageQuery).
func (s *Store) ListMessages(ctx context.Context, taskID string, after int64, agentID string, limit int) ([]api.Message, error) {
	page := api.MessagePageQuery{After: after, To: agentID, Limit: limit}
	if after < 0 {
		page.After, page.Newest = 0, true
	}
	return s.ListMessagesPage(ctx, taskID, page)
}

// Inbox visibility is defined here once, for the page (inboxPageQuery) and
// the unread count (inboxUnreadQuery), so the two cannot drift. A message
// addressed to the agent is always visible, whether or not it links a work
// item. Board-wide and broadcast messages are visible to an unbound agent, and
// to an agent bound to a work item only when they link that item.
//
// The page and the count differ in one case: the page of an item's lead also
// shows messages that link its item and are addressed to its teammates, so the
// lead can read a reply a teammate received (wi_85bfbdaa5e09fb64). Those are
// never counted as unread: the count drives the roster and the relay's inbox
// pass, and teammate traffic must not hold a lead's count above zero.
//
// For a bound agent the two cases are separate index searches, never one OR
// predicate: messages_task_to finds what is addressed to the agent and
// message_work_item_links_item finds what links its item. One predicate over
// both made every roster call scan the task's messages for each agent
// (wi_e1b6ca74b7e58414).

// inboxPageQuery returns the statement for one page of taskID's messages.
func inboxPageQuery(taskID string, page api.MessagePageQuery, binding *api.AgentWorkItemBinding, limit int) (string, []any) {
	return inboxPageQueryFor(taskID, page, binding, false, limit)
}

// inboxPageQueryFor is inboxPageQuery for a reader that may be the lead of
// the item it is bound to (itemLead).
func inboxPageQueryFor(taskID string, page api.MessagePageQuery, binding *api.AgentWorkItemBinding, itemLead bool, limit int) (string, []any) {
	q := `SELECT ` + messageSelectCols + ` FROM messages m
` + messageSelectJoins + `
WHERE m.task_id=?`
	args := []any{taskID}
	seqRange := func(col string) {
		q += ` AND ` + col + `>?`
		args = append(args, page.After)
		if page.Before > 0 {
			q += ` AND ` + col + `<?`
			args = append(args, page.Before)
		}
	}
	switch {
	case page.DirectedOnly:
		q += ` AND m.to_agent=?`
		args = append(args, page.To)
		seqRange("m.seq")
	case page.To != "" && binding != nil:
		q += ` AND m.seq IN (
SELECT seq FROM messages WHERE task_id=? AND to_agent=?`
		args = append(args, taskID, page.To)
		seqRange("seq")
		q += `
UNION
SELECT message_seq FROM message_work_item_links WHERE item_task_id=? AND item_id=?`
		args = append(args, binding.ItemTaskID, binding.ItemID)
		seqRange("message_seq")
		q += `)`
		// Of what links its item, a member sees only what is not addressed
		// to someone else; the item's lead sees all of it.
		if !itemLead {
			q += ` AND (m.to_agent=? OR m.broadcast=1 OR m.to_agent='')`
			args = append(args, page.To)
		}
	default:
		seqRange("m.seq")
		if page.To != "" {
			q += ` AND (m.broadcast=1 OR m.to_agent='' OR m.to_agent=?)`
			args = append(args, page.To)
		}
	}
	if page.Newest {
		q += ` ORDER BY m.seq DESC LIMIT ?`
	} else {
		q += ` ORDER BY m.seq LIMIT ?`
	}
	return q, append(args, limit)
}

// inboxUnreadQuery returns the statement counting what agentID's inbox shows
// after cursor that it did not send.
func inboxUnreadQuery(taskID, agentID string, cursor int64, binding *api.AgentWorkItemBinding) (string, []any) {
	if binding == nil {
		return `SELECT COUNT(*) FROM messages m WHERE m.task_id=? AND m.seq>? AND m.from_agent<>? AND (m.broadcast=1 OR m.to_agent='' OR m.to_agent=?)`,
			[]any{taskID, cursor, agentID, agentID}
	}
	// The second count excludes what is addressed to the agent, so a linked
	// broadcast addressed to it is counted once. CROSS JOIN fixes the join
	// order: SQLite otherwise walks every message after the cursor and
	// probes the links, rather than starting from the item's links.
	return `SELECT
(SELECT COUNT(*) FROM messages m WHERE m.task_id=? AND m.to_agent=? AND m.seq>? AND m.from_agent<>?)
+
(SELECT COUNT(*) FROM message_work_item_links l CROSS JOIN messages m ON m.seq=l.message_seq
WHERE l.item_task_id=? AND l.item_id=? AND l.message_seq>?
AND m.task_id=? AND m.from_agent<>? AND m.to_agent<>? AND (m.broadcast=1 OR m.to_agent=''))`,
		[]any{taskID, agentID, cursor, agentID, binding.ItemTaskID, binding.ItemID, cursor, taskID, agentID, agentID}
}

// ListMessagesPage returns one page of a task's messages, oldest first:
// seq in (After, Before) when Before is set, limited to what page.To's inbox
// shows, and to messages addressed to it when DirectedOnly. Newest selects the
// newest matching page rather than the oldest.
func (s *Store) ListMessagesPage(ctx context.Context, taskID string, page api.MessagePageQuery) ([]api.Message, error) {
	limit := page.Limit
	if limit <= 0 || limit > api.MaxLimit {
		limit = api.MaxLimit
	}
	if page.After < 0 || page.Before < 0 || (page.DirectedOnly && page.To == "") {
		return nil, api.ErrInvalid
	}
	var binding *api.AgentWorkItemBinding
	itemLead := false
	if page.To != "" {
		var runID, agentTaskID string
		if err := s.db.QueryRowContext(ctx, `SELECT run_id,task_id FROM agents WHERE id=?`, page.To).Scan(&runID, &agentTaskID); err != nil || agentTaskID != taskID {
			return nil, api.ErrInvalid
		}
		var err error
		binding, err = loadAgentWorkItemBinding(s.db, ctx, page.To, runID)
		if err != nil {
			return nil, err
		}
		if binding != nil {
			var one int
			err = s.db.QueryRowContext(ctx, `SELECT 1 FROM item_team_leads WHERE task_id=? AND item_id=? AND agent_id=? AND run_id=? AND state<>'closed'`, binding.ItemTaskID, binding.ItemID, page.To, runID).Scan(&one)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			itemLead = err == nil
		}
	}
	q, args := inboxPageQueryFor(taskID, page, binding, itemLead, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []api.Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for index := range out {
		if err := loadSystemNotice(s.db, ctx, &out[index]); err != nil {
			return nil, err
		}
		original, err := loadAuditOriginal(s.db, ctx, out[index].TaskID, out[index].Seq)
		if err != nil {
			return nil, err
		}
		if original.Classification != api.MessageAuditUnclassified {
			out[index].WorkItems = append([]api.MessageWorkItem(nil), original.WorkItems...)
			out[index].WorkOrderMessage = original.WorkOrderMessage
		}
	}
	if page.Newest {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, nil
}

func (s *Store) ReadCursor(ctx context.Context, taskID, agentID string) (int64, error) {
	var upTo int64
	err := s.db.QueryRowContext(ctx, `SELECT up_to FROM read_cursors WHERE task_id=? AND agent_id=?`, taskID, agentID).Scan(&upTo)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return upTo, err
}

func (s *Store) MarkRead(ctx context.Context, taskID string, req api.MarkReadRequest) error {
	if !api.ValidID(req.AgentID, "agt") || req.UpTo < 0 {
		return api.ErrInvalid
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO read_cursors (task_id,agent_id,up_to) VALUES (?,?,?)
		ON CONFLICT(task_id,agent_id) DO UPDATE SET up_to=MAX(up_to, excluded.up_to)`, taskID, req.AgentID, req.UpTo)
	if err == nil {
		s.notify(taskID)
	}
	return err
}

// Unread counts messages for agentID that it has not read and did not send.
func (s *Store) Unread(ctx context.Context, taskID, agentID string) (int, error) {
	cursor, err := s.ReadCursor(ctx, taskID, agentID)
	if err != nil {
		return 0, err
	}
	var runID string
	if err = s.db.QueryRowContext(ctx, `SELECT run_id FROM agents WHERE id=? AND task_id=?`, agentID, taskID).Scan(&runID); err != nil {
		return 0, err
	}
	binding, err := loadAgentWorkItemBinding(s.db, ctx, agentID, runID)
	if err != nil {
		return 0, err
	}
	query, args := inboxUnreadQuery(taskID, agentID, cursor, binding)
	var n int
	err = s.db.QueryRowContext(ctx, query, args...).Scan(&n)
	return n, err
}

// Events

func (s *Store) PostEvent(ctx context.Context, taskID string, req api.PostEventRequest, by api.Caller) (api.Event, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !api.PostableKind(req.Kind) || !api.ValidText(req.Text, api.MaxTextLen) {
		return api.Event{}, api.ErrInvalid
	}
	if req.Data != nil {
		if b, err := json.Marshal(req.Data); err != nil || len(b) > api.MaxDataLen {
			return api.Event{}, api.ErrInvalid
		}
	}
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return api.Event{}, err
	}
	if t.Status != api.TaskOpen {
		return api.Event{}, api.ErrClosed
	}
	if req.AgentID != "" {
		a, err := s.GetAgent(ctx, req.AgentID)
		if err != nil || a.TaskID != taskID {
			return api.Event{}, api.ErrInvalid
		}
		if req.RunID != "" && req.RunID != a.RunID {
			return api.Event{}, api.ErrInvalid
		}
		if a.Status == api.AgentExited || a.Status == api.AgentClosed {
			return api.Event{}, api.ErrClosed
		}
		if req.RunID != "" {
			if _, err := s.db.ExecContext(ctx, `UPDATE agents SET last_seen_at=? WHERE id=?`, ts(s.now()), a.ID); err != nil {
				return api.Event{}, err
			}
		}
		if status := api.LifecycleStatus(req.Kind); status != "" && a.Status != status && !(a.Status == api.AgentRetired && status != api.AgentClosed && status != api.AgentExited) && !(req.Kind == api.EventDone && req.Data["runtimeStop"] == true && a.Status == api.AgentNeedsInput) {
			if _, err := s.setAgentStatus(ctx, req.AgentID, status, by, false); err != nil {
				return api.Event{}, err
			}
		}
		if req.Kind == api.EventNeedsInput && a.Status != api.AgentRetired {
			reason, _ := req.Data["reason"].(string)
			if reason != "permission" && reason != "authentication" && reason != "tool" {
				reason = ""
			}
			if reason == "" {
				switch {
				case strings.HasPrefix(req.Text, "Permission blocked"):
					reason = "permission"
				case strings.HasPrefix(req.Text, "Login required"):
					reason = "authentication"
				case strings.HasPrefix(req.Text, "Tool unavailable"):
					reason = "tool"
				}
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE agents SET blocked_reason=?,blocked_text=? WHERE id=?`, reason, req.Text, a.ID); err != nil {
				return api.Event{}, err
			}
		}

	}
	return s.addEvent(ctx, taskID, req.Kind, req.AgentID, req.Text, req.Data, by)
}

func (s *Store) addEvent(ctx context.Context, taskID, kind, agentID, text string, data map[string]any, by api.Caller) (api.Event, error) {
	e, err := s.insertEvent(ctx, s.db, taskID, kind, agentID, text, data, by)
	if err == nil {
		s.notify(taskID)
	}
	return e, err
}

type eventExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (s *Store) insertEvent(ctx context.Context, execer eventExecer, taskID, kind, agentID, text string, data map[string]any, by api.Caller) (api.Event, error) {
	e := api.Event{TaskID: taskID, Kind: kind, AgentID: agentID, Text: text, Data: data, By: by, CreatedAt: s.now()}
	encoded := ""
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return e, err
		}
		encoded = string(b)
	}
	res, err := execer.ExecContext(ctx, `INSERT INTO events (task_id,kind,agent_id,text,data,by_node,by_user,created_at) VALUES (?,?,?,?,?,?,?,?)`,
		taskID, kind, agentID, text, encoded, by.Node, by.User, ts(e.CreatedAt))
	if err != nil {
		return e, err
	}
	e.Seq, _ = res.LastInsertId()
	if agentID != "" {
		_, _ = execer.ExecContext(ctx, `UPDATE agents SET last_event_at=? WHERE id=?`, ts(e.CreatedAt), agentID)
	}
	_, _ = execer.ExecContext(ctx, `DELETE FROM events WHERE task_id=? AND seq <= (SELECT seq FROM events WHERE task_id=? ORDER BY seq DESC LIMIT 1 OFFSET ?)`,
		taskID, taskID, api.MaxEventsPerTask)
	return e, nil
}

// ListEvents returns events after seq for one task, or for all tasks when taskID is "".
func (s *Store) ListEvents(ctx context.Context, taskID string, after int64, limit int) ([]api.Event, error) {
	if limit <= 0 || limit > api.MaxLimit {
		limit = api.MaxLimit
	}
	q := `SELECT seq,task_id,kind,agent_id,text,data,by_node,by_user,created_at FROM events WHERE seq>?`
	args := []any{after}
	if taskID != "" {
		q += ` AND task_id=?`
		args = append(args, taskID)
	}
	q += ` ORDER BY seq LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.Event{}
	for rows.Next() {
		var e api.Event
		var data, created string
		if err := rows.Scan(&e.Seq, &e.TaskID, &e.Kind, &e.AgentID, &e.Text, &data, &e.By.Node, &e.By.User, &created); err != nil {
			return nil, err
		}
		if data != "" {
			_ = json.Unmarshal([]byte(data), &e.Data)
		}
		e.CreatedAt = parseTS(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// LatestSeq returns the newest event sequence number for a task (or globally).
func (s *Store) LatestSeq(ctx context.Context, taskID string) (int64, error) {
	var seq sql.NullInt64
	var err error
	if taskID == "" {
		err = s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM events`).Scan(&seq)
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM events WHERE task_id=?`, taskID).Scan(&seq)
	}
	return seq.Int64, err
}

// WaitEvents long-polls: it returns immediately when events exist after seq and
// otherwise waits for a change, the timeout, or context cancellation.
func (s *Store) WaitEvents(ctx context.Context, taskID string, after int64, limit int, wait time.Duration) ([]api.Event, error) {
	key := taskID
	if key == "" {
		key = Global
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		changed := s.Changed(key)
		events, err := s.ListEvents(ctx, taskID, after, limit)
		if err != nil || len(events) > 0 {
			return events, err
		}
		select {
		case <-changed:
		case <-deadline.C:
			return events, nil
		case <-ctx.Done():
			return events, nil
		}
	}
}
