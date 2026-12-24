package server

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/scs32/tailterm/hub/internal/api"
)

// A since read with limit pages a backlog past one page with more; without
// limit it keeps today's reset (bug wi_faa1b0c32280253c).
func TestWorkItemsSinceWithLimitPagesTheBacklog(t *testing.T) {
	c := newClient(t)
	task := c.task("since-paging")
	var start workItemPage
	if code := c.do("GET", "/v1/work-items?taskId="+task.ID+"&kind=bug", nil, &start); code != 200 {
		t.Fatalf("first page = %d", code)
	}
	ctx := context.Background()
	for i := range api.MaxLimit + 50 {
		if _, err := c.st.CreateWorkItem(ctx, task.ID, api.CreateWorkItemRequest{Kind: "bug", Title: fmt.Sprintf("Bug %d", i), RequestID: fmt.Sprintf("paging-%d", i)}, c.who); err != nil {
			t.Fatal(err)
		}
	}
	current, err := c.st.CurrentWorkItemCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type pagedChanges struct {
		workItemPage
		More bool `json:"more"`
	}
	for _, base := range []string{"/v1/work-items?taskId=" + task.ID + "&kind=bug&since=", "/v1/tasks/" + task.ID + "/work-items?kind=bug&since="} {
		// Without limit: a reset, and no more field at all.
		var raw json.RawMessage
		if code := c.do("GET", base+start.Cursor, nil, &raw); code != 200 || !strings.Contains(string(raw), `"reset":true`) || strings.Contains(string(raw), `"more"`) || strings.Contains(string(raw), `"changes"`) {
			t.Fatalf("%s legacy = %d %s", base, code, raw)
		}
		// With limit: pages of at most the limit, clamped to one page.
		seen := map[string]bool{}
		sizes := []int{}
		cursor := start.Cursor
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatalf("%s paging did not end", base)
			}
			var page pagedChanges
			if code := c.do("GET", base+cursor+"&limit=1000", nil, &page); code != 200 || !page.Changes || page.Reset || page.Next != 0 {
				t.Fatalf("%s page %d = %d %+v", base, pages, code, page.workItemPage)
			}
			for _, item := range page.Items {
				seen[item.ID] = true
			}
			sizes = append(sizes, len(page.Items))
			if page.More && page.Cursor == cursor {
				t.Fatalf("%s page %d did not advance", base, pages)
			}
			cursor = page.Cursor
			if !page.More {
				break
			}
		}
		if len(sizes) != 2 || sizes[0] != api.MaxLimit || sizes[1] != 50 || len(seen) != api.MaxLimit+50 || cursor != current.String() {
			t.Fatalf("%s sizes %v, seen %d, cursor %s, current %s", base, sizes, len(seen), cursor, current)
		}
		var small pagedChanges
		if code := c.do("GET", base+start.Cursor+"&limit=3", nil, &small); code != 200 || len(small.Items) != 3 || !small.More {
			t.Fatalf("%s limit 3 = %d %d more=%v", base, code, len(small.Items), small.More)
		}
		// The last page omits more; an ahead cursor still resets.
		var last json.RawMessage
		if code := c.do("GET", base+cursor+"&limit=5", nil, &last); code != 200 || strings.Contains(string(last), `"more"`) || !strings.Contains(string(last), `"changes":true`) {
			t.Fatalf("%s final page = %d %s", base, code, last)
		}
		var ahead pagedChanges
		if code := c.do("GET", base+"999999.0&limit=5", nil, &ahead); code != 200 || !ahead.Reset || ahead.Changes || ahead.More || len(ahead.Items) != 0 {
			t.Fatalf("%s ahead = %d %+v", base, code, ahead)
		}
		// limit=0 is the unpaged read.
		var zero workItemPage
		if code := c.do("GET", base+start.Cursor+"&limit=0", nil, &zero); code != 200 || !zero.Reset {
			t.Fatalf("%s limit 0 = %d %+v", base, code, zero)
		}
	}
}
