package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/scs32/tailterm/hub/internal/api"
	"github.com/scs32/tailterm/hub/internal/spawn"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Durable local ownership receipts contain no credentials. Stable session IDs,
// creation time and run identity protect against renamed/reused session names.
type ownedSession struct {
	ID      string `json:"id"`
	Created string `json:"created"`
	Name    string `json:"name"`
	Hub     string `json:"hub"`
	Task    string `json:"task"`
	Agent   string `json:"agent"`
	Run     string `json:"run"`
	// Role is the session's TAILTERM_ROLE tag; the owner helper's session
	// (api.AgentRoleOwnerHelper) is the owner's and is never stopped or resized.
	Role string `json:"role,omitempty"`
}

var sessionIDPattern = regexp.MustCompile(`^\$[0-9]+$`)
var sessionTimePattern = regexp.MustCompile(`^[0-9]+$`)

func (s ownedSession) valid() bool {
	return sessionIDPattern.MatchString(s.ID) && sessionTimePattern.MatchString(s.Created) && s.Hub != "" && api.ValidID(s.Task, "tsk") && api.ValidID(s.Agent, "agt") && runIDPattern.MatchString(s.Run)
}
func (s ownedSession) path() string {
	return filepath.Join(relayDir(), bindingKey(runtimeBinding{Hub: s.Hub, Agent: s.Agent})+"-"+s.Run+".session.json")
}

// localSessions lists the tmux sessions with their identity tags. tmux stops
// expanding a format after 100 ms and expands the rest to nothing, still
// exiting 0, so a row cut there is not a whole JSON array. When any row is not
// whole the list is read once more, and only a second cut reading is an error.
func localSessions(ctx context.Context) ([]ownedSession, error) {
	fields := []string{"session_id", "session_created", "session_name", "TAILTERM_HUB", "TAILTERM_TASK", "TAILTERM_AGENT", "TAILTERM_RUN", "TAILTERM_ROLE"}
	for i, f := range fields {
		fields[i] = `"#{q/e:` + f + `}"`
	}
	for read := 0; ; read++ {
		raw, err := startupTmux(ctx, "list-sessions", "-F", "["+strings.Join(fields, ",")+"]")
		if err != nil {
			var e *exec.ExitError
			if errors.As(err, &e) && (strings.Contains(string(e.Stderr), "no server running") || strings.Contains(string(e.Stderr), "No such file or directory")) {
				return nil, nil
			}
			return nil, err
		}
		var sessions []ownedSession
		cut := false
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			var f []string
			// Real tmux prints every requested field; seven is the pre-role line
			// that synthetic tmux fixtures print, read as no role.
			if json.Unmarshal([]byte(line), &f) != nil || (len(f) != 8 && len(f) != 7) {
				cut = true
				break
			}
			f = append(f, "")
			sessions = append(sessions, ownedSession{f[0], f[1], f[2], f[3], f[4], f[5], f[6], f[7]})
		}
		if !cut {
			return sessions, nil
		}
		if read == 1 {
			return nil, errors.New("cannot verify tmux session identities")
		}
	}
}
func rememberSessions(ctx context.Context, hub string) ([]ownedSession, error) {
	sessions, err := localSessions(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range sessions {
		// The owner helper's session belongs to the owner: no cleanup record.
		if s.Hub == hub && s.valid() && s.Role != api.AgentRoleOwnerHelper {
			if err := writePrivateJSON(s.path(), s); err != nil {
				return nil, err
			}
		}
	}
	return sessions, nil
}
func stopOwnedSession(ctx context.Context, s ownedSession) error {
	sessions, err := localSessions(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, current := range sessions {
		if current.ID != s.ID {
			continue
		}
		if current.Created != s.Created || current.Hub != s.Hub || current.Task != s.Task || current.Agent != s.Agent || current.Run != s.Run {
			return errors.New("session identity changed; replacement left open")
		}
		if current.Role == api.AgentRoleOwnerHelper {
			return errors.New("the owner helper's session belongs to the owner; left open")
		}
		found = true
	}
	if !found {
		return nil
	}
	// Check and kill inside tmux's command queue, without shell evaluation.
	// The role check makes a helper tag set between the read and the kill refuse too.
	cond := fmt.Sprintf("#{&&:#{==:#{session_created},%s},#{&&:#{==:#{TAILTERM_TASK},%s},#{&&:#{==:#{TAILTERM_AGENT},%s},#{&&:#{==:#{TAILTERM_RUN},%s},#{!=:#{TAILTERM_ROLE},%s}}}}}", s.Created, s.Task, s.Agent, s.Run, api.AgentRoleOwnerHelper)
	if _, err = startupTmux(ctx, "if-shell", "-F", "-t", s.ID, cond, "kill-session -t "+spawn.ShellQuote(s.ID), "display-message -p 'session identity changed'"); err != nil {
		return errors.New("tmux could not stop the session")
	}
	sessions, err = localSessions(ctx)
	if err != nil {
		return err
	}
	for _, current := range sessions {
		if current.ID == s.ID {
			return errors.New("tmux session is still present; cleanup will retry")
		}
	}
	return nil
}

type cleanupResult struct {
	Confirmed int      `json:"confirmed"`
	Errors    []string `json:"errors"`
	// faults holds, by index into Errors, the hub transport fault behind
	// an error text, so the queue runner can retry it
	// (wi_0cf7c5232a7d6636). The JSON keeps only the text.
	faults map[int]error
}

// Explicit IDs come from the owner's SSH action on an agent's saved host and
// allow confirming already-absent sessions without guessing host names. They
// apply to individually closed agents as well as agents in a closed task.
func cleanupSessions(ctx context.Context, e env, task string, selected []string) (cleanupResult, error) {
	result := cleanupResult{Errors: []string{}}
	selectedSet := map[string]bool{}
	for _, id := range selected {
		selectedSet[id] = true
	}
	c, err := e.client(3 * time.Second)
	if err != nil {
		return result, err
	}
	sessions, err := rememberSessions(ctx, e.hub)
	if err != nil {
		return result, err
	}
	paths, err := filepath.Glob(filepath.Join(relayDir(), "*.session.json"))
	if err != nil {
		return result, err
	}
	seen := map[string]bool{}
	// retained names the agents whose session stayed only because the hub
	// read got no response; the selected pass below does not report their
	// sessions again.
	retained := map[string]bool{}
	// Cleanup reads only what it uses (wi_e78c7fd30288f610): each agent by
	// itself, GET /v1/tasks/{id}/agents/{aid}, and the task's status, from
	// GET /v1/tasks, only for an owned session of an older run. The project
	// detail carries every agent and grew past the 3 s client deadline. Each
	// read keeps that deadline; the caller's context bounds the whole pass.
	agents := map[string]api.Agent{}
	agent := func(task, id string) (api.Agent, error) {
		if a, ok := agents[task+"/"+id]; ok {
			return a, nil
		}
		a, err := c.GetAgent(ctx, task, id)
		if err == nil {
			agents[task+"/"+id] = a
		}
		return a, err
	}
	var statuses map[string]string
	taskStatus := func(id string) (string, error) {
		if statuses == nil {
			tasks, err := c.ListTasks(ctx)
			if err != nil {
				return "", err
			}
			statuses = map[string]string{}
			for _, t := range tasks {
				statuses[t.ID] = t.Status
			}
		}
		return statuses[id], nil
	}
	notRegistered := func(err error) bool {
		var response *api.HTTPError
		return errors.As(err, &response) && response.Status == http.StatusNotFound
	}
	hubUnavailable := func(id string, err error) {
		result.Errors = append(result.Errors, "Hub unavailable; local session retained")
		if hubTransportFault(err) {
			if result.faults == nil {
				result.faults = map[int]error{}
			}
			result.faults[len(result.Errors)-1] = err
			retained[id] = true
		}
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var s ownedSession
		if json.Unmarshal(data, &s) != nil || !s.valid() || s.Hub != e.hub || (task != "" && s.Task != task) || (len(selectedSet) > 0 && !selectedSet[s.Agent]) {
			continue
		}
		a, err := agent(s.Task, s.Agent)
		if notRegistered(err) {
			// A missing agent is not this host's to clean up.
			continue
		}
		if err != nil {
			hubUnavailable(s.Agent, err)
			continue
		}
		if a.Status != api.AgentClosed || a.Role == api.AgentRoleOwnerHelper {
			continue
		}
		// Individual closeout of an open project applies only to the exact
		// current run. Task closure may additionally remove older owned runs.
		if a.RunID != s.Run {
			status, err := taskStatus(s.Task)
			if err != nil {
				hubUnavailable(s.Agent, err)
				continue
			}
			if status != api.TaskClosed {
				continue
			}
		}
		if a.RunID == s.Run {
			seen[s.Agent] = true
		}
		err = stopOwnedSession(ctx, s)
		message := ""
		if err != nil {
			message = err.Error()
			result.Errors = append(result.Errors, message)
		}
		// Older runs still belong to this task, but cannot acknowledge a successor.
		if a.RunID != s.Run {
			if err == nil {
				_ = os.Remove(path)
			}
			continue
		}
		if _, ackErr := c.ReportCleanup(ctx, s.Task, s.Agent, api.CleanupRequest{RunID: s.Run, Error: message}); ackErr != nil {
			result.Errors = append(result.Errors, "Cleanup receipt pending; will retry")
			continue
		}
		if err == nil {
			result.Confirmed++
			_ = os.Remove(path)
		}
	}
	if len(selected) > 0 {
		// Receipt processing may have removed older sessions. Re-read tmux before
		// deciding whether an already-absent selected run can be confirmed.
		sessions, err = localSessions(ctx)
		if err != nil {
			return result, err
		}
		for _, id := range selected {
			if seen[id] || retained[id] {
				continue
			}
			a, err := agent(task, id)
			if notRegistered(err) {
				result.Errors = append(result.Errors, "Agent is not registered")
				continue
			}
			if err != nil {
				return result, err
			}
			if a.CleanupDone {
				continue
			}
			if a.Status != api.AgentClosed {
				result.Errors = append(result.Errors, "Agent is not closed")
				continue
			}
			occupied := false
			for _, s := range sessions {
				if s.Name == a.Session || s.Agent == id {
					occupied = true
					break
				}
			}
			if occupied {
				result.Errors = append(result.Errors, "Unverified session left open")
				continue
			}
			if _, err := c.ReportCleanup(ctx, task, id, api.CleanupRequest{RunID: a.RunID}); err != nil {
				result.Errors = append(result.Errors, "Cleanup receipt pending; will retry")
			} else {
				result.Confirmed++
			}
		}
	}
	return result, nil
}
func cmdCleanup(e env, args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	task := fs.String("task", e.task, "task containing closed agents")
	hub := fs.String("hub", e.hub, "hub URL")
	agents := fs.String("agents", "", "agent IDs assigned to this host")
	jsonOut := fs.Bool("json", false, "JSON result")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !api.ValidID(*task, "tsk") {
		return errors.New("a valid task id is required")
	}
	var selected []string
	if *agents != "" {
		selected = strings.Split(*agents, ",")
		for _, id := range selected {
			if !api.ValidID(id, "agt") {
				return errors.New("invalid agent id")
			}
		}
	}
	e.hub = *hub
	e.loadConfig()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := cleanupSessions(ctx, e, *task, selected)
	if err != nil {
		return err
	}
	if *jsonOut {
		printJSON(result)
	} else {
		fmt.Printf("Confirmed %d session cleanups.\n", result.Confirmed)
		for _, err := range result.Errors {
			fmt.Println(err)
		}
	}
	return nil
}
func relayCleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = cleanupSessions(ctx, readEnv(), "", nil)
}
