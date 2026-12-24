package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scs32/tailterm/hub/internal/api"
	"github.com/scs32/tailterm/hub/internal/server"
	"github.com/scs32/tailterm/hub/internal/store"
	"github.com/scs32/tailterm/hub/internal/teamplan"
)

type teamFixture struct {
	st                   *store.Store
	dbPath               string
	e                    env
	c                    *api.Client
	task                 api.Task
	item                 api.WorkItem
	order                int64
	handler              api.Agent
	dropFirstMemberReply *atomic.Bool
}

func newTeamFixture(t *testing.T, withHandler bool) teamFixture {
	t.Helper()
	return newTeamFixtureKind(t, withHandler, "feature")
}

// newTeamFixtureKind files the fixture item as a bug or a feature; the shared
// launch plan picks the Planned roster by that kind (wi_ade4aa60c5d9b55e).
func newTeamFixtureKind(t *testing.T, withHandler bool, kind string) teamFixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TAILTERM_RELAY_STATE", t.TempDir())
	t.Setenv("TT_TMUX_SOCKET", "tt-team-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
	dbPath := filepath.Join(t.TempDir(), "hub.sqlite")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	by := api.Caller{Node: "team-fixture", User: "owner"}
	f := teamFixture{dropFirstMemberReply: &atomic.Bool{}, dbPath: dbPath}
	f.st = st
	handler := server.New(st, func(*http.Request) (api.Caller, error) { return by, nil })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/agents") && f.dropFirstMemberReply.CompareAndSwap(true, false) {
			handler.ServeHTTP(httptest.NewRecorder(), r)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := api.NewClient(srv.URL, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	task, err := c.CreateTask(ctx, api.CreateTaskRequest{Name: "isolated team launch"})
	if err != nil {
		t.Fatal(err)
	}
	f.e, f.c, f.task = env{hub: srv.URL, task: task.ID}, c, task
	if withHandler {
		f.handler, err = c.AddAgent(ctx, task.ID, api.AddAgentRequest{AgentID: api.NewID("agt"), Name: "db-handler", Role: api.AgentRoleDatabaseHandler, Host: "fixture", Session: "fixture-handler", Runtime: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.PostEvent(ctx, task.ID, api.PostEventRequest{AgentID: f.handler.ID, RunID: f.handler.RunID, Kind: api.EventRunning})
		if err != nil {
			t.Fatal(err)
		}
	}
	f.item, err = c.CreateWorkItem(ctx, task.ID, api.CreateWorkItemRequest{Kind: kind, Title: "fixture " + kind, RequestID: "team-item"})
	if err != nil {
		t.Fatal(err)
	}
	message, err := c.PostMessage(ctx, task.ID, api.PostMessageRequest{Text: "bounded fixture order", RequestID: "team-order", WorkItems: []api.MessageWorkItem{{ItemTaskID: task.ID, ItemID: f.item.ID, ItemRevision: f.item.Revision, Relationship: "primary"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.order = message.Seq
	if withHandler {
		if _, err := c.ConfirmWorkOrderScope(ctx, task.ID, f.item.ID, api.ConfirmWorkOrderScopeRequest{RequestID: "team-scope", AgentID: f.handler.ID, RunID: f.handler.RunID, ExpectedRevision: f.item.Revision, ScopeRevision: f.item.ScopeRevision, OrderMessageSeq: f.order, Complete: true}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f teamFixture) args(extra ...string) []string {
	a := []string{"launch", "--item", f.item.ID, "--order", fmt.Sprint(f.order)}
	return append(a, extra...)
}

func (f teamFixture) confirmOrder(t *testing.T, item api.WorkItem, order int64) {
	t.Helper()
	_, err := f.c.ConfirmWorkOrderScope(context.Background(), f.task.ID, item.ID, api.ConfirmWorkOrderScopeRequest{RequestID: "fixture-scope-" + item.ID, AgentID: f.handler.ID, RunID: f.handler.RunID, ExpectedRevision: item.Revision, ScopeRevision: item.ScopeRevision, OrderMessageSeq: order, Complete: true})
	if err != nil {
		t.Fatal(err)
	}
}

func (f *teamFixture) restartHub(t *testing.T) {
	t.Helper()
	if err := f.st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(f.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reopened.Close() })
	f.st = reopened
	srv := httptest.NewServer(server.New(reopened, func(*http.Request) (api.Caller, error) { return api.Caller{Node: "team-fixture", User: "owner"}, nil }))
	t.Cleanup(srv.Close)
	f.c, err = api.NewClient(srv.URL, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	f.e.hub = srv.URL
}

func TestTeamLaunchDryRunPrintsFullPlanAndChangesNothing(t *testing.T) {
	f := newTeamFixture(t, true)
	before, err := f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := captureCLIOutput(t, func() error { return cmdTeam(f.e, f.args("--dry-run")) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Planned delivery (feature: plan review) for ", "lead-", "planner-", "builder-", "reviewer-", "claude-opus-5-6", "reasoning=high", "promptBytes=",
		"plan-reviewer-" + f.item.ID[len(f.item.ID)-8:] + " runtime=claude model=claude-opus-5-6 reasoning=high "} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry plan lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "database-") {
		t.Fatal("template database seat was launched")
	}
	after, err := f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Task.Orchestrator != before.Task.Orchestrator || len(after.Agents) != len(before.Agents) || after.LatestSeq != before.LatestSeq {
		t.Fatalf("dry run changed hub: before=%+v after=%+v", before.Task, after.Task)
	}
	path, err := teamJournalPath(f.e.hub, f.task.ID, f.item.ID, f.order)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote journal: %v", err)
	}
}

func TestTeamLaunchBinaryDryRunDoesNotBindAgentThread(t *testing.T) {
	f := newTeamFixture(t, true)
	bin := filepath.Join(t.TempDir(), "tt")
	build := exec.Command("go", "build", "-o", bin, "./cmd/tt")
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, output)
	}
	before, err := f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "team", "launch", "--item", f.item.ID, "--order", fmt.Sprint(f.order), "--dry-run")
	cmd.Env = append(os.Environ(), "TAILTERM_HUB="+f.e.hub, "TAILTERM_TASK="+f.task.ID,
		"TAILTERM_AGENT="+f.handler.ID, "TAILTERM_RUN="+f.handler.RunID,
		"TAILTERM_AGENT_NAME="+f.handler.Name, "HOME="+os.Getenv("HOME"))
	if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "promptBytes=") {
		t.Fatalf("binary dry run: %v %s", err, output)
	}
	after, err := f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.LatestSeq != after.LatestSeq || before.Task.Orchestrator != after.Task.Orchestrator || len(before.Agents) != len(after.Agents) || before.Agents[0].ReadUpTo != after.Agents[0].ReadUpTo {
		t.Fatal("binary dry run changed hub state")
	}
}

func TestTeamLaunchRefusesMissingInputsHandlerAndOtherLead(t *testing.T) {
	f := newTeamFixture(t, false)
	if err := cmdTeam(f.e, []string{"launch", "--item", f.item.ID}); err == nil || !strings.Contains(err.Error(), "--order") {
		t.Fatal(err)
	}
	if err := cmdTeam(f.e, f.args("--dry-run")); err == nil || !strings.Contains(err.Error(), "Set up database handler") {
		t.Fatal(err)
	}
	g := newTeamFixture(t, true)
	if err := cmdTeam(g.e, []string{"launch", "--item", "wi_0000000000000000", "--order", fmt.Sprint(g.order), "--dry-run"}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatal(err)
	}
	if err := cmdTeam(g.e, []string{"launch", "--item", g.item.ID, "--order", "999999", "--dry-run"}); err == nil || !strings.Contains(err.Error(), "work-order") {
		t.Fatal(err)
	}
	_, err := g.c.AddAgent(context.Background(), g.task.ID, api.AddAgentRequest{Name: "other-lead", Host: "fixture", Session: "other-lead", Runtime: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	// A live unbound lead is an existing other-item orchestrator.
	if err := setFixtureOrchestrator(g.c, g.task.ID, "other-lead"); err != nil {
		t.Fatal(err)
	}
	if err := cmdTeam(g.e, g.args("--dry-run")); err == nil || !strings.Contains(err.Error(), "live orchestrator") {
		t.Fatal(err)
	}
}

func setFixtureOrchestrator(c *api.Client, task, name string) error {
	// Use the existing shared client adapter for fixture task updates.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var updated api.Task
	return teamplan.Run(ctx, map[string]any{"action": "set-orchestrator", "hub": c.Base, "task": task, "orchestrator": name}, &updated)
}

func TestTeamLaunchBugDryRunIsPlanOnly(t *testing.T) {
	f := newTeamFixtureKind(t, true, "bug")
	out, err := captureCLIOutput(t, func() error { return cmdTeam(f.e, f.args("--dry-run")) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Planned delivery (bug: plan only) for ") || strings.Contains(out, "plan-reviewer-") {
		t.Fatalf("bug dry plan shape: %s", out)
	}
	for _, role := range []string{"lead-", "planner-", "builder-", "verifier-", "reviewer-"} {
		if !strings.Contains(out, "\n"+role) {
			t.Fatalf("bug dry plan lacks %q: %s", role, out)
		}
	}
}

// launchTeamOnPrivateTmux launches the fixture team with stub runtimes and
// checks the members bound to the item, the reused handler and admission order.
func launchTeamOnPrivateTmux(t *testing.T, f teamFixture, members int) []api.Agent {
	t.Helper()
	t.Cleanup(func() { _, _ = startupTmux(context.Background(), "kill-server") })
	bin := t.TempDir()
	for _, runtime := range []string{"codex", "claude"} {
		if err := os.WriteFile(filepath.Join(bin, runtime), []byte("#!/bin/sh\nexec sleep 300\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := captureCLIOutput(t, func() error { return cmdTeam(f.e, f.args()) })
	if err != nil {
		t.Fatal(err)
	}
	detail, err := f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Agents) != members+1 || detail.Task.Orchestrator != "lead-"+f.item.ID[len(f.item.ID)-8:] {
		t.Fatalf("launch state: %d agents %+v %s", len(detail.Agents), detail.Task, out)
	}
	for _, a := range detail.Agents {
		if a.Role == api.AgentRoleDatabaseHandler {
			if a.ID != f.handler.ID {
				t.Fatal("handler replaced")
			}
			continue
		}
		if a.WorkItem == nil || a.WorkItem.ItemID != f.item.ID || a.RunID == "" || !strings.Contains(out, "agent="+a.ID+" run="+a.RunID) {
			t.Fatalf("member mismatch: %+v output=%s", a, out)
		}
	}
	events, err := f.c.Events(context.Background(), f.task.ID, 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	updated, added := int64(0), int64(0)
	for _, event := range events.Events {
		if event.Kind == "task_updated" {
			updated = event.Seq
		}
		if event.Kind == api.EventAgentAdded && event.AgentID != f.handler.ID && added == 0 {
			added = event.Seq
		}
	}
	if updated == 0 || added == 0 || updated >= added {
		t.Fatalf("orchestrator was not set before member admission: update=%d add=%d", updated, added)
	}
	// A retry must report the same exact identities without new admissions.
	out, err = captureCLIOutput(t, func() error { return cmdTeam(f.e, f.args()) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "(reconciled)") != members {
		t.Fatal(out)
	}
	return detail.Agents
}

func TestTeamLaunchStartsFeatureMembersWithPlanReviewerOnPrivateTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	f := newTeamFixture(t, true)
	agents := launchTeamOnPrivateTmux(t, f, 6)
	reviewer := "plan-reviewer-" + f.item.ID[len(f.item.ID)-8:]
	for _, a := range agents {
		if a.Name == reviewer {
			if a.Runtime != "claude" {
				t.Fatalf("plan reviewer runtime %q", a.Runtime)
			}
			return
		}
	}
	t.Fatalf("feature team lacks %s: %+v", reviewer, agents)
}

func TestTeamLaunchStartsBugMembersWithoutPlanReviewerOnPrivateTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	f := newTeamFixtureKind(t, true, "bug")
	for _, a := range launchTeamOnPrivateTmux(t, f, 5) {
		if strings.HasPrefix(a.Name, "plan-reviewer-") {
			t.Fatalf("bug team launched %s", a.Name)
		}
	}
}

func TestTeamLaunchLostAdmissionReplyKeepsFrozenIdentityAndStops(t *testing.T) {
	f := newTeamFixture(t, true)
	f.dropFirstMemberReply.Store(true)
	_, err := captureCLIOutput(t, func() error { return cmdTeam(f.e, f.args()) })
	if err == nil || !strings.Contains(err.Error(), "frozen for retry") {
		t.Fatal(err)
	}
	path, err := teamJournalPath(f.e.hub, f.task.ID, f.item.ID, f.order)
	if err != nil {
		t.Fatal(err)
	}
	journal, err := loadTeamJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if journal.Members[0].State != "uncertain" || journal.Members[0].Fields.AgentID == "" {
		t.Fatalf("lost frozen identity: %+v", journal.Members[0])
	}
	detail, err := f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Agents) != 2 || detail.Agents[1].ID != journal.Members[0].Fields.AgentID {
		t.Fatal("admission did not retain the saved identity")
	}
	_, err = captureCLIOutput(t, func() error { return cmdTeam(f.e, f.args()) })
	if err == nil || !strings.Contains(err.Error(), "without an owned tmux session") {
		t.Fatal(err)
	}
	detail, err = f.c.GetTask(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Agents) != 2 {
		t.Fatal("retry admitted a duplicate")
	}
}

// wi_f8d48780626165cc a4: the small-change lane launches only from the queue.
func TestTeamLaunchSmallTemplateIsQueueOnly(t *testing.T) {
	f := newTeamFixtureKind(t, true, "bug")
	if err := cmdTeam(f.e, f.args("--template", "small", "--dry-run")); err == nil || err.Error() != "the small-change lane is queue-only: use tt team queue add --template small" {
		t.Fatalf("small launch: %v", err)
	}
	if err := cmdTeam(f.e, f.args("--template", "solo", "--dry-run")); err == nil || !strings.Contains(err.Error(), "--template planned") {
		t.Fatalf("unknown template: %v", err)
	}
}
