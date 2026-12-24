package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/scs32/tailterm/hub/internal/api"
	"github.com/scs32/tailterm/hub/internal/store"
)

func historyPage(r *http.Request) (int64, int, bool) {
	after, limit := int64(0), api.DefaultWorkItemHistoryPage
	if raw := r.URL.Query().Get("after"); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		after = n
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > api.MaxWorkItemHistoryPage {
			return 0, 0, false
		}
		limit = n
	}
	return after, limit, true
}

func fitsHistoryBody(v any) bool {
	b, err := json.Marshal(v)
	return err == nil && len(b)+1 <= api.MaxWorkItemHistoryBytes
}

func boundRevisionList(list api.WorkItemRevisionList, limit int) (api.WorkItemRevisionList, bool) {
	hasMore := len(list.Revisions) > limit
	if hasMore {
		list.Revisions = list.Revisions[:limit]
	}
	for {
		list.NextAfter = 0
		if hasMore && len(list.Revisions) > 0 {
			list.NextAfter = list.Revisions[len(list.Revisions)-1].Revision
		}
		if fitsHistoryBody(list) {
			return list, !hasMore || len(list.Revisions) > 0
		}
		if len(list.Revisions) == 0 {
			return list, false
		}
		hasMore = true
		list.Revisions = list.Revisions[:len(list.Revisions)-1]
	}
}

func boundGapList(list api.HistoryGapList, limit int) (api.HistoryGapList, bool) {
	hasMore := len(list.Gaps) > limit
	if hasMore {
		list.Gaps = list.Gaps[:limit]
	}
	for {
		list.NextAfter = 0
		if hasMore && len(list.Gaps) > 0 {
			list.NextAfter = list.Gaps[len(list.Gaps)-1].Seq
		}
		if fitsHistoryBody(list) {
			return list, !hasMore || len(list.Gaps) > 0
		}
		if len(list.Gaps) == 0 {
			return list, false
		}
		hasMore = true
		list.Gaps = list.Gaps[:len(list.Gaps)-1]
	}
}

func boundMessageList(list api.WorkItemMessageList, limit int) (api.WorkItemMessageList, bool) {
	hasMore := len(list.Links) > limit
	if hasMore {
		list.Links = list.Links[:limit]
	}
	for {
		list.NextAfter = 0
		if hasMore && len(list.Links) > 0 {
			list.NextAfter = list.Links[len(list.Links)-1].Message.Seq
		}
		if fitsHistoryBody(list) {
			return list, !hasMore || len(list.Links) > 0
		}
		if len(list.Links) == 0 {
			return list, false
		}
		hasMore = true
		list.Links = list.Links[:len(list.Links)-1]
	}
}

func workItemID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("wid")
	if !api.ValidID(id, "wi") {
		writeError(w, http.StatusNotFound, "not found")
		return "", false
	}
	return id, true
}

func workItemFilters(r *http.Request) (string, string, int64, int) {
	return r.URL.Query().Get("kind"), r.URL.Query().Get("status"), queryInt(r, "after", 0), int(queryInt(r, "limit", 50))
}

func (s *Server) listAllWorkItems(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task := r.URL.Query().Get("taskId")
	if task != "" && !api.ValidID(task, "tsk") {
		writeError(w, http.StatusBadRequest, "invalid task id")
		return
	}
	s.writeWorkItemList(w, r, task)
}

// workItemListPage is a list page with the change cursor taken before its
// rows. A caller keeps the cursor and later asks for changes since it.
type workItemListPage struct {
	api.WorkItemList
	Cursor  string `json:"cursor"`
	Changes bool   `json:"changes,omitempty"`
	Reset   bool   `json:"reset,omitempty"`
	More    bool   `json:"more,omitempty"`
}

// writeWorkItemList answers both list routes. A page read carries the cursor.
// since=CURSOR returns every item of the task and kind changed after it, of
// any status, so a caller learns which rows left its status filter; reset asks
// it to reload the whole list instead. With limit=N as well (bug
// wi_faa1b0c32280253c) the answer is one page of at most N changed items and
// more says to ask again since its cursor; only a cursor ahead of the hub
// resets. Without limit the answer is unchanged: every changed item, or a
// reset past one page.
func (s *Server) writeWorkItemList(w http.ResponseWriter, r *http.Request, task string) {
	kind, status, after, limit := workItemFilters(r)
	q := r.URL.Query()
	if q.Has("since") {
		since, ok := store.ParseWorkItemCursor(q.Get("since"))
		if !ok || q.Has("after") || status != "" {
			writeError(w, http.StatusBadRequest, "since needs a cursor from a list page and no after or status")
			return
		}
		var changes store.WorkItemChanges
		var err error
		if paged := queryInt(r, "limit", 0); paged > 0 {
			changes, err = s.store.ListWorkItemChangesPage(r.Context(), task, kind, since, int(min(paged, api.MaxLimit)))
		} else {
			changes, err = s.store.ListWorkItemChanges(r.Context(), task, kind, since)
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, workItemListPage{WorkItemList: api.WorkItemList{Items: changes.Items}, Cursor: changes.Cursor.String(), Changes: !changes.Reset, Reset: changes.Reset, More: changes.More})
		return
	}
	cursor, err := s.store.CurrentWorkItemCursor(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	items, err := s.store.ListWorkItems(r.Context(), task, kind, status, after, limit)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, workItemListPage{WorkItemList: items, Cursor: cursor.String()})
}

func (s *Server) listTaskWorkItems(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	s.writeWorkItemList(w, r, task)
}

func (s *Server) createWorkItem(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.writer(w, r)
	if !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	var req api.CreateWorkItemRequest
	if !decode(w, r, &req) {
		return
	}
	if caller.Node == api.BridgeNode && req.AgentID != "" {
		writeError(w, http.StatusBadRequest, "the bridge files work items only for the owner, never as an agent")
		return
	}
	item, err := s.store.CreateWorkItem(r.Context(), task, req, caller)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

func (s *Server) getWorkItem(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	itemID, ok := workItemID(w, r)
	if !ok {
		return
	}
	item, err := s.store.GetWorkItem(r.Context(), task, itemID)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) updateWorkItem(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.writer(w, r)
	if !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	itemID, ok := workItemID(w, r)
	if !ok {
		return
	}
	var req api.UpdateWorkItemRequest
	if !decode(w, r, &req) {
		return
	}
	item, err := s.store.UpdateWorkItem(r.Context(), task, itemID, req, caller)
	if err != nil {
		s.failHandlerWrite(w, r, err, task, itemID, req.AgentID, "", "update", "")
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) dispatchWorkItem(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.writer(w, r)
	if !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	itemID, ok := workItemID(w, r)
	if !ok {
		return
	}
	var req api.DispatchWorkItemRequest
	if !decode(w, r, &req) {
		return
	}
	result, err := s.store.DispatchWorkItem(r.Context(), task, itemID, req, caller)
	if err != nil {
		s.failHandlerWrite(w, r, err, task, itemID, req.AgentID, "", "dispatch", req.RequestID)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) listWorkItemRevisions(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	item, ok := workItemID(w, r)
	if !ok {
		return
	}
	after, limit, ok := historyPage(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid history cursor or limit")
		return
	}
	list, err := s.store.ListWorkItemRevisions(r.Context(), task, item, after, limit+1)
	if err != nil {
		fail(w, err)
		return
	}
	list, ok = boundRevisionList(list, limit)
	if !ok {
		writeError(w, http.StatusInternalServerError, "history page exceeds response limit")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) getWorkItemRevision(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	item, ok := workItemID(w, r)
	if !ok {
		return
	}
	revision, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil || revision < 1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	result, err := s.store.GetWorkItemRevision(r.Context(), task, item, revision)
	if err != nil {
		var gap *store.WorkItemHistoryGapError
		if errors.As(err, &gap) {
			writeJSON(w, http.StatusConflict, api.WorkItemHistoryGapResponse{Error: gap.Error(), Gap: gap.Gap})
			return
		}
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) listWorkItemHistoryGaps(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	item, ok := workItemID(w, r)
	if !ok {
		return
	}
	after, limit, ok := historyPage(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid history cursor or limit")
		return
	}
	list, err := s.store.ListWorkItemHistoryGaps(r.Context(), task, item, after, limit+1)
	if err != nil {
		fail(w, err)
		return
	}
	list, ok = boundGapList(list, limit)
	if !ok {
		writeError(w, http.StatusInternalServerError, "history page exceeds response limit")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) listWorkItemMessages(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.caller(w, r); !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	item, ok := workItemID(w, r)
	if !ok {
		return
	}
	after, limit, ok := historyPage(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid history cursor or limit")
		return
	}
	revision := int64(0)
	if raw := r.URL.Query().Get("revision"); raw != "" {
		var err error
		revision, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || revision < 1 {
			writeError(w, http.StatusBadRequest, "invalid revision")
			return
		}
	}
	list, err := s.store.ListWorkItemMessages(r.Context(), task, item, revision, after, limit+1)
	if err != nil {
		fail(w, err)
		return
	}
	list, ok = boundMessageList(list, limit)
	if !ok {
		writeError(w, http.StatusInternalServerError, "history page exceeds response limit")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) createWorkItemUpdate(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.writer(w, r)
	if !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	item, ok := workItemID(w, r)
	if !ok {
		return
	}
	var req api.CreateWorkItemUpdate
	if !decode(w, r, &req) {
		return
	}
	result, replay, err := s.store.CreateWorkItemUpdate(r.Context(), task, item, req, caller)
	if err != nil {
		s.failHandlerWrite(w, r, err, task, item, req.AgentID, req.RunID, "updates", req.RequestID)
		return
	}
	status := http.StatusCreated
	if replay {
		status = http.StatusOK
	}
	writeJSON(w, status, result)
}

func (s *Server) getWorkItemUpdateReceipt(w http.ResponseWriter, r *http.Request) {
	caller, ok := s.writer(w, r)
	if !ok {
		return
	}
	task, ok := taskID(w, r)
	if !ok {
		return
	}
	item, ok := workItemID(w, r)
	if !ok {
		return
	}
	result, err := s.store.GetWorkItemUpdateReceipt(r.Context(), task, item, r.PathValue("requestID"), r.URL.Query().Get("agentId"), caller)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// statusRecorder keeps the status fail wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

// failHandlerWrite answers a refused work-item write, then records the
// refusal when a database handler made it (docs/handler-ab.md). Only 400,
// 404 and 409 are recorded, with a fixed code and no request text.
func (s *Server) failHandlerWrite(w http.ResponseWriter, r *http.Request, err error, task, item, agentID, runID, route, requestID string) {
	rec := &statusRecorder{ResponseWriter: w}
	fail(rec, err)
	if agentID == "" {
		return
	}
	if recordErr := s.store.RecordHandlerWriteRefusal(r.Context(), task, item, agentID, runID, route, requestID, rec.status, err); recordErr != nil {
		s.logf("record handler write refusal: %v", recordErr)
	}
}
