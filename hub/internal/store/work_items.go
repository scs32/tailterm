package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/scs32/tailterm/hub/internal/api"
)

const workItemCols = `seq,id,task_id,kind,title,description,status,priority,revision,source_message_seq,created_agent,created_node,created_user,updated_agent,updated_node,updated_user,created_at,updated_at,narrative_scope_revision,completion_report_id,completion_report_version,completion_report_digest,completion_scope_revision`

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func validWorkItemKind(kind string) bool { return kind == "bug" || kind == "feature" }

func validWorkItemStatus(status string) bool {
	switch status {
	case "open", "in_progress", "blocked", "done", "dismissed":
		return true
	}
	return false
}

func validWorkItemPriority(priority string) bool {
	switch priority {
	case "low", "normal", "high", "urgent":
		return true
	}
	return false
}

func validWorkItemTitle(title string) bool {
	return api.ValidTaskName(title)
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == ':') {
			return false
		}
	}
	return true
}

func requestHash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func workItemConflict(message string) error {
	return fmt.Errorf("%w: %s", api.ErrConflict, message)
}

// closedTriggerReason names why a write citing request seq may not proceed:
// agentID's obligation on it is missing or closed. It returns "" when seq is
// 0 (the write cites nothing) or the obligation is still open. Message seqs
// are global, so a cross-project request resolves without a task filter.
func closedTriggerReason(ctx context.Context, q queryRower, agentID string, seq int64) (string, error) {
	if seq == 0 {
		return "", nil
	}
	var state, outcome, reason string
	var outcomeSeq int64
	err := q.QueryRowContext(ctx, `SELECT state,outcome,outcome_seq,reason FROM obligations WHERE message_seq=? AND agent_id=? AND needs IN (?,?)`,
		seq, agentID, api.ObligationNeedsOutcome, api.ObligationNeedsAnswer).Scan(&state, &outcome, &outcomeSeq, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprintf("triggering request #%d is not a request addressed to you", seq), nil
	}
	if err != nil || state != api.ObligationClosed {
		return "", err
	}
	switch outcome {
	case api.OutcomeWithdrawn:
		if reason == "" {
			return fmt.Sprintf("triggering request #%d was withdrawn by its sender; reread your inbox before writing", seq), nil
		}
		return fmt.Sprintf("triggering request #%d was withdrawn by its sender: %s; reread your inbox before writing", seq, reason), nil
	case api.OutcomeResult, api.OutcomeAnswered, api.OutcomeDeclined:
		if outcomeSeq > 0 {
			return fmt.Sprintf("triggering request #%d was already answered (outcome %s, #%d)", seq, outcome, outcomeSeq), nil
		}
		return fmt.Sprintf("triggering request #%d was already answered (outcome %s)", seq, outcome), nil
	}
	if reason == "" {
		return fmt.Sprintf("triggering request #%d is closed (%s)", seq, outcome), nil
	}
	return fmt.Sprintf("triggering request #%d is closed (%s: %s)", seq, outcome, reason), nil
}

// refuseClosedTrigger refuses a work-item write whose cited triggering
// request is closed for the writer (bug wi_60fda3c3fefa60c4).
func refuseClosedTrigger(ctx context.Context, q queryRower, agentID string, seq int64) error {
	reason, err := closedTriggerReason(ctx, q, agentID, seq)
	if err != nil || reason == "" {
		return err
	}
	return workItemConflict(reason)
}

// refuseScopeEditBeforeRelease refuses a title or description change while the
// item's accepted candidate awaits release: the change advances the scope
// revision, and the release claim then refuses the accepted candidate. The
// caller skips it for a deliberate scope change.
//
// It clears once no release of that candidate can still happen: the latest
// accepted entry is owner integrated, its latest job is released, superseded,
// refused or rolled back, or the entry failed with no job.
func refuseScopeEditBeforeRelease(ctx context.Context, q queryRower, item api.WorkItem) error {
	var entry, entryState, ownerIntegration string
	err := q.QueryRowContext(ctx, `SELECT id,state,owner_integration_json FROM team_queue_entries WHERE task_id=? AND item_id=? AND acceptance_json<>'' ORDER BY position DESC LIMIT 1`, item.TaskID, item.ID).Scan(&entry, &entryState, &ownerIntegration)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if ownerIntegration != "" {
		return nil
	}
	const advice = "a title or description change would invalidate it. Record evidence with tt work-items note, or repeat with --scope-change to change scope deliberately"
	var job, state string
	err = q.QueryRowContext(ctx, `SELECT id,state FROM release_jobs WHERE task_id=? AND entry_id=? ORDER BY rowid DESC LIMIT 1`, item.TaskID, entry).Scan(&job, &state)
	if errors.Is(err, sql.ErrNoRows) {
		if entryState == "failed" {
			return nil
		}
		return workItemConflict(fmt.Sprintf("accepted candidate awaits release (entry %s, no release job yet); %s", entry, advice))
	}
	if err != nil {
		return err
	}
	switch state {
	case "released", "superseded", "refused", "rolled_back":
		return nil
	}
	return workItemConflict(fmt.Sprintf("accepted candidate awaits release (job %s, state %s, entry %s); %s", job, state, entry, advice))
}

func scanWorkItem(row interface{ Scan(...any) error }) (api.WorkItem, error) {
	var item api.WorkItem
	var created, updated string
	var completion api.NarrativeReportPin
	err := row.Scan(&item.Seq, &item.ID, &item.TaskID, &item.Kind, &item.Title, &item.Description, &item.Status, &item.Priority, &item.Revision, &item.SourceMessageSeq,
		&item.CreatedBy.AgentID, &item.CreatedBy.Node, &item.CreatedBy.User, &item.UpdatedBy.AgentID, &item.UpdatedBy.Node, &item.UpdatedBy.User, &created, &updated,
		&item.ScopeRevision, &completion.ReportID, &completion.Version, &completion.Digest, &completion.ScopeRevision)
	item.CreatedAt, item.UpdatedAt = parseTS(created), parseTS(updated)
	if completion.ReportID != "" {
		item.CompletionReport = &completion
	}
	return item, err
}

func scanWorkItemDispatch(row interface{ Scan(...any) error }) (api.WorkItemDispatch, error) {
	var dispatch api.WorkItemDispatch
	var created string
	err := row.Scan(&dispatch.ID, &dispatch.ItemID, &dispatch.Revision, &dispatch.TargetTaskID, &dispatch.TargetAgentID, &dispatch.MessageSeq, &created)
	dispatch.CreatedAt = parseTS(created)
	return dispatch, err
}

func getWorkItem(q queryRower, ctx context.Context, taskID, itemID string) (api.WorkItem, error) {
	item, err := scanWorkItem(q.QueryRowContext(ctx, `SELECT `+workItemCols+` FROM work_items WHERE task_id=? AND id=?`, taskID, itemID))
	if errors.Is(err, sql.ErrNoRows) {
		return item, api.ErrNotFound
	}
	return item, err
}

func loadLastDispatch(q queryRower, ctx context.Context, item *api.WorkItem) error {
	dispatch, err := scanWorkItemDispatch(q.QueryRowContext(ctx, `SELECT id,item_id,item_revision,target_task_id,target_agent_id,message_seq,created_at FROM work_item_dispatches WHERE item_id=? ORDER BY seq DESC LIMIT 1`, item.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	item.LastDispatch = &dispatch
	return nil
}

func validateWorkItemAgent(q queryRower, ctx context.Context, taskID, agentID string) error {
	if agentID == "" {
		return nil
	}
	if !api.ValidID(agentID, "agt") {
		return api.ErrInvalid
	}
	var found string
	if err := q.QueryRowContext(ctx, `SELECT id FROM agents WHERE id=? AND task_id=?`, agentID, taskID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return api.ErrInvalid
		}
		return err
	}
	return nil
}

func validateSourceMessage(q queryRower, ctx context.Context, taskID string, seq int64) error {
	if seq == 0 {
		return nil
	}
	if seq < 0 {
		return api.ErrInvalid
	}
	var sender string
	if err := q.QueryRowContext(ctx, `SELECT from_agent FROM messages WHERE task_id=? AND seq=?`, taskID, seq).Scan(&sender); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return api.ErrInvalid
		}
		return err
	}
	return validateWorkItemAgent(q, ctx, taskID, sender)
}

func (s *Store) GetWorkItem(ctx context.Context, taskID, itemID string) (api.WorkItem, error) {
	if !api.ValidID(taskID, "tsk") || !api.ValidID(itemID, "wi") {
		return api.WorkItem{}, api.ErrInvalid
	}
	item, err := getWorkItem(s.db, ctx, taskID, itemID)
	if err != nil {
		return item, err
	}
	if err = loadLastDispatch(s.db, ctx, &item); err != nil {
		return item, err
	}
	item.Budget, err = loadTokenBudget(ctx, s.db, item.TaskID, item.ID)
	return item, err
}

func (s *Store) ListWorkItems(ctx context.Context, taskID, kind, status string, after int64, limit int) (api.WorkItemList, error) {
	if after < 0 || (taskID != "" && !api.ValidID(taskID, "tsk")) || (kind != "" && !validWorkItemKind(kind)) || (status != "" && !validWorkItemStatus(status)) {
		return api.WorkItemList{}, api.ErrInvalid
	}
	if taskID != "" {
		if _, err := s.GetTask(ctx, taskID); err != nil {
			return api.WorkItemList{}, err
		}
	}
	if limit <= 0 || limit > api.MaxLimit {
		limit = api.MaxLimit
	}
	query := `SELECT ` + workItemCols + ` FROM work_items WHERE seq>?`
	args := []any{after}
	if taskID != "" {
		query += ` AND task_id=?`
		args = append(args, taskID)
	}
	if kind != "" {
		query += ` AND kind=?`
		args = append(args, kind)
	}
	if status != "" {
		query += ` AND status=?`
		args = append(args, status)
	}
	query += ` ORDER BY seq LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return api.WorkItemList{}, err
	}
	items := []api.WorkItem{}
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			rows.Close()
			return api.WorkItemList{}, err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return api.WorkItemList{}, err
	}
	rows.Close()
	for i := range items {
		if err = loadLastDispatch(s.db, ctx, &items[i]); err != nil {
			return api.WorkItemList{}, err
		}
		if items[i].Budget, err = loadTokenBudget(ctx, s.db, items[i].TaskID, items[i].ID); err != nil {
			return api.WorkItemList{}, err
		}
	}
	list := api.WorkItemList{Items: items}
	if len(items) > 0 {
		list.Next = items[len(items)-1].Seq
	}
	return list, nil
}

func (s *Store) CreateWorkItem(ctx context.Context, taskID string, req api.CreateWorkItemRequest, by api.Caller) (api.WorkItem, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if req.Priority == "" {
		req.Priority = "normal"
	}
	if !api.ValidID(taskID, "tsk") || !validWorkItemKind(req.Kind) || !validWorkItemTitle(req.Title) || !api.ValidText(req.Description, api.MaxTextLen) || !validWorkItemPriority(req.Priority) || !validRequestID(req.RequestID) || req.SourceMessageSeq < 0 ||
		req.TriggerSeq < 0 || (req.TriggerSeq > 0 && req.AgentID == "") {
		return api.WorkItem{}, api.ErrInvalid
	}
	payload := requestHash(req)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.WorkItem{}, err
	}
	defer tx.Rollback()
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return api.WorkItem{}, api.ErrNotFound
	}
	if err != nil {
		return api.WorkItem{}, err
	}
	var priorHash, priorItem string
	err = tx.QueryRowContext(ctx, `SELECT payload_hash,item_id FROM work_item_requests WHERE task_id=? AND operation='create' AND request_id=?`, taskID, req.RequestID).Scan(&priorHash, &priorItem)
	if err == nil {
		if priorHash != payload {
			return api.WorkItem{}, workItemConflict("request ID was already used with different create data")
		}
		item, err := getWorkItem(tx, ctx, taskID, priorItem)
		if err == nil {
			err = loadLastDispatch(tx, ctx, &item)
		}
		return item, err
	}
	if err != sql.ErrNoRows {
		return api.WorkItem{}, err
	}
	// Broker phase 3.1: an agent holding unacknowledged work is refused; a
	// retried request that already committed replays above.
	if err := ackGate(ctx, tx, req.AgentID, "", 0, s.now()); err != nil {
		return api.WorkItem{}, err
	}
	// After the replay, so a create saved before a withdrawal still replays,
	// and the ack gate, and before the task and agent checks, so the trigger
	// reason wins over them (bug wi_fa80fcbfc4430606).
	if err := refuseClosedTrigger(ctx, tx, req.AgentID, req.TriggerSeq); err != nil {
		return api.WorkItem{}, err
	}
	if task.Status != api.TaskOpen {
		return api.WorkItem{}, api.ErrClosed
	}
	if err = validateWorkItemAgent(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItem{}, err
	}
	if err = refuseStewardWrite(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItem{}, err
	}
	if err = validateSourceMessage(tx, ctx, taskID, req.SourceMessageSeq); err != nil {
		return api.WorkItem{}, err
	}
	now := s.now()
	item := api.WorkItem{ID: api.NewID("wi"), TaskID: taskID, Kind: req.Kind, Title: req.Title, Description: req.Description, Status: "open", Priority: req.Priority, Revision: 1, ScopeRevision: 1, SourceMessageSeq: req.SourceMessageSeq,
		CreatedBy: api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User}, UpdatedBy: api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User}, CreatedAt: now, UpdatedAt: now}
	result, err := tx.ExecContext(ctx, `INSERT INTO work_items(id,task_id,kind,title,description,status,priority,revision,source_message_seq,created_agent,created_node,created_user,updated_agent,updated_node,updated_user,created_at,updated_at,narrative_scope_revision) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		item.ID, item.TaskID, item.Kind, item.Title, item.Description, item.Status, item.Priority, item.Revision, item.SourceMessageSeq, item.CreatedBy.AgentID, item.CreatedBy.Node, item.CreatedBy.User, item.UpdatedBy.AgentID, item.UpdatedBy.Node, item.UpdatedBy.User, ts(now), ts(now), item.ScopeRevision)
	if err != nil {
		return api.WorkItem{}, err
	}
	item.Seq, _ = result.LastInsertId()
	fields, _ := json.Marshal(map[string]any{"kind": item.Kind, "title": item.Title, "description": item.Description, "status": item.Status, "priority": item.Priority, "sourceMessageSeq": item.SourceMessageSeq})
	changeResult, err := tx.ExecContext(ctx, `INSERT INTO work_item_changes(item_id,revision,kind,fields,agent_id,by_node,by_user,created_at) VALUES(?,1,'created',?,?,?,?,?)`, item.ID, string(fields), req.AgentID, by.Node, by.User, ts(now))
	if err != nil {
		return api.WorkItem{}, err
	}
	changeSeq, err := changeResult.LastInsertId()
	if err != nil {
		return api.WorkItem{}, err
	}
	creationFields := []string{"description", "kind", "priority", "sourceMessageSeq", "status", "title"}
	if err = insertWorkItemRevision(ctx, tx, revisionFromItem(item, "", "created", "native", creationFields), changeSeq); err != nil {
		return api.WorkItem{}, err
	}
	if err = refreshWorkItemHistoryState(ctx, tx, item, ts(now)); err != nil {
		return api.WorkItem{}, err
	}
	if err = s.syncQueueForWorkItem(ctx, tx, item, "", by); err != nil {
		return api.WorkItem{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_item_requests(task_id,operation,request_id,payload_hash,item_id,created_at) VALUES(?,'create',?,?,?,?)`, taskID, req.RequestID, payload, item.ID, ts(now)); err != nil {
		return api.WorkItem{}, err
	}
	if _, err = s.insertEvent(ctx, tx, taskID, "work_item_created", req.AgentID, item.Title, map[string]any{"itemId": item.ID, "kind": item.Kind, "revision": item.Revision}, by); err != nil {
		return api.WorkItem{}, err
	}
	if err = tx.Commit(); err != nil {
		return api.WorkItem{}, err
	}
	s.notify(taskID)
	return item, nil
}

func (s *Store) UpdateWorkItem(ctx context.Context, taskID, itemID string, req api.UpdateWorkItemRequest, by api.Caller) (api.WorkItem, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !api.ValidID(taskID, "tsk") || !api.ValidID(itemID, "wi") || req.Revision < 1 || (req.Title == nil && req.Description == nil && req.Status == nil && req.Priority == nil) ||
		(req.ScopeChange && req.Title == nil && req.Description == nil) {
		return api.WorkItem{}, api.ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.WorkItem{}, err
	}
	defer tx.Rollback()
	// Broker phase 3.1: an agent holding unacknowledged work is refused.
	if err := ackGate(ctx, tx, req.AgentID, "", 0, s.now()); err != nil {
		return api.WorkItem{}, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return api.WorkItem{}, api.ErrNotFound
	}
	if err != nil {
		return api.WorkItem{}, err
	}
	if task.Status != api.TaskOpen {
		return api.WorkItem{}, api.ErrClosed
	}
	item, err := getWorkItem(tx, ctx, taskID, itemID)
	if err != nil {
		return api.WorkItem{}, err
	}
	if item.Revision != req.Revision {
		return api.WorkItem{}, workItemConflict("work item revision changed; refresh it before updating")
	}
	if (req.Title != nil || req.Description != nil) && !req.ScopeChange {
		if err = refuseScopeEditBeforeRelease(ctx, tx, item); err != nil {
			return api.WorkItem{}, err
		}
	}
	if req.Status != nil && *req.Status == "done" {
		gateItem := item
		gateItem.Status = "done" // known failures are checked against the status being saved
		if req.Title != nil || req.Description != nil {
			gateItem.ScopeRevision++
		}
		if err = reviewCompletion(ctx, tx, gateItem, ""); err != nil {
			return api.WorkItem{}, err
		}
		if _, err = doneSaveQueueGate(ctx, tx, taskID, itemID, req.AgentID, nil); err != nil {
			return api.WorkItem{}, err
		}
	}
	transitioningDone := item.Kind == "feature" && item.Status != "done" && req.Status != nil && *req.Status == "done"
	// Only a change into done or dismissed ends the item's entries: an edit
	// of an item already terminal leaves their entry holds as saved.
	endingItem := item.Status != "done" && item.Status != "dismissed" && req.Status != nil && (*req.Status == "done" || *req.Status == "dismissed")
	if transitioningDone {
		if req.Title != nil || req.Description != nil {
			return api.WorkItem{}, api.ErrNarrativeReportStale
		}
		if err = validateNarrativeCompletion(ctx, tx, item, req.CompletionReport); err != nil {
			return api.WorkItem{}, err
		}
	}
	if err = validateWorkItemAgent(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItem{}, err
	}
	if err = refuseStewardWrite(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItem{}, err
	}
	changed := map[string]any{}
	changedFields := []string{}
	if req.Title != nil {
		if !validWorkItemTitle(*req.Title) {
			return api.WorkItem{}, api.ErrInvalid
		}
		item.Title = *req.Title
		changed["title"] = item.Title
		changedFields = append(changedFields, "title")
	}
	if req.Description != nil {
		if !api.ValidText(*req.Description, api.MaxTextLen) {
			return api.WorkItem{}, api.ErrInvalid
		}
		item.Description = *req.Description
		changed["description"] = item.Description
		changedFields = append(changedFields, "description")
	}
	if req.Title != nil || req.Description != nil {
		item.ScopeRevision++
	}
	if req.Status != nil {
		if !validWorkItemStatus(*req.Status) {
			return api.WorkItem{}, api.ErrInvalid
		}
		item.Status = *req.Status
		changed["status"] = item.Status
		changedFields = append(changedFields, "status")
	}
	if req.Priority != nil {
		if !validWorkItemPriority(*req.Priority) {
			return api.WorkItem{}, api.ErrInvalid
		}
		item.Priority = *req.Priority
		changed["priority"] = item.Priority
		changedFields = append(changedFields, "priority")
	}
	now := s.now()
	item.Revision++
	item.UpdatedAt = now
	item.UpdatedBy = api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User}
	if transitioningDone {
		item.CompletionReport = req.CompletionReport
	}
	completion := api.NarrativeReportPin{}
	if item.CompletionReport != nil {
		completion = *item.CompletionReport
	}
	result, err := tx.ExecContext(ctx, `UPDATE work_items SET title=?,description=?,status=?,priority=?,revision=?,updated_agent=?,updated_node=?,updated_user=?,updated_at=?,narrative_scope_revision=?,completion_report_id=?,completion_report_version=?,completion_report_digest=?,completion_scope_revision=? WHERE task_id=? AND id=? AND revision=?`,
		item.Title, item.Description, item.Status, item.Priority, item.Revision, item.UpdatedBy.AgentID, item.UpdatedBy.Node, item.UpdatedBy.User, ts(now), item.ScopeRevision, completion.ReportID, completion.Version, completion.Digest, completion.ScopeRevision, taskID, itemID, req.Revision)
	if err != nil {
		return api.WorkItem{}, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return api.WorkItem{}, err
	}
	if rows != 1 {
		return api.WorkItem{}, workItemConflict("work item revision changed; refresh it before updating")
	}
	fields, _ := json.Marshal(changed)
	changeResult, err := tx.ExecContext(ctx, `INSERT INTO work_item_changes(item_id,revision,kind,fields,agent_id,by_node,by_user,created_at) VALUES(?,?,'updated',?,?,?,?,?)`, item.ID, item.Revision, string(fields), req.AgentID, by.Node, by.User, ts(now))
	if err != nil {
		return api.WorkItem{}, err
	}
	changeSeq, err := changeResult.LastInsertId()
	if err != nil {
		return api.WorkItem{}, err
	}
	if err = insertWorkItemRevision(ctx, tx, revisionFromItem(item, "", "updated", "native", changedFields), changeSeq); err != nil {
		return api.WorkItem{}, err
	}
	if transitioningDone {
		if err = insertNarrativeCompletion(ctx, tx, item, completion, req.AgentID, "", by, now); err != nil {
			return api.WorkItem{}, err
		}
	}
	if err = refreshWorkItemHistoryState(ctx, tx, item, ts(now)); err != nil {
		return api.WorkItem{}, err
	}
	if err = s.syncQueueForWorkItem(ctx, tx, item, "", by); err != nil {
		return api.WorkItem{}, err
	}
	if endingItem {
		if err = liftItemEntryReleaseHolds(ctx, tx, taskID, item.ID, item.Status, req.AgentID, "", ts(now)); err != nil {
			return api.WorkItem{}, err
		}
	}
	if _, err = s.insertEvent(ctx, tx, taskID, "work_item_updated", req.AgentID, item.Title, map[string]any{"itemId": item.ID, "kind": item.Kind, "revision": item.Revision, "fields": changedFields}, by); err != nil {
		return api.WorkItem{}, err
	}
	if err = tx.Commit(); err != nil {
		return api.WorkItem{}, err
	}
	s.notify(taskID)
	return item, nil
}

func validateCreateWorkItemUpdate(taskID, itemID string, req api.CreateWorkItemUpdate) error {
	if !api.ValidID(taskID, "tsk") || !api.ValidID(itemID, "wi") || req.ExpectedRevision < 1 || !validRequestID(req.RequestID) ||
		(req.AgentID != "" && !api.ValidID(req.AgentID, "agt")) || (req.RunID != "" && (req.AgentID == "" || !validRunID(req.RunID))) ||
		req.TriggerSeq < 0 || (req.TriggerSeq > 0 && req.AgentID == "") {
		return api.ErrInvalid
	}
	if req.EstimateTokens != nil || req.EstimateBasis != nil {
		// An estimate is saved alone: it never rides a change to the item.
		if req.EstimateTokens == nil || req.Title != nil || req.Description != nil || req.Status != nil || req.Priority != nil || req.CompletionReport != nil || req.QueueAcceptance != nil || req.ScopeChange {
			return api.ErrInvalid
		}
		tokens, basis := *req.EstimateTokens, ""
		if req.EstimateBasis != nil {
			basis = *req.EstimateBasis
		}
		if tokens < 0 || tokens > api.MaxEstimateTokens || (tokens == 0) != (basis == "") || !validEstimateBasis(basis) {
			return api.ErrInvalid
		}
		return nil
	}
	if req.Title == nil && req.Description == nil && req.Status == nil && req.Priority == nil {
		return api.ErrInvalid
	}
	if req.ScopeChange && req.Title == nil && req.Description == nil {
		return api.ErrInvalid
	}
	if req.Title != nil && !validWorkItemTitle(*req.Title) {
		return api.ErrInvalid
	}
	if req.Description != nil && !api.ValidText(*req.Description, api.MaxTextLen) {
		return api.ErrInvalid
	}
	if req.Status != nil && !validWorkItemStatus(*req.Status) {
		return api.ErrInvalid
	}
	if req.Priority != nil && !validWorkItemPriority(*req.Priority) {
		return api.ErrInvalid
	}
	if a := req.QueueAcceptance; a != nil && (req.Status == nil || *req.Status != "done" || req.RunID == "" || !validTeamQueueID(a.EntryID) || a.Worktree == "" || a.Branch == "" || a.Commit == "") {
		return api.ErrInvalid
	}
	return nil
}

// validEstimateBasis accepts one line of at most MaxEstimateBasisBytes.
func validEstimateBasis(basis string) bool {
	if len(basis) > api.MaxEstimateBasisBytes || !utf8.ValidString(basis) || strings.TrimSpace(basis) != basis {
		return false
	}
	for _, r := range basis {
		if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' {
			return false
		}
	}
	return true
}

func scanWorkItemUpdateReceipt(row rowScanner) (api.WorkItemUpdateReceipt, string, error) {
	var receipt api.WorkItemUpdateReceipt
	var created, payload string
	err := row.Scan(&receipt.ID, &receipt.RequestID, &receipt.TaskID, &receipt.ItemID, &receipt.ResultRevision, &created, &payload)
	receipt.CreatedAt = parseTS(created)
	return receipt, payload, err
}

func findWorkItemUpdateReceipt(q queryRower, ctx context.Context, taskID, itemID, requestID, agentID string, by api.Caller) (api.WorkItemUpdateReceipt, string, error) {
	receipt, payload, err := scanWorkItemUpdateReceipt(q.QueryRowContext(ctx, `SELECT receipt_id,request_id,task_id,item_id,result_revision,created_at,payload_hash FROM work_item_update_requests WHERE task_id=? AND item_id=? AND agent_id=? AND by_node=? AND by_user=? AND request_id=?`, taskID, itemID, agentID, by.Node, by.User, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return receipt, payload, api.ErrNotFound
	}
	return receipt, payload, err
}

func findAnyWorkItemUpdateReceipt(q queryRower, ctx context.Context, taskID, requestID, agentID string, by api.Caller) (api.WorkItemUpdateReceipt, string, error) {
	receipt, payload, err := scanWorkItemUpdateReceipt(q.QueryRowContext(ctx, `SELECT receipt_id,request_id,task_id,item_id,result_revision,created_at,payload_hash FROM work_item_update_requests WHERE task_id=? AND agent_id=? AND by_node=? AND by_user=? AND request_id=?`, taskID, agentID, by.Node, by.User, requestID))
	if errors.Is(err, sql.ErrNoRows) {
		return receipt, payload, api.ErrNotFound
	}
	return receipt, payload, err
}

func loadWorkItemUpdateResult(q queryRower, ctx context.Context, receipt api.WorkItemUpdateReceipt) (api.WorkItemUpdateResult, error) {
	revision, err := scanWorkItemRevision(q.QueryRowContext(ctx, `SELECT `+workItemRevisionCols+` FROM work_item_revisions WHERE item_task_id=? AND item_id=? AND revision=?`, receipt.TaskID, receipt.ItemID, receipt.ResultRevision))
	result := api.WorkItemUpdateResult{Revision: revision, Receipt: receipt}
	if err != nil {
		return result, err
	}
	// An estimate save returns the estimate that request saved, whatever the
	// item shows now.
	var estimate api.WorkItemEstimate
	var created string
	err = q.QueryRowContext(ctx, `SELECT tokens,basis,agent_id,by_node,by_user,created_at FROM work_item_estimates WHERE receipt_id=?`, receipt.ID).Scan(&estimate.Tokens, &estimate.Basis, &estimate.SetBy.AgentID, &estimate.SetBy.Node, &estimate.SetBy.User, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	estimate.SetAt = parseTS(created)
	result.Estimate = &estimate
	return result, nil
}

// saveWorkItemEstimate stores a token estimate beside the item. The item
// keeps its revision, scope revision, updated time and updater, and gets no
// revision row or queue sync, so a queued, running or accepted entry and a
// frozen verification plan stay valid. The caller holds the write lock and
// has replayed a prior receipt, gated acknowledgements and matched revision.
func (s *Store) saveWorkItemEstimate(ctx context.Context, tx *sql.Tx, item api.WorkItem, req api.CreateWorkItemUpdate, payload string, by api.Caller) (api.WorkItemUpdateResult, error) {
	zero := api.WorkItemUpdateResult{}
	if err := validateWorkItemAgent(tx, ctx, item.TaskID, req.AgentID); err != nil {
		return zero, err
	}
	if err := refuseStewardWrite(tx, ctx, item.TaskID, req.AgentID); err != nil {
		return zero, err
	}
	if req.AgentID != "" {
		var role, currentRun string
		if err := tx.QueryRowContext(ctx, `SELECT role,run_id FROM agents WHERE task_id=? AND id=?`, item.TaskID, req.AgentID).Scan(&role, &currentRun); err != nil {
			return zero, err
		}
		if role != api.AgentRoleDatabaseHandler {
			return zero, workItemConflict("only the database handler sets an estimate")
		}
		if req.RunID != "" && currentRun != req.RunID {
			return zero, workItemConflict("agent run changed; refresh identity before updating")
		}
	}
	tokens, basis := *req.EstimateTokens, ""
	if req.EstimateBasis != nil {
		basis = *req.EstimateBasis
	}
	now := s.now()
	setter := api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User}
	update, err := tx.ExecContext(ctx, `UPDATE work_items SET estimate_tokens=?,estimate_basis=?,estimate_set_at=?,estimate_agent=?,estimate_node=?,estimate_user=? WHERE task_id=? AND id=? AND revision=?`,
		tokens, basis, ts(now), setter.AgentID, setter.Node, setter.User, item.TaskID, item.ID, req.ExpectedRevision)
	if err != nil {
		return zero, err
	}
	if rows, err := update.RowsAffected(); err != nil {
		return zero, err
	} else if rows != 1 {
		return zero, workItemConflict("work item revision changed; refresh it before updating")
	}
	receipt := api.WorkItemUpdateReceipt{ID: api.NewID("wir"), RequestID: req.RequestID, TaskID: item.TaskID, ItemID: item.ID, ResultRevision: item.Revision, CreatedAt: now}
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_item_update_requests(receipt_id,task_id,item_id,agent_id,run_id,by_node,by_user,request_id,payload_hash,result_revision,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, receipt.ID, item.TaskID, item.ID, req.AgentID, req.RunID, by.Node, by.User, req.RequestID, payload, item.Revision, ts(now)); err != nil {
		return zero, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_item_estimates(receipt_id,task_id,item_id,item_revision,tokens,basis,agent_id,run_id,by_node,by_user,request_id,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, receipt.ID, item.TaskID, item.ID, item.Revision, tokens, basis, req.AgentID, req.RunID, by.Node, by.User, req.RequestID, ts(now)); err != nil {
		return zero, err
	}
	if _, err = s.insertEvent(ctx, tx, item.TaskID, "work_item_updated", req.AgentID, item.Title, map[string]any{"itemId": item.ID, "kind": item.Kind, "revision": item.Revision, "fields": []string{"estimate"}, "requestId": req.RequestID}, by); err != nil {
		return zero, err
	}
	result, err := loadWorkItemUpdateResult(tx, ctx, receipt)
	if err != nil {
		return zero, err
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	s.notify(item.TaskID)
	return result, nil
}

// CreateWorkItemUpdate performs a recoverable CAS update. Receipt lookup occurs
// before mutable lifecycle checks so an exact retry remains valid after later
// edits, project closure, agent retirement, or hub restart.
func (s *Store) CreateWorkItemUpdate(ctx context.Context, taskID, itemID string, req api.CreateWorkItemUpdate, by api.Caller) (api.WorkItemUpdateResult, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := validateCreateWorkItemUpdate(taskID, itemID, req); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	payload := requestHash(struct {
		ItemID  string                   `json:"itemId"`
		Request api.CreateWorkItemUpdate `json:"request"`
	}{itemID, req})
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	defer tx.Rollback()
	receipt, priorHash, receiptErr := findAnyWorkItemUpdateReceipt(tx, ctx, taskID, req.RequestID, req.AgentID, by)
	if receiptErr == nil {
		if priorHash != payload {
			return api.WorkItemUpdateResult{}, false, workItemConflict("request ID was already used with different update data")
		}
		result, err := loadWorkItemUpdateResult(tx, ctx, receipt)
		return result, true, err
	}
	if !errors.Is(receiptErr, api.ErrNotFound) {
		return api.WorkItemUpdateResult{}, false, receiptErr
	}
	// Broker phase 3.1: gated after the replay, like PostMessage.
	if err := ackGate(ctx, tx, req.AgentID, req.RunID, 0, s.now()); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	// After the replay, so a write saved before a withdrawal still replays,
	// and the ack gate, and before the item checks, so the trigger reason
	// wins over them.
	if err := refuseClosedTrigger(ctx, tx, req.AgentID, req.TriggerSeq); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return api.WorkItemUpdateResult{}, false, api.ErrNotFound
	}
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if task.Status != api.TaskOpen {
		return api.WorkItemUpdateResult{}, false, api.ErrClosed
	}
	item, err := getWorkItem(tx, ctx, taskID, itemID)
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if item.Revision != req.ExpectedRevision {
		return api.WorkItemUpdateResult{}, false, workItemConflict("work item revision changed; refresh it before updating")
	}
	if req.EstimateTokens != nil {
		result, err := s.saveWorkItemEstimate(ctx, tx, item, req, payload, by)
		return result, false, err
	}
	if (req.Title != nil || req.Description != nil) && !req.ScopeChange {
		if err = refuseScopeEditBeforeRelease(ctx, tx, item); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
	}
	var queueEntry *api.TeamQueueEntry
	if req.Status != nil && *req.Status == "done" {
		gateItem := item
		gateItem.Status = "done" // known failures are checked against the status being saved
		if req.Title != nil || req.Description != nil {
			gateItem.ScopeRevision++
		}
		if err = reviewCompletion(ctx, tx, gateItem, ""); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
		if queueEntry, err = doneSaveQueueGate(ctx, tx, taskID, itemID, req.AgentID, req.QueueAcceptance); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
	}
	transitioningDone := item.Kind == "feature" && item.Status != "done" && req.Status != nil && *req.Status == "done"
	// Only a change into done or dismissed ends the item's entries: an edit
	// of an item already terminal leaves their entry holds as saved.
	endingItem := item.Status != "done" && item.Status != "dismissed" && req.Status != nil && (*req.Status == "done" || *req.Status == "dismissed")
	if transitioningDone {
		if req.Title != nil || req.Description != nil {
			return api.WorkItemUpdateResult{}, false, api.ErrNarrativeReportStale
		}
		if err = validateNarrativeCompletion(ctx, tx, item, req.CompletionReport); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
	}
	if err = validateWorkItemAgent(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if err = refuseStewardWrite(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if req.RunID != "" {
		var currentRun string
		if err := tx.QueryRowContext(ctx, `SELECT run_id FROM agents WHERE task_id=? AND id=?`, taskID, req.AgentID).Scan(&currentRun); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
		if currentRun != req.RunID {
			return api.WorkItemUpdateResult{}, false, workItemConflict("agent run changed; refresh identity before updating")
		}
	}
	changed := map[string]any{}
	changedFields := []string{}
	if req.Title != nil {
		item.Title = *req.Title
		changed["title"] = item.Title
		changedFields = append(changedFields, "title")
	}
	if req.Description != nil {
		item.Description = *req.Description
		changed["description"] = item.Description
		changedFields = append(changedFields, "description")
	}
	if req.Status != nil {
		item.Status = *req.Status
		changed["status"] = item.Status
		changedFields = append(changedFields, "status")
	}
	if req.Priority != nil {
		item.Priority = *req.Priority
		changed["priority"] = item.Priority
		changedFields = append(changedFields, "priority")
	}
	if req.Title != nil || req.Description != nil {
		item.ScopeRevision++
	}
	now := s.now()
	item.Revision++
	item.UpdatedAt = now
	item.UpdatedBy = api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User}
	if transitioningDone {
		item.CompletionReport = req.CompletionReport
	}
	completion := api.NarrativeReportPin{}
	if item.CompletionReport != nil {
		completion = *item.CompletionReport
	}
	update, err := tx.ExecContext(ctx, `UPDATE work_items SET title=?,description=?,status=?,priority=?,revision=?,updated_agent=?,updated_node=?,updated_user=?,updated_at=?,narrative_scope_revision=?,completion_report_id=?,completion_report_version=?,completion_report_digest=?,completion_scope_revision=? WHERE task_id=? AND id=? AND revision=?`, item.Title, item.Description, item.Status, item.Priority, item.Revision, item.UpdatedBy.AgentID, item.UpdatedBy.Node, item.UpdatedBy.User, ts(now), item.ScopeRevision, completion.ReportID, completion.Version, completion.Digest, completion.ScopeRevision, taskID, itemID, req.ExpectedRevision)
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	rows, err := update.RowsAffected()
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if rows != 1 {
		return api.WorkItemUpdateResult{}, false, workItemConflict("work item revision changed; refresh it before updating")
	}
	fields, _ := json.Marshal(changed)
	change, err := tx.ExecContext(ctx, `INSERT INTO work_item_changes(item_id,revision,kind,fields,agent_id,by_node,by_user,created_at) VALUES(?,?,'updated',?,?,?,?,?)`, item.ID, item.Revision, string(fields), req.AgentID, by.Node, by.User, ts(now))
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	changeSeq, err := change.LastInsertId()
	if err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	revision := revisionFromItem(item, req.RunID, "updated", "native", changedFields)
	if err = insertWorkItemRevision(ctx, tx, revision, changeSeq); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if transitioningDone {
		if err = insertNarrativeCompletion(ctx, tx, item, completion, req.AgentID, req.RunID, by, now); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
	}
	receipt = api.WorkItemUpdateReceipt{ID: api.NewID("wir"), RequestID: req.RequestID, TaskID: taskID, ItemID: itemID, ResultRevision: item.Revision, CreatedAt: now}
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_item_update_requests(receipt_id,task_id,item_id,agent_id,run_id,by_node,by_user,request_id,payload_hash,result_revision,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, receipt.ID, taskID, itemID, req.AgentID, req.RunID, by.Node, by.User, req.RequestID, payload, item.Revision, ts(now)); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if err = refreshWorkItemHistoryState(ctx, tx, item, ts(now)); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if err = s.syncQueueForWorkItem(ctx, tx, item, req.RunID, by); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if queueEntry != nil {
		if err = acceptTeamQueueOnDoneSave(ctx, tx, task, queueEntry, *req.QueueAcceptance, req.AgentID, req.RunID, receipt.ID, ts(now)); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
	}
	// After acceptance, so an accepted entry's new job takes its hold first.
	if endingItem {
		if err = liftItemEntryReleaseHolds(ctx, tx, taskID, item.ID, item.Status, req.AgentID, req.RunID, ts(now)); err != nil {
			return api.WorkItemUpdateResult{}, false, err
		}
	}
	if _, err = s.insertEvent(ctx, tx, taskID, "work_item_updated", req.AgentID, item.Title, map[string]any{"itemId": item.ID, "kind": item.Kind, "revision": item.Revision, "fields": changedFields, "requestId": req.RequestID}, by); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return api.WorkItemUpdateResult{}, false, err
	}
	s.notify(taskID)
	return api.WorkItemUpdateResult{Revision: revision, Receipt: receipt}, false, nil
}

func (s *Store) GetWorkItemUpdateReceipt(ctx context.Context, taskID, itemID, requestID, agentID string, by api.Caller) (api.WorkItemUpdateResult, error) {
	if !api.ValidID(taskID, "tsk") || !api.ValidID(itemID, "wi") || !validRequestID(requestID) || (agentID != "" && !api.ValidID(agentID, "agt")) {
		return api.WorkItemUpdateResult{}, api.ErrInvalid
	}
	receipt, _, err := findWorkItemUpdateReceipt(s.db, ctx, taskID, itemID, requestID, agentID, by)
	if err != nil {
		return api.WorkItemUpdateResult{}, err
	}
	return loadWorkItemUpdateResult(s.db, ctx, receipt)
}

func (s *Store) DispatchWorkItem(ctx context.Context, taskID, itemID string, req api.DispatchWorkItemRequest, by api.Caller) (api.WorkItemDispatchResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if req.TargetTaskID == "" {
		req.TargetTaskID = taskID
	}
	if !api.ValidID(taskID, "tsk") || !api.ValidID(itemID, "wi") || !api.ValidID(req.TargetTaskID, "tsk") || req.Revision < 1 || !validRequestID(req.RequestID) {
		return api.WorkItemDispatchResult{}, api.ErrInvalid
	}
	payload := requestHash(struct {
		ItemID string
		Req    api.DispatchWorkItemRequest
	}{itemID, req})
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	defer tx.Rollback()
	item, err := getWorkItem(tx, ctx, taskID, itemID)
	if err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	var priorHash, dispatchID string
	err = tx.QueryRowContext(ctx, `SELECT payload_hash,dispatch_id FROM work_item_requests WHERE task_id=? AND operation='dispatch' AND request_id=?`, taskID, req.RequestID).Scan(&priorHash, &dispatchID)
	if err == nil {
		if priorHash != payload {
			return api.WorkItemDispatchResult{}, workItemConflict("request ID was already used with different dispatch data")
		}
		dispatch, err := scanWorkItemDispatch(tx.QueryRowContext(ctx, `SELECT id,item_id,item_revision,target_task_id,target_agent_id,message_seq,created_at FROM work_item_dispatches WHERE id=?`, dispatchID))
		if err != nil {
			return api.WorkItemDispatchResult{}, err
		}
		item.LastDispatch = &dispatch
		queueReceipt, err := loadQueueDispatchReceipt(tx, ctx, dispatch.ID)
		if err != nil {
			return api.WorkItemDispatchResult{}, err
		}
		queueReceipt.Replay = true
		return api.WorkItemDispatchResult{Item: item, Dispatch: dispatch, Queue: &queueReceipt}, nil
	}
	if err != sql.ErrNoRows {
		return api.WorkItemDispatchResult{}, err
	}
	// Broker phase 3.1: gated after the replay, like PostMessage.
	if err := ackGate(ctx, tx, req.AgentID, "", 0, s.now()); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if item.Revision != req.Revision {
		return api.WorkItemDispatchResult{}, workItemConflict("work item revision changed; refresh it before dispatching")
	}
	sourceTask, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, taskID))
	if err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	targetTask, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id=?`, req.TargetTaskID))
	if errors.Is(err, sql.ErrNoRows) {
		return api.WorkItemDispatchResult{}, api.ErrNotFound
	}
	if err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if sourceTask.Status != api.TaskOpen || targetTask.Status != api.TaskOpen {
		return api.WorkItemDispatchResult{}, api.ErrClosed
	}
	if sourceTask.PauseState != api.ProjectPauseActive || targetTask.PauseState != api.ProjectPauseActive {
		return api.WorkItemDispatchResult{}, workItemConflict("Queue dispatch is blocked while either project is paused")
	}
	if err = validateWorkItemAgent(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if err = refuseStewardWrite(tx, ctx, taskID, req.AgentID); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if req.AgentID != "" && req.TargetTaskID != taskID {
		return api.WorkItemDispatchResult{}, api.ErrInvalid
	}
	if targetTask.Orchestrator == "" {
		return api.WorkItemDispatchResult{}, workItemConflict("target project has no orchestrator")
	}
	targetAgent, err := currentQueueOrchestrator(tx, ctx, targetTask)
	if errors.Is(err, sql.ErrNoRows) {
		var currentRole string
		roleErr := tx.QueryRowContext(ctx, `SELECT role FROM agents WHERE task_id=? AND name=? COLLATE NOCASE AND status NOT IN ('closed','exited') ORDER BY created_at DESC LIMIT 1`, targetTask.ID, targetTask.Orchestrator).Scan(&currentRole)
		if roleErr == nil {
			return api.WorkItemDispatchResult{}, workItemConflict("target project orchestrator name belongs to role " + currentRole)
		}
		if roleErr != sql.ErrNoRows {
			return api.WorkItemDispatchResult{}, roleErr
		}
		return api.WorkItemDispatchResult{}, workItemConflict("target project orchestrator has no open agent")
	}
	if err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if item.Status == "done" || item.Status == "dismissed" {
		return api.WorkItemDispatchResult{}, workItemConflict("terminal work item is not enqueueable")
	}
	description := item.Description
	if len(description) > 6000 {
		description = description[:6000]
		for !utf8.ValidString(description) {
			description = description[:len(description)-1]
		}
		description += "…"
	}
	messageText := fmt.Sprintf("Work item %s revision %d from project %q (%s)\n%s: %s\nStatus: %s · Priority: %s\nDescription: %s\n\nQueued for deliberate review. This notice is not a bounded work order and does not start an agent.", item.ID, item.Revision, sourceTask.Name, sourceTask.ID, strings.ToUpper(item.Kind), item.Title, item.Status, item.Priority, description)
	messageSeq := int64(0)
	priorEntry, priorEntryErr := getQueueEntryByItem(tx, ctx, targetTask.ID, item.TaskID, item.ID)
	duplicateOffer := priorEntryErr == nil && !terminalQueueState(priorEntry.State) && priorEntry.OfferedItemRevision == item.Revision
	if priorEntryErr != nil && !errors.Is(priorEntryErr, api.ErrNotFound) {
		return api.WorkItemDispatchResult{}, priorEntryErr
	}
	if priorEntryErr == nil && (priorEntry.OrchestratorAgentID != targetAgent.ID || priorEntry.OrchestratorRunID != targetAgent.RunID) {
		return api.WorkItemDispatchResult{}, workItemConflict("Queue recipient changed; explicitly reconcile the pinned orchestrator before sending again")
	}
	if duplicateOffer {
		if err = tx.QueryRowContext(ctx, `SELECT message_seq FROM queue_dispatch_links WHERE entry_id=? ORDER BY event_seq DESC LIMIT 1`, priorEntry.ID).Scan(&messageSeq); err != nil {
			return api.WorkItemDispatchResult{}, err
		}
	} else {
		message, messageErr := s.insertMessage(ctx, tx, targetTask, api.PostMessageRequest{
			AgentID: req.AgentID,
			To:      targetAgent.ID,
			Text:    messageText,
			WorkItems: []api.MessageWorkItem{{
				ItemTaskID: item.TaskID, ItemID: item.ID, ItemRevision: item.Revision, Relationship: "primary",
			}},
		}, targetAgent, by, true, false)
		if messageErr != nil {
			return api.WorkItemDispatchResult{}, messageErr
		}
		messageSeq = message.Seq
	}
	now := s.now()
	dispatch := api.WorkItemDispatch{ID: api.NewID("wid"), ItemID: item.ID, Revision: item.Revision, TargetTaskID: targetTask.ID, TargetAgentID: targetAgent.ID, MessageSeq: messageSeq, CreatedAt: now}
	queueReceipt, messageSeq, err := s.enqueueWorkItemDispatch(ctx, tx, item, targetTask, targetAgent, dispatch, api.Sender{AgentID: req.AgentID, Node: by.Node, User: by.User})
	if err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if messageSeq != dispatch.MessageSeq {
		return api.WorkItemDispatchResult{}, errors.New("queue dispatch provenance message mismatch")
	}
	snapshot, _ := json.Marshal(item)
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_item_dispatches(id,item_id,item_revision,snapshot,target_task_id,target_agent_id,message_seq,agent_id,by_node,by_user,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		dispatch.ID, dispatch.ItemID, dispatch.Revision, string(snapshot), dispatch.TargetTaskID, dispatch.TargetAgentID, dispatch.MessageSeq, req.AgentID, by.Node, by.User, ts(now)); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO work_item_requests(task_id,operation,request_id,payload_hash,item_id,dispatch_id,created_at) VALUES(?,'dispatch',?,?,?,?,?)`, taskID, req.RequestID, payload, item.ID, dispatch.ID, ts(now)); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if _, err = s.insertEvent(ctx, tx, taskID, "work_item_dispatched", req.AgentID, item.Title, map[string]any{"itemId": item.ID, "revision": item.Revision, "dispatchId": dispatch.ID, "targetTaskId": targetTask.ID, "targetAgentId": targetAgent.ID, "messageSeq": dispatch.MessageSeq, "queueEntryId": queueReceipt.Entry.ID, "queueEventSeq": queueReceipt.Event.Seq}, by); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return api.WorkItemDispatchResult{}, err
	}
	s.notify(taskID)
	if targetTask.ID != taskID {
		s.notify(targetTask.ID)
	}
	item.LastDispatch = &dispatch
	return api.WorkItemDispatchResult{Item: item, Dispatch: dispatch, Queue: &queueReceipt}, nil
}

// WorkItemCursor marks a point in the work-item change log: the last
// work_item_changes seq and the last work_item_dispatches seq. Every item
// create or update writes a change row and every dispatch a dispatch row, in
// the write's own transaction and under writeMu, so both seqs grow in commit
// order. An estimate save writes neither: it changes only the budget, which a
// list row does not render.
type WorkItemCursor struct {
	Change, Dispatch int64
}

func (c WorkItemCursor) String() string {
	return strconv.FormatInt(c.Change, 10) + "." + strconv.FormatInt(c.Dispatch, 10)
}

// ParseWorkItemCursor reads the "CHANGE.DISPATCH" form String writes.
func ParseWorkItemCursor(value string) (WorkItemCursor, bool) {
	change, dispatch, ok := strings.Cut(value, ".")
	if !ok {
		return WorkItemCursor{}, false
	}
	c, err1 := strconv.ParseInt(change, 10, 64)
	d, err2 := strconv.ParseInt(dispatch, 10, 64)
	if err1 != nil || err2 != nil || c < 0 || d < 0 || strconv.FormatInt(c, 10) != change || strconv.FormatInt(d, 10) != dispatch {
		return WorkItemCursor{}, false
	}
	return WorkItemCursor{Change: c, Dispatch: d}, true
}

// CurrentWorkItemCursor returns the cursor of the newest committed change.
// A list read takes it before its rows, so a change committed during the read
// is at most sent again by the next changes read, never missed.
func (s *Store) CurrentWorkItemCursor(ctx context.Context) (WorkItemCursor, error) {
	var c WorkItemCursor
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COALESCE(MAX(seq),0) FROM work_item_changes),(SELECT COALESCE(MAX(seq),0) FROM work_item_dispatches)`).Scan(&c.Change, &c.Dispatch)
	return c, err
}

// WorkItemChanges answers a changes-since read. Reset means the caller must
// reload the whole list instead: its cursor is ahead of this hub, or, on a
// read without a limit, more items changed than one page holds. More, on a
// paged read only, means changes remain after Cursor: the caller asks again
// since it.
type WorkItemChanges struct {
	Items  []api.WorkItem
	Cursor WorkItemCursor
	Reset  bool
	More   bool
}

// ListWorkItemChanges returns the current state of every item of the given
// task and kind that was created, updated or dispatched after since, of any
// status, so a caller filtering by status also learns which rows left its
// filter. Items come in item seq order with their last dispatch and budget,
// as ListWorkItems loads them.
func (s *Store) ListWorkItemChanges(ctx context.Context, taskID, kind string, since WorkItemCursor) (WorkItemChanges, error) {
	if since.Change < 0 || since.Dispatch < 0 || (taskID != "" && !api.ValidID(taskID, "tsk")) || (kind != "" && !validWorkItemKind(kind)) {
		return WorkItemChanges{}, api.ErrInvalid
	}
	if taskID != "" {
		if _, err := s.GetTask(ctx, taskID); err != nil {
			return WorkItemChanges{}, err
		}
	}
	current, err := s.CurrentWorkItemCursor(ctx)
	if err != nil {
		return WorkItemChanges{}, err
	}
	if since.Change > current.Change || since.Dispatch > current.Dispatch {
		return WorkItemChanges{Items: []api.WorkItem{}, Cursor: current, Reset: true}, nil
	}
	query := `SELECT ` + workItemCols + ` FROM work_items WHERE id IN (SELECT item_id FROM work_item_changes WHERE seq>? AND seq<=? UNION SELECT item_id FROM work_item_dispatches WHERE seq>? AND seq<=?)`
	args := []any{since.Change, current.Change, since.Dispatch, current.Dispatch}
	if taskID != "" {
		query += ` AND task_id=?`
		args = append(args, taskID)
	}
	if kind != "" {
		query += ` AND kind=?`
		args = append(args, kind)
	}
	query += ` ORDER BY seq LIMIT ?`
	args = append(args, api.MaxLimit+1)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return WorkItemChanges{}, err
	}
	items := []api.WorkItem{}
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			rows.Close()
			return WorkItemChanges{}, err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return WorkItemChanges{}, err
	}
	rows.Close()
	if len(items) > api.MaxLimit {
		return WorkItemChanges{Items: []api.WorkItem{}, Cursor: current, Reset: true}, nil
	}
	for i := range items {
		if err = loadLastDispatch(s.db, ctx, &items[i]); err != nil {
			return WorkItemChanges{}, err
		}
		if items[i].Budget, err = loadTokenBudget(ctx, s.db, items[i].TaskID, items[i].ID); err != nil {
			return WorkItemChanges{}, err
		}
	}
	return WorkItemChanges{Items: items, Cursor: current}, nil
}

// ListWorkItemChangesPage is the paged changes-since read (bug
// wi_faa1b0c32280253c). It scans the change log, then the dispatch log, in
// seq order from since, and stops before the row that would add a distinct
// item past limit (clamped to api.MaxLimit; 0 means api.MaxLimit). Cursor is
// the point the scan reached and More says rows remain after it, so a caller
// that applies each page in order and asks again while More ends at the
// current state. Every page returns the current state of each item it names:
// an item changed again later can come on a later page too, and applying it
// twice is harmless. Only a cursor ahead of this hub resets. The hub prunes
// neither log, so any earlier cursor stays readable; the rows a page scans are
// the log rows between since and its cursor.
func (s *Store) ListWorkItemChangesPage(ctx context.Context, taskID, kind string, since WorkItemCursor, limit int) (WorkItemChanges, error) {
	if since.Change < 0 || since.Dispatch < 0 || (taskID != "" && !api.ValidID(taskID, "tsk")) || (kind != "" && !validWorkItemKind(kind)) {
		return WorkItemChanges{}, api.ErrInvalid
	}
	if limit <= 0 || limit > api.MaxLimit {
		limit = api.MaxLimit
	}
	if taskID != "" {
		if _, err := s.GetTask(ctx, taskID); err != nil {
			return WorkItemChanges{}, err
		}
	}
	// Rows above current may commit while this reads; every scan stops at
	// current, so they wait for the next read.
	current, err := s.CurrentWorkItemCursor(ctx)
	if err != nil {
		return WorkItemChanges{}, err
	}
	if since.Change > current.Change || since.Dispatch > current.Dispatch {
		return WorkItemChanges{Items: []api.WorkItem{}, Cursor: current, Reset: true}, nil
	}
	ids := map[string]bool{}
	order := []string{}
	// scan takes rows of one log after from, up to to, in seq order, and
	// returns the seq it reached: to, or the seq before the first row whose
	// item would not fit. The rows are closed before any other read, since
	// the store has one connection.
	scan := func(table string, from, to int64) (int64, error) {
		query := `SELECT l.seq,l.item_id FROM ` + table + ` l JOIN work_items w ON w.id=l.item_id WHERE l.seq>? AND l.seq<=?`
		args := []any{from, to}
		if taskID != "" {
			query += ` AND w.task_id=?`
			args = append(args, taskID)
		}
		if kind != "" {
			query += ` AND w.kind=?`
			args = append(args, kind)
		}
		rows, err := s.db.QueryContext(ctx, query+` ORDER BY l.seq`, args...)
		if err != nil {
			return 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var seq int64
			var id string
			if err := rows.Scan(&seq, &id); err != nil {
				return 0, err
			}
			if ids[id] {
				continue
			}
			if len(order) == limit {
				return seq - 1, nil
			}
			ids[id] = true
			order = append(order, id)
		}
		return to, rows.Err()
	}
	cursor := since
	if cursor.Change, err = scan("work_item_changes", since.Change, current.Change); err != nil {
		return WorkItemChanges{}, err
	}
	// The dispatch log is read only once the change log is exhausted, so the
	// cursor never passes a dispatch row it did not scan.
	if cursor.Change == current.Change {
		if cursor.Dispatch, err = scan("work_item_dispatches", since.Dispatch, current.Dispatch); err != nil {
			return WorkItemChanges{}, err
		}
	}
	items := []api.WorkItem{}
	if len(order) > 0 {
		args := make([]any, len(order))
		for i, id := range order {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT `+workItemCols+` FROM work_items WHERE id IN (?`+strings.Repeat(",?", len(order)-1)+`) ORDER BY seq`, args...)
		if err != nil {
			return WorkItemChanges{}, err
		}
		for rows.Next() {
			item, err := scanWorkItem(rows)
			if err != nil {
				rows.Close()
				return WorkItemChanges{}, err
			}
			items = append(items, item)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return WorkItemChanges{}, err
		}
		rows.Close()
	}
	for i := range items {
		if err = loadLastDispatch(s.db, ctx, &items[i]); err != nil {
			return WorkItemChanges{}, err
		}
		if items[i].Budget, err = loadTokenBudget(ctx, s.db, items[i].TaskID, items[i].ID); err != nil {
			return WorkItemChanges{}, err
		}
	}
	return WorkItemChanges{Items: items, Cursor: cursor, More: cursor != current}, nil
}
