package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/scs32/tailterm/hub/internal/api"
	"github.com/scs32/tailterm/hub/internal/spawn"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCleanupStopsOnlyOwnedClosedTaskAndRetriesReceipt(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	t.Setenv("TT_TMUX_SOCKET", "tt-cleanup-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
	t.Setenv("TAILTERM_RELAY_STATE", t.TempDir())
	ctx := context.Background()
	defer startupTmux(ctx, "kill-server")
	task := api.Task{ID: api.NewID("tsk"), Status: api.TaskOpen}
	a := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Session: "owned", Status: api.AgentRetired}
	failAck := false
	failRead := false
	acks := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			var req api.CleanupRequest
			json.NewDecoder(r.Body).Decode(&req)
			if req.RunID != a.RunID {
				t.Error("wrong run")
			}
			acks++
			a.CleanupDone = req.Error == ""
			if failAck {
				// The hub committed the receipt, but the response was lost.
				http.Error(w, "offline after commit", 503)
				return
			}
			json.NewEncoder(w).Encode(a)
			return
		}
		if failRead {
			http.Error(w, "offline", 503)
			return
		}
		switch r.URL.Path {
		case "/v1/tasks/" + task.ID + "/agents/" + a.ID:
			json.NewEncoder(w).Encode(a)
		case "/v1/tasks":
			json.NewEncoder(w).Encode(api.TaskList{Tasks: []api.Task{task}})
		default:
			t.Errorf("unexpected read %s", r.URL.Path)
			http.Error(w, "unexpected read", 500)
		}
	}))
	defer server.Close()
	e := env{hub: server.URL}
	run := func(args ...string) {
		t.Helper()
		if _, err := startupTmux(ctx, args...); err != nil {
			t.Fatal(args, err)
		}
	}
	run("new-session", "-d", "-s", "ordinary", "sleep 300")
	run("new-session", "-d", "-s", "owned", "-e", "TAILTERM_HUB="+e.hub, "-e", "TAILTERM_TASK="+task.ID, "-e", "TAILTERM_AGENT="+a.ID, "-e", "TAILTERM_RUN="+a.RunID, "sleep 300")
	if _, err := cleanupSessions(ctx, e, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=owned"); err != nil {
		t.Fatal("retirement killed session")
	}
	// Renaming does not lose ownership; unavailable hub never implies closure.
	run("rename-session", "-t", "=owned", "renamed")
	a.Status = api.AgentClosed
	failRead = true
	cleanupSessions(ctx, e, "", nil)
	if _, err := startupTmux(ctx, "has-session", "-t", "=renamed"); err != nil {
		t.Fatal("unreachable hub killed session")
	}
	failRead = false
	failAck = true
	result, err := cleanupSessions(ctx, e, "", nil)
	if err != nil || len(result.Errors) == 0 {
		t.Fatal(result, err)
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=renamed"); err == nil {
		t.Fatal("closed task session survived")
	}
	records, _ := filepath.Glob(filepath.Join(relayDir(), "*.session.json"))
	if len(records) != 1 {
		t.Fatal("lost pending receipt")
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=ordinary"); err != nil {
		t.Fatal("ordinary session killed")
	}
	failAck = false
	result, err = cleanupSessions(ctx, e, "", nil)
	if err != nil || result.Confirmed != 1 || acks != 2 {
		t.Fatal(result, err, acks)
	}
	records, _ = filepath.Glob(filepath.Join(relayDir(), "*.session.json"))
	if len(records) != 0 {
		t.Fatal("receipt not cleared")
	}
	// A registry entry referring to a reused ID may never stop its replacement.
	current, _ := localSessions(ctx)
	s := current[0]
	s.Hub = e.hub
	s.Task = task.ID
	s.Agent = a.ID
	s.Run = a.RunID
	if err := stopOwnedSession(ctx, s); err == nil {
		t.Fatal("accepted unrelated replacement")
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=ordinary"); err != nil {
		t.Fatal("replacement killed")
	}
	// An older run for the same agent is not part of individual closeout while
	// the parent stays open. It remains pending rather than being guessed away.
	a.CleanupDone = false
	oldRun := api.NewID("run")
	run("new-session", "-d", "-s", "older-run", "-e", "TAILTERM_HUB="+e.hub, "-e", "TAILTERM_TASK="+task.ID, "-e", "TAILTERM_AGENT="+a.ID, "-e", "TAILTERM_RUN="+oldRun, "sleep 300")
	result, err = cleanupSessions(ctx, e, task.ID, []string{a.ID})
	if err != nil || len(result.Errors) == 0 {
		t.Fatal("mismatched run was not left pending", result, err)
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=older-run"); err != nil {
		t.Fatal("individual close killed an older run")
	}
	run("kill-session", "-t", "=older-run")
	// No running server is a confirmed absence, not an execution failure.
	run("kill-server")
	time.Sleep(30 * time.Millisecond)
	result, err = cleanupSessions(ctx, e, task.ID, []string{a.ID})
	if err != nil || result.Confirmed != 1 || !a.CleanupDone {
		t.Fatal(result, err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err = localSessions(ctx); err == nil {
		t.Fatal("missing tmux executable treated as confirmed absence")
	}
}

func TestCloseUsesExactRunIntentAndOwnedSessionReceipt(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	t.Setenv("TT_TMUX_SOCKET", "tt-close-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
	t.Setenv("TAILTERM_RELAY_STATE", t.TempDir())
	ctx := context.Background()
	defer startupTmux(ctx, "kill-server")
	task := api.Task{ID: api.NewID("tsk"), Status: api.TaskOpen}
	a := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Name: "worker", Session: "owned", Host: spawn.Host(), Status: api.AgentDone}
	closeRun := ""
	acks := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "DELETE":
			closeRun = r.URL.Query().Get("runId")
			if closeRun != a.RunID {
				http.Error(w, "stale", http.StatusConflict)
				return
			}
			a.Status = api.AgentClosed
			json.NewEncoder(w).Encode(a)
		case r.Method == "POST":
			acks++
			a.CleanupDone = true
			json.NewEncoder(w).Encode(a)
		case strings.HasSuffix(r.URL.Path, "/agents/"+a.ID):
			json.NewEncoder(w).Encode(a)
		default:
			json.NewEncoder(w).Encode(api.TaskDetail{Task: task, Agents: []api.Agent{a}})
		}
	}))
	defer server.Close()
	e := env{hub: server.URL, task: task.ID}
	if _, err := startupTmux(ctx, "new-session", "-d", "-s", a.Session, "-e", "TAILTERM_HUB="+e.hub, "-e", "TAILTERM_TASK="+task.ID, "-e", "TAILTERM_AGENT="+a.ID, "-e", "TAILTERM_RUN="+a.RunID, "sleep 300"); err != nil {
		t.Fatal(err)
	}
	if err := cmdClose(e, []string{a.ID}); err != nil {
		t.Fatal(err)
	}
	if closeRun != a.RunID || acks != 1 || !a.CleanupDone {
		t.Fatalf("close/receipt mismatch: run=%q acks=%d agent=%+v", closeRun, acks, a)
	}
	if task.Status != api.TaskOpen {
		t.Fatal("close changed parent")
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "="+a.Session); err == nil {
		t.Fatal("owned session survived exact close")
	}
}

func TestCloseProtectsContinuingProjectRoles(t *testing.T) {
	task := api.Task{ID: api.NewID("tsk"), Status: api.TaskOpen, Orchestrator: "lead"}
	for _, tc := range []struct {
		name string
		role string
		want string
	}{
		{name: "lead", want: "orchestrator"},
		{name: "records", role: api.AgentRoleDatabaseHandler, want: "database handler"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Name: tc.name, Role: tc.role, Host: spawn.Host(), Status: api.AgentDone}
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					writes++
				}
				if strings.HasSuffix(r.URL.Path, "/agents/"+a.ID) {
					json.NewEncoder(w).Encode(a)
					return
				}
				json.NewEncoder(w).Encode(api.TaskDetail{Task: task, Agents: []api.Agent{a}})
			}))
			defer server.Close()
			err := cmdClose(env{hub: server.URL, task: task.ID}, []string{a.ID})
			if err == nil || !strings.Contains(err.Error(), tc.want) || writes != 0 {
				t.Fatalf("protected close = %v, writes=%d", err, writes)
			}
		})
	}
}

func TestResolveCloseAgentRejectsSameNameReplacementAmbiguity(t *testing.T) {
	task := api.NewID("tsk")
	name := "worker"
	agents := []api.Agent{
		{ID: api.NewID("agt"), Name: name, Status: api.AgentClosed, CleanupDone: false},
		{ID: api.NewID("agt"), Name: name, Status: api.AgentDone},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(api.AgentList{Agents: agents})
	}))
	defer server.Close()
	c, err := api.NewClient(server.URL, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = resolveCloseAgent(context.Background(), c, task, name); err == nil || !strings.Contains(err.Error(), "exact agent ID") {
		t.Fatalf("ambiguous name close = %v", err)
	}
	agents[0].CleanupDone = true
	resolved, err := resolveCloseAgent(context.Background(), c, task, name)
	if err != nil || resolved != agents[1].ID {
		t.Fatalf("resolved replacement = %q, %v", resolved, err)
	}
}

// cutListTmux puts a tmux stand-in alone on PATH, so no tmux server is
// reached. Its first cuts readings of the session list print the second row
// the way tmux prints a format it stopped expanding: an unterminated array,
// exit 0. Later readings print both rows whole. It returns the number of
// list readings made so far.
func cutListTmux(t *testing.T, cuts int) func() int {
	t.Helper()
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := `#!/bin/sh
case " $* " in *" list-sessions "*) ;; *) echo "unexpected tmux $*" >&2; exit 2 ;; esac
printf 'read\n' >> ` + spawn.ShellQuote(seen) + `
reads=0
while read -r _; do reads=$((reads + 1)); done < ` + spawn.ShellQuote(seen) + `
printf '%s\n' '["$1","1760000001","first","http://hub","tsk_1","agt_1","run_1","lead"]'
if [ "$reads" -le ` + strconv.Itoa(cuts) + ` ]; then
  printf '%s\n' '["$2","1760000002","second","http://hub","'
else
  printf '%s\n' '["$2","1760000002","second","http://hub","tsk_2","agt_2","run_2"]'
fi
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TT_TMUX_SOCKET", "tt-cut-list-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
	return func() int {
		raw, err := os.ReadFile(seen)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(raw), "\n")
	}
}

func TestLocalSessionsReadsACutListAgainOnce(t *testing.T) {
	whole := []ownedSession{
		{"$1", "1760000001", "first", "http://hub", "tsk_1", "agt_1", "run_1", "lead"},
		{"$2", "1760000002", "second", "http://hub", "tsk_2", "agt_2", "run_2", ""},
	}
	for _, c := range []struct {
		name  string
		cuts  int
		reads int
		fail  bool
	}{
		{"whole", 0, 1, false},
		{"cut once", 1, 2, false},
		{"cut twice", 2, 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			reads := cutListTmux(t, c.cuts)
			sessions, err := localSessions(context.Background())
			if n := reads(); n != c.reads {
				t.Fatalf("%d list readings, want %d", n, c.reads)
			}
			if c.fail {
				if err == nil || err.Error() != "cannot verify tmux session identities" || sessions != nil {
					t.Fatalf("a list cut twice returned %v, %v", sessions, err)
				}
				return
			}
			if err != nil || len(sessions) != len(whole) {
				t.Fatalf("sessions %v, %v", sessions, err)
			}
			for i := range whole {
				if sessions[i] != whole[i] {
					t.Fatalf("session %d is %+v, want %+v", i, sessions[i], whole[i])
				}
			}
		})
	}
}

// wi_0cf7c5232a7d6636 (review #44244 b1): the session loop's task read that
// gets no response keeps its transport fault, so the queue runner retries the
// member cleanup; the selected pass does not report the retained session
// again. A read the hub answered with a refusal keeps the non-retryable text
// (wi_911636419fe7bae6). The hub is a stub; tmux runs on an isolated socket.
func TestCleanupKeepsHubTransportFaultTyped(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	// The member cleanup's own 3 s hub client is what gives up.
	previous := minCommandTimeout
	minCommandTimeout = productionMinCommandTimeout
	t.Cleanup(func() { minCommandTimeout = previous })
	for _, refused := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused=%v", refused), func(t *testing.T) {
			t.Setenv("TT_TMUX_SOCKET", "tt-cleanup-fault-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
			t.Setenv("TAILTERM_RELAY_STATE", t.TempDir())
			ctx := context.Background()
			defer startupTmux(ctx, "kill-server")
			task := api.Task{ID: api.NewID("tsk"), Status: api.TaskOpen}
			a := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Session: "member", Status: api.AgentClosed}
			var mu sync.Mutex
			var gets, posts int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == "GET" {
					gets++
					if gets == 1 && refused {
						http.Error(w, "offline", 503)
						return
					}
					if gets == 1 {
						mu.Unlock()
						select { // the first task read gets no answer
						case <-r.Context().Done():
						case <-time.After(20 * time.Second):
						}
						mu.Lock()
						return
					}
				}
				if r.Method == "POST" {
					posts++
					a.CleanupDone = true
					json.NewEncoder(w).Encode(a)
					return
				}
				if r.URL.Path != "/v1/tasks/"+task.ID+"/agents/"+a.ID {
					t.Errorf("unexpected read %s", r.URL.Path)
					http.Error(w, "unexpected read", 500)
					return
				}
				json.NewEncoder(w).Encode(a)
			}))
			defer srv.Close()
			e := env{hub: srv.URL}
			if _, err := startupTmux(ctx, "new-session", "-d", "-s", "member", "-e", "TAILTERM_HUB="+e.hub, "-e", "TAILTERM_TASK="+task.ID, "-e", "TAILTERM_AGENT="+a.ID, "-e", "TAILTERM_RUN="+a.RunID, "sleep 300"); err != nil {
				t.Fatal(err)
			}
			cleanup := productionTeamRunner().cleanup
			err := cleanup(ctx, e, task.ID, a.ID)
			if err == nil || !strings.Contains(err.Error(), "Hub unavailable; local session retained") || cleanupRetryable(err) {
				t.Fatalf("first cleanup: %v", err)
			}
			if refused {
				if cleanupHubFault(err) {
					t.Fatalf("an answered refusal reads as a hub fault: %v", err)
				}
				return
			}
			if !cleanupHubFault(err) || !strings.Contains(err.Error(), "Client.Timeout exceeded") || strings.Contains(err.Error(), "Unverified session left open") {
				t.Fatalf("one stalled read is not a lone hub fault: %v", err)
			}
			if _, err := startupTmux(ctx, "has-session", "-t", "=member"); err != nil || posts != 0 {
				t.Fatalf("the faulted pass stopped the session or reported (%d receipts): %v", posts, err)
			}
			if err := cleanup(ctx, e, task.ID, a.ID); err != nil {
				t.Fatalf("cleanup once the hub answers: %v", err)
			}
			if _, err := startupTmux(ctx, "has-session", "-t", "=member"); err == nil || posts != 1 || !a.CleanupDone {
				t.Fatalf("session left or receipt missing: %d receipts", posts)
			}
		})
	}
}

// slowProjectHub is a stub hub for wi_e78c7fd30288f610 whose project detail,
// GET /v1/tasks/{id}, answers only after the member cleanup's 3 s client has
// given up, the way the 4.4 MB project read did. Its agent and task list
// reads, and receipts, answer at once. It counts the project reads.
type slowProjectHub struct {
	t       *testing.T
	mu      sync.Mutex
	task    api.Task
	agents  []api.Agent
	project int
	reads   []string
	acks    map[string]int
}

func (h *slowProjectHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	base := "/v1/tasks/" + h.task.ID
	if r.Method == "GET" {
		h.reads = append(h.reads, r.URL.Path)
	}
	switch {
	case r.Method == "GET" && r.URL.Path == base:
		h.project++
		h.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		h.mu.Lock()
		json.NewEncoder(w).Encode(api.TaskDetail{Task: h.task, Agents: h.agents})
	case r.Method == "GET" && r.URL.Path == "/v1/tasks":
		json.NewEncoder(w).Encode(api.TaskList{Tasks: []api.Task{h.task}})
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, base+"/agents/"):
		id := strings.TrimPrefix(r.URL.Path, base+"/agents/")
		for _, a := range h.agents {
			if a.ID == id {
				json.NewEncoder(w).Encode(a)
				return
			}
		}
		http.Error(w, "agent not found", http.StatusNotFound)
	case r.Method == "POST" && strings.HasPrefix(r.URL.Path, base+"/agents/") && strings.HasSuffix(r.URL.Path, "/cleanup"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, base+"/agents/"), "/cleanup")
		var req api.CleanupRequest
		json.NewDecoder(r.Body).Decode(&req)
		for i := range h.agents {
			if h.agents[i].ID == id {
				if req.RunID != h.agents[i].RunID {
					h.t.Errorf("receipt for run %s, want %s", req.RunID, h.agents[i].RunID)
				}
				if h.acks == nil {
					h.acks = map[string]int{}
				}
				h.acks[id]++
				h.agents[i].CleanupDone = req.Error == ""
				json.NewEncoder(w).Encode(h.agents[i])
				return
			}
		}
		http.Error(w, "agent not found", http.StatusNotFound)
	default:
		h.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", 500)
	}
}

// wi_e78c7fd30288f610 z1: a project detail slower than the 3 s client no
// longer stops cleanup. A selected closed agent with no session and a closed
// agent's owned session, with no selection, both record their receipts, and
// neither pass reads the project detail. A selected id the hub does not know
// is still "Agent is not registered". tmux runs on an isolated socket.
func TestCleanupRecordsReceiptsWhenTheProjectReadIsSlow(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	previous := minCommandTimeout
	minCommandTimeout = productionMinCommandTimeout
	t.Cleanup(func() { minCommandTimeout = previous })
	t.Setenv("TT_TMUX_SOCKET", "tt-cleanup-slow-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
	t.Setenv("TAILTERM_RELAY_STATE", t.TempDir())
	ctx := context.Background()
	defer startupTmux(ctx, "kill-server")
	task := api.Task{ID: api.NewID("tsk"), Status: api.TaskOpen}
	absent := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Session: "gone", Status: api.AgentClosed}
	owned := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Session: "owned", Status: api.AgentClosed}
	hub := &slowProjectHub{t: t, task: task, agents: []api.Agent{absent, owned}}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	e := env{hub: srv.URL}
	if _, err := startupTmux(ctx, "new-session", "-d", "-s", "owned", "-e", "TAILTERM_HUB="+e.hub, "-e", "TAILTERM_TASK="+task.ID, "-e", "TAILTERM_AGENT="+owned.ID, "-e", "TAILTERM_RUN="+owned.RunID, "sleep 300"); err != nil {
		t.Fatal(err)
	}

	// --agents for a closed agent with no session.
	result, err := cleanupSessions(ctx, e, task.ID, []string{absent.ID})
	if err != nil || result.Confirmed != 1 || len(result.Errors) != 0 || hub.acks[absent.ID] != 1 {
		t.Fatalf("selected absent agent: %+v %v, receipts %v", result, err, hub.acks)
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=owned"); err != nil {
		t.Fatal("a selected pass stopped another agent's session")
	}

	// The owned session of a closed agent, with no selection, as the relay runs it.
	result, err = cleanupSessions(ctx, e, "", nil)
	if err != nil || result.Confirmed != 1 || len(result.Errors) != 0 || hub.acks[owned.ID] != 1 {
		t.Fatalf("owned session: %+v %v, receipts %v", result, err, hub.acks)
	}
	if _, err := startupTmux(ctx, "has-session", "-t", "=owned"); err == nil {
		t.Fatal("the closed agent's owned session survived")
	}

	// An id the hub does not know keeps today's text.
	result, err = cleanupSessions(ctx, e, task.ID, []string{api.NewID("agt")})
	if err != nil || result.Confirmed != 0 || len(result.Errors) != 1 || result.Errors[0] != "Agent is not registered" {
		t.Fatalf("unknown agent: %+v %v", result, err)
	}
	if hub.project != 0 {
		t.Fatalf("cleanup read the project detail %d times: %v", hub.project, hub.reads)
	}
}

// wi_e78c7fd30288f610 z2/z4: the task's status is read, from the task list,
// only for an owned session of an older run, and the older run is stopped
// only once the task is closed. A session whose agent the hub does not know
// is skipped. The owner helper's session is never stopped and never
// acknowledged, now checked against a real agent answer.
func TestCleanupReadsTaskStatusOnlyForAnOlderRun(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux unavailable")
	}
	t.Setenv("TT_TMUX_SOCKET", "tt-cleanup-older-"+strings.TrimPrefix(api.NewID("agt"), "agt_"))
	t.Setenv("TAILTERM_RELAY_STATE", t.TempDir())
	ctx := context.Background()
	defer startupTmux(ctx, "kill-server")
	task := api.Task{ID: api.NewID("tsk"), Status: api.TaskOpen}
	worker := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Session: "worker", Status: api.AgentClosed}
	helper := api.Agent{ID: api.NewID("agt"), TaskID: task.ID, RunID: api.NewID("run"), Session: "owner", Role: api.AgentRoleOwnerHelper, Status: api.AgentClosed}
	hub := &slowProjectHub{t: t, task: task, agents: []api.Agent{worker, helper}}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	e := env{hub: srv.URL}
	session := func(name, agent, run string, extra ...string) {
		t.Helper()
		args := append([]string{"new-session", "-d", "-s", name}, extra...)
		args = append(args, "-e", "TAILTERM_HUB="+e.hub, "-e", "TAILTERM_TASK="+task.ID, "-e", "TAILTERM_AGENT="+agent, "-e", "TAILTERM_RUN="+run, "sleep 300")
		if _, err := startupTmux(ctx, args...); err != nil {
			t.Fatal(err)
		}
	}
	alive := func(name string) bool {
		_, err := startupTmux(ctx, "has-session", "-t", "="+name)
		return err == nil
	}
	taskReads := func() int {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		n := 0
		for _, r := range hub.reads {
			if r == "/v1/tasks" {
				n++
			}
		}
		return n
	}
	session("older", worker.ID, api.NewID("run"))
	session("stranger", api.NewID("agt"), api.NewID("run"))
	session("owner", helper.ID, helper.RunID, "-e", "TAILTERM_ROLE=owner_helper")
	// An older build's record for the helper's session, with no role.
	sessions, err := localSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.Name == "owner" {
			s.Role = ""
			if err := writePrivateJSON(s.path(), s); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Open task: the older run stays, read from the task list once.
	result, err := cleanupSessions(ctx, e, "", nil)
	if err != nil || result.Confirmed != 0 || len(result.Errors) != 0 {
		t.Fatalf("open task: %+v %v", result, err)
	}
	if !alive("older") || !alive("stranger") || !alive("owner") || taskReads() != 1 {
		t.Fatalf("open task stopped a session or read the task list %d times: %v", taskReads(), hub.reads)
	}
	// No older run: no task status read.
	before := taskReads()
	if _, err := cleanupSessions(ctx, e, task.ID, []string{helper.ID}); err != nil {
		t.Fatal(err)
	}
	if taskReads() != before || !alive("owner") {
		t.Fatalf("helper pass read the task list or stopped the helper: %v", hub.reads)
	}

	// Closed task: the older run goes, with no receipt for it; the stranger
	// and the helper stay.
	hub.mu.Lock()
	hub.task.Status = api.TaskClosed
	hub.mu.Unlock()
	result, err = cleanupSessions(ctx, e, "", nil)
	if err != nil || len(result.Errors) != 0 {
		t.Fatalf("closed task: %+v %v", result, err)
	}
	if alive("older") || !alive("stranger") || !alive("owner") {
		t.Fatal("closed task: wrong sessions stopped")
	}
	if len(hub.acks) != 0 || hub.project != 0 {
		t.Fatalf("receipts %v, project reads %d", hub.acks, hub.project)
	}
	if paths, _ := filepath.Glob(filepath.Join(relayDir(), "*.session.json")); len(paths) != 2 {
		t.Fatalf("records %v: want the stranger's and the helper's legacy record", paths)
	}
}
