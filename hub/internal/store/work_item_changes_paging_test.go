package store

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/scs32/tailterm/hub/internal/api"
)

// Paged changes-since reads (bug wi_faa1b0c32280253c): a backlog past one page
// is read in pages that end at the current state, never a reset.

// readChangePages applies paged reads from since until More is false, as a
// client does, and returns the items by id, the page sizes and the final
// cursor. between runs after each page but the last, to write while paging.
func readChangePages(t *testing.T, s *Store, task, kind string, since WorkItemCursor, limit int, between func(page int)) (map[string]api.WorkItem, []int, WorkItemCursor) {
	t.Helper()
	ctx := t.Context()
	state := map[string]api.WorkItem{}
	sizes := []int{}
	cursor := since
	for page := 0; ; page++ {
		if page > 50 {
			t.Fatal("paged read did not end")
		}
		changes, err := s.ListWorkItemChangesPage(ctx, task, kind, cursor, limit)
		if err != nil || changes.Reset {
			t.Fatalf("page %d: reset=%v %v", page, changes.Reset, err)
		}
		if changes.More && changes.Cursor == cursor {
			t.Fatalf("page %d did not advance from %+v", page, cursor)
		}
		if changes.Cursor.Change < cursor.Change || changes.Cursor.Dispatch < cursor.Dispatch {
			t.Fatalf("page %d moved back: %+v after %+v", page, changes.Cursor, cursor)
		}
		for _, item := range changes.Items {
			state[item.ID] = item
		}
		sizes = append(sizes, len(changes.Items))
		cursor = changes.Cursor
		if !changes.More {
			return state, sizes, cursor
		}
		if between != nil {
			between(page)
		}
	}
}

func TestListWorkItemChangesPageReadsABacklogInPages(t *testing.T) {
	s, ctx, by := workItemStore(t)
	project, _ := workItemProject(t, s, ctx, by, "Source", "lead")
	other, _ := workItemProject(t, s, ctx, by, "Other", "otherlead")
	start, err := s.CurrentWorkItemCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	bugs := []api.WorkItem{}
	for i := range 450 {
		bugs = append(bugs, createWorkItem(t, s, ctx, by, project, fmt.Sprintf("page-%d", i)))
		// Rows of another project and kind sit between them in the log.
		if i%50 == 0 {
			createWorkItem(t, s, ctx, by, other, fmt.Sprintf("other-%d", i))
			if _, err := s.CreateWorkItem(ctx, project.ID, api.CreateWorkItemRequest{Kind: "feature", Title: "A feature", Description: "Feature.", RequestID: fmt.Sprintf("feature-%d", i)}, by); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A read without a limit keeps today's answer: a reset past one page.
	legacy, err := s.ListWorkItemChanges(ctx, project.ID, "bug", start)
	if err != nil || !legacy.Reset || legacy.More || len(legacy.Items) != 0 {
		t.Fatalf("legacy read: reset=%v more=%v len=%d %v", legacy.Reset, legacy.More, len(legacy.Items), err)
	}
	// Writes between pages: an item of an earlier page changes again, and a
	// new item is created. Both reach a later page.
	renamed := "Renamed while paging"
	var created api.WorkItem
	state, sizes, cursor := readChangePages(t, s, project.ID, "bug", start, 0, func(page int) {
		if page != 0 {
			return
		}
		item, err := s.GetWorkItem(ctx, project.ID, bugs[3].ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpdateWorkItem(ctx, project.ID, item.ID, api.UpdateWorkItemRequest{Revision: item.Revision, Title: &renamed}, by); err != nil {
			t.Fatal(err)
		}
		created = createWorkItem(t, s, ctx, by, project, "page-late")
	})
	if !reflect.DeepEqual(sizes, []int{200, 200, 52}) {
		t.Fatalf("page sizes %v, want [200 200 52]", sizes)
	}
	current, _ := s.CurrentWorkItemCursor(ctx)
	if cursor != current {
		t.Fatalf("final cursor %+v, current %+v", cursor, current)
	}
	// The pages applied in order equal the list read now.
	listed := map[string]api.WorkItem{}
	for after := int64(0); ; {
		page, err := s.ListWorkItems(ctx, project.ID, "bug", "", after, api.MaxLimit)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 {
			break
		}
		for _, item := range page.Items {
			listed[item.ID] = item
		}
		after = page.Items[len(page.Items)-1].Seq
	}
	if len(state) != len(listed) || len(state) != 451 {
		t.Fatalf("paged %d items, listed %d, want 451", len(state), len(listed))
	}
	for id, item := range listed {
		got, ok := state[id]
		if !ok || got.Revision != item.Revision || got.Title != item.Title || got.Status != item.Status {
			t.Fatalf("item %s: paged %+v, listed %+v", id, got, item)
		}
	}
	if state[bugs[3].ID].Title != renamed || state[created.ID].ID == "" {
		t.Fatalf("writes between pages missing: %q %+v", state[bugs[3].ID].Title, state[created.ID])
	}
	// Nothing after the final cursor.
	again, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", cursor, 0)
	if err != nil || again.More || again.Reset || len(again.Items) != 0 || again.Cursor != current {
		t.Fatalf("after the final cursor: %+v %v", again, err)
	}
}

// One item changed many times counts once toward a page.
func TestListWorkItemChangesPageCountsDistinctItems(t *testing.T) {
	s, ctx, by := workItemStore(t)
	project, _ := workItemProject(t, s, ctx, by, "Source", "lead")
	item := createWorkItem(t, s, ctx, by, project, "busy")
	quiet := createWorkItem(t, s, ctx, by, project, "quiet")
	start, _ := s.CurrentWorkItemCursor(ctx)
	for i := range api.MaxLimit + 50 {
		title := fmt.Sprintf("Title %d", i)
		updated, err := s.UpdateWorkItem(ctx, project.ID, item.ID, api.UpdateWorkItemRequest{Revision: item.Revision, Title: &title}, by)
		if err != nil {
			t.Fatal(err)
		}
		item = updated
	}
	page, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", start, 0)
	current, _ := s.CurrentWorkItemCursor(ctx)
	if err != nil || page.More || page.Reset || !reflect.DeepEqual(changeIDs(t, page), []string{item.ID}) || page.Cursor != current || page.Items[0].Revision != item.Revision {
		t.Fatalf("one busy item: %+v %v (quiet %s)", page, err, quiet.ID)
	}
}

// The dispatch log is read after the change log, against the same room; an
// item already on the page does not count again, and the cursor never passes
// a dispatch row it did not take.
func TestListWorkItemChangesPageReadsTheDispatchTail(t *testing.T) {
	s, ctx, by := workItemStore(t)
	project, _ := workItemProject(t, s, ctx, by, "Source", "lead")
	target, _ := workItemProject(t, s, ctx, by, "Target", "targetlead")
	a := createWorkItem(t, s, ctx, by, project, "tail-a")
	b := createWorkItem(t, s, ctx, by, project, "tail-b")
	c := createWorkItem(t, s, ctx, by, project, "tail-c")
	start, _ := s.CurrentWorkItemCursor(ctx)
	high := "high"
	updated, err := s.UpdateWorkItem(ctx, project.ID, a.ID, api.UpdateWorkItemRequest{Revision: a.Revision, Priority: &high}, by)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []api.WorkItem{updated, b, c} {
		if _, err := s.DispatchWorkItem(ctx, project.ID, item.ID, api.DispatchWorkItemRequest{Revision: item.Revision, TargetTaskID: target.ID, RequestID: "tail-dispatch-" + item.ID}, by); err != nil {
			t.Fatal(err)
		}
	}
	current, _ := s.CurrentWorkItemCursor(ctx)
	first, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", start, 2)
	if err != nil || !first.More || first.Reset || !reflect.DeepEqual(changeIDs(t, first), []string{a.ID, b.ID}) {
		t.Fatalf("first page: %v more=%v %v", changeIDs(t, first), first.More, err)
	}
	if first.Cursor.Change != current.Change || first.Cursor.Dispatch != start.Dispatch+2 {
		t.Fatalf("first cursor %+v, start %+v, current %+v", first.Cursor, start, current)
	}
	if first.Items[0].Priority != "high" || first.Items[0].LastDispatch == nil || first.Items[1].LastDispatch == nil {
		t.Fatalf("first page rows not current: %+v", first.Items)
	}
	second, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", first.Cursor, 2)
	if err != nil || second.More || !reflect.DeepEqual(changeIDs(t, second), []string{c.ID}) || second.Cursor != current {
		t.Fatalf("second page: %v more=%v cursor=%+v %v", changeIDs(t, second), second.More, second.Cursor, err)
	}
	// A full change page leaves the dispatch log for the next page.
	one, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", start, 1)
	if err != nil || !one.More || !reflect.DeepEqual(changeIDs(t, one), []string{a.ID}) || one.Cursor.Change != current.Change || one.Cursor.Dispatch != start.Dispatch+1 {
		t.Fatalf("page of one: %v more=%v cursor=%+v %v", changeIDs(t, one), one.More, one.Cursor, err)
	}
	state, _, cursor := readChangePages(t, s, project.ID, "bug", start, 1, nil)
	if len(state) != 3 || cursor != current {
		t.Fatalf("pages of one: %d items, cursor %+v, current %+v", len(state), cursor, current)
	}
}

// An ahead cursor still resets; a limit past one page is clamped; bad input is
// refused as on the unpaged read.
func TestListWorkItemChangesPageResetsAndRefuses(t *testing.T) {
	s, ctx, by := workItemStore(t)
	project, _ := workItemProject(t, s, ctx, by, "Source", "lead")
	start, _ := s.CurrentWorkItemCursor(ctx)
	for i := range api.MaxLimit + 1 {
		createWorkItem(t, s, ctx, by, project, fmt.Sprintf("clamp-%d", i))
	}
	current, _ := s.CurrentWorkItemCursor(ctx)
	for _, ahead := range []WorkItemCursor{{Change: current.Change + 1}, {Change: current.Change, Dispatch: 1}} {
		reset, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", ahead, 10)
		if err != nil || !reset.Reset || reset.More || len(reset.Items) != 0 || reset.Cursor != current {
			t.Fatalf("ahead %+v: %+v %v", ahead, reset, err)
		}
	}
	clamped, err := s.ListWorkItemChangesPage(ctx, project.ID, "bug", start, 5000)
	if err != nil || clamped.Reset || !clamped.More || len(clamped.Items) != api.MaxLimit {
		t.Fatalf("clamped page: more=%v len=%d %v", clamped.More, len(clamped.Items), err)
	}
	if _, err := s.ListWorkItemChangesPage(ctx, project.ID, "story", start, 10); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("bad kind: %v", err)
	}
	if _, err := s.ListWorkItemChangesPage(ctx, "nope", "", start, 10); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("bad task: %v", err)
	}
	if _, err := s.ListWorkItemChangesPage(ctx, "", "", WorkItemCursor{Dispatch: -1}, 10); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("negative cursor: %v", err)
	}
	if _, err := s.ListWorkItemChangesPage(ctx, api.NewID("tsk"), "", start, 10); !errors.Is(err, api.ErrNotFound) {
		t.Fatalf("missing task: %v", err)
	}
}
