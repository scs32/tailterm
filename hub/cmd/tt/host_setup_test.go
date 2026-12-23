package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/scs32/tailterm/hub/internal/adapters"
	"github.com/scs32/tailterm/hub/internal/api"
	"github.com/scs32/tailterm/hub/internal/spawn"
)

// No test in this package may reach the real launchctl or sudo: until a
// sandbox installs its fakes, both commands name a path that does not exist.
func init() {
	hostSetupLaunchctl = "/nonexistent/tailterm-test/launchctl"
	hostSetupSudo = "/nonexistent/tailterm-test/sudo"
}

const fakeLaunchctl = `#!/bin/sh
# Fake launchctl: logs its arguments and keeps loaded services as files.
dir="$(dirname "$0")/state"
echo "$*" >> "$(dirname "$0")/calls.log"
key() { printf '%s' "$1" | tr '/' '_'; }
case "$1" in
print)
	[ -f "$dir/print-exit" ] && exit "$(cat "$dir/print-exit")"
	# A boot-out still in progress: the service goes after a few more probes.
	if [ -f "$dir/leaving-$(key "$2")" ]; then
		n=$(cat "$dir/leaving-$(key "$2")")
		if [ "$n" -le 1 ]; then rm -f "$dir/leaving-$(key "$2")" "$dir/loaded-$(key "$2")"; else echo $((n - 1)) > "$dir/leaving-$(key "$2")"; fi
	fi
	[ -f "$dir/loaded-$(key "$2")" ] && exit 0
	exit 113;;
bootstrap)
	touch "$dir/loaded-$(key "$2/com.tailterm.inbox-relay")"
	[ -f "$dir/bootstrap-also-loads" ] && touch "$dir/loaded-$(key "$(cat "$dir/bootstrap-also-loads")")"
	exit 0;;
bootout)
	case "$(cat "$dir/bootout-mode" 2>/dev/null)" in
	fail-loaded) exit 5;;
	fail-absent) rm -f "$dir/loaded-$(key "$2")"; exit 5;;
	fail-slow) echo 3 > "$dir/leaving-$(key "$2")"; exit 5;;
	stuck) exit 0;;
	esac
	rm -f "$dir/loaded-$(key "$2")"
	exit 0;;
kickstart)
	[ -f "$dir/kickstart-exit" ] && exit "$(cat "$dir/kickstart-exit")"
	exit 0;;
esac
exit 64
`

const fakeSudo = `#!/bin/sh
# Fake sudo: logs, refuses the commands named in state/sudo-refuse, installs
# without changing ownership and otherwise runs its arguments.
dir="$(dirname "$0")/state"
echo "sudo $*" >> "$(dirname "$0")/calls.log"
if [ -f "$dir/sudo-refuse" ] && [ "$(cat "$dir/sudo-refuse")" = "$1" ]; then exit 1; fi
if [ "$1" = install ]; then cp "$8" "$9"; exit $?; fi
exec "$@"
`

type hostSandbox struct {
	t          *testing.T
	root, home string
	p          hostPaths
	hubURL     string
	hubMu      sync.Mutex
	hubPaths   []string
}

// newHostSandbox points every path host setup uses, the launchctl and sudo
// commands, tmux, the runtimes and the hub at fakes under t.TempDir(), and
// fails the test if any resolved path is outside it.
func newHostSandbox(t *testing.T, homeName string) *hostSandbox {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &hostSandbox{t: t, root: root, home: filepath.Join(root, homeName)}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hubMu.Lock()
		s.hubPaths = append(s.hubPaths, r.URL.Path)
		s.hubMu.Unlock()
		if r.URL.Path != "/v1/whoami" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"node":"sandbox","user":"tester"}`)
	}))
	t.Cleanup(hub.Close)
	s.hubURL = hub.URL
	for name, value := range map[string]string{
		"HOME": s.home, "CODEX_HOME": filepath.Join(s.home, ".codex"), "CLAUDE_CONFIG_DIR": filepath.Join(s.home, ".claude"),
		"TAILTERM_RELAY_STATE": filepath.Join(root, "relay-state"), "TAILTERM_HOST_SETUP_ROOT": filepath.Join(root, "sysroot"),
		spawn.EnvHub: hub.URL, "TAILTERM_TOKEN": "", "TAILTERM_RUN": "", spawn.EnvTask: "", spawn.EnvAgent: "", spawn.EnvAgentName: "", spawn.EnvSession: "",
	} {
		t.Setenv(name, value)
	}
	fake := filepath.Join(root, "fake")
	s.write(filepath.Join(fake, "state", ".keep"), "", 0o600)
	s.write(filepath.Join(fake, "launchctl"), fakeLaunchctl, 0o755)
	s.write(filepath.Join(fake, "sudo"), fakeSudo, 0o755)
	s.write(filepath.Join(fake, "tmux"), "#!/bin/sh\necho 'tmux 3.5a'\n", 0o755)
	old := struct {
		launchctl, sudo, goos, tmux string
		runtimes                    func() []string
		uid                         func() int
		probe                       func() bool
		relayWait, stopWait, poll   time.Duration
		relayProbe                  time.Duration
		hubTries                    int
		hubWindow, hubBackoff       time.Duration
	}{hostSetupLaunchctl, hostSetupSudo, hostSetupGOOS, spawn.Tmux, hostSetupRuntimes, hostSetupUID, relayRunningProbe, hostSetupRelayWait, hostSetupStopWait, hostSetupPoll, hostSetupRelayProbe, doctorHubTries, doctorHubWindow, doctorHubBackoff}
	t.Cleanup(func() {
		hostSetupLaunchctl, hostSetupSudo, hostSetupGOOS, spawn.Tmux, hostSetupRuntimes = old.launchctl, old.sudo, old.goos, old.tmux, old.runtimes
		hostSetupUID, relayRunningProbe = old.uid, old.probe
		hostSetupRelayWait, hostSetupStopWait, hostSetupPoll, hostSetupRelayProbe = old.relayWait, old.stopWait, old.poll, old.relayProbe
		doctorHubTries, doctorHubWindow, doctorHubBackoff = old.hubTries, old.hubWindow, old.hubBackoff
	})
	// The doctor's hub retries keep their production count and window; only
	// the pause between tries is shortened.
	doctorHubBackoff = 10 * time.Millisecond
	hostSetupLaunchctl, hostSetupSudo, hostSetupGOOS, spawn.Tmux = filepath.Join(fake, "launchctl"), filepath.Join(fake, "sudo"), "darwin", filepath.Join(fake, "tmux")
	hostSetupRuntimes = func() []string { return []string{"claude", "codex"} }
	hostSetupRelayWait, hostSetupStopWait, hostSetupPoll = 0, 300*time.Millisecond, 10*time.Millisecond
	s.p, err = newHostPaths()
	if err != nil {
		t.Fatal(err)
	}
	paths := s.p.resolved()
	paths["relayLock"] = resolvePath(s.p.relayLock)
	for name, path := range paths {
		if !strings.HasPrefix(path, root+string(filepath.Separator)) {
			t.Fatalf("host setup path %s = %s is outside the sandbox %s", name, path, root)
		}
	}
	return s
}

func (s *hostSandbox) write(path, content string, mode os.FileMode) string {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		s.t.Fatal(err)
	}
	return path
}

// artifact writes a distinct runnable stand-in for a tt binary.
func (s *hostSandbox) artifact(name string) string {
	return s.write(filepath.Join(s.root, "artifacts", name), "#!/bin/sh\n# "+name+"\nprintf '%s' \"$*\" > \"$TT_MARK\"\n", 0o755)
}

func (s *hostSandbox) state(name, value string) {
	s.write(filepath.Join(s.root, "fake", "state", name), value, 0o600)
}

func (s *hostSandbox) clearState(name string) {
	os.Remove(filepath.Join(s.root, "fake", "state", name))
}

// calls returns the launchctl and sudo calls logged so far and clears the log.
func (s *hostSandbox) calls() []string {
	path := filepath.Join(s.root, "fake", "calls.log")
	raw, _ := os.ReadFile(path)
	os.Remove(path)
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func onlyPrint(calls []string) bool {
	for _, c := range calls {
		if !strings.HasPrefix(c, "print ") {
			return false
		}
	}
	return true
}

func hasCall(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

func callIndex(calls []string, prefix string) int {
	for i, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// holdRelayLock stands in for a running relay.
func (s *hostSandbox) holdRelayLock() func() {
	s.t.Helper()
	s.write(s.p.relayLock, "", 0o600)
	lock, err := os.OpenFile(s.p.relayLock, os.O_RDWR, 0o600)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		s.t.Fatal(err)
	}
	release := func() { lock.Close() }
	s.t.Cleanup(release)
	return release
}

// run runs tt host setup with args and returns stdout plus the error text,
// and the exit code main would use.
func (s *hostSandbox) run(args ...string) (string, int) {
	s.t.Helper()
	out, err := captureStdout(s.t, func() error { return cmdHost(append([]string{"setup"}, args...)) })
	if err == nil {
		return out, 0
	}
	code := 1
	var coded *exitError
	if errors.As(err, &coded) {
		code = coded.code
	}
	return out + "\n" + err.Error(), code
}

func (s *hostSandbox) mustRun(args ...string) string {
	s.t.Helper()
	out, code := s.run(args...)
	if code != 0 {
		s.t.Fatalf("tt host setup %v exited %d:\n%s", args, code, out)
	}
	return out
}

func (s *hostSandbox) hash(path string) string {
	s.t.Helper()
	sum, err := fileSHA256(path)
	if err != nil {
		s.t.Fatal(err)
	}
	return sum
}

// tree is every file host setup could have touched: content hash, mode and
// modification time.
func (s *hostSandbox) tree() map[string]string {
	s.t.Helper()
	out := map[string]string{}
	for _, dir := range []string{s.home, filepath.Join(s.root, "sysroot"), filepath.Join(s.root, "relay-state"), filepath.Join(s.root, "dotfiles")} {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			info, err := os.Lstat(path)
			if err != nil {
				s.t.Fatal(err)
			}
			entry := info.Mode().String()
			if info.Mode().IsRegular() {
				entry += " " + s.hash(path) + " " + info.ModTime().Format(time.RFC3339Nano)
			}
			out[path] = entry
			return nil
		})
	}
	return out
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func (s *hostSandbox) agentTarget() string {
	return fmt.Sprintf("gui/%d/%s", os.Getuid(), hostRelayLabel)
}

// ttCommands returns the commands of the tt hook entries for one event.
func ttCommands(t *testing.T, path, event, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, raw)
	}
	out := []string{}
	for _, group := range doc.Hooks[event] {
		for _, h := range group.Hooks {
			if isTTHook(h.Command, name) {
				if group.Matcher != "" {
					t.Fatalf("%s: a tt %s entry remains inside matcher group %q", path, event, group.Matcher)
				}
				out = append(out, h.Command)
			}
		}
	}
	return out
}

func (s *hostSandbox) requireCanonicalHooks() {
	s.t.Helper()
	for _, ev := range claudeHookEvents {
		if got := ttCommands(s.t, s.p.claudeSettings, ev.event, ev.name); len(got) != 1 || got[0] != adapters.HookCommand(s.p.install, ev.name) {
			s.t.Fatalf("Claude %s tt entries = %q", ev.event, got)
		}
	}
	for _, ev := range codexHookEvents {
		if got := ttCommands(s.t, s.p.codexHooks, ev.event, ev.name); len(got) != 1 || got[0] != adapters.HookCommand(s.p.install, ev.name) {
			s.t.Fatalf("Codex %s tt entries = %q", ev.event, got)
		}
	}
}

func decodeJSONFile(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return doc
}

// withoutTTHooks removes every tt hook entry, and what that leaves empty,
// from a decoded document, so the rest can be compared with the original.
func withoutTTHooks(doc map[string]any, events []hookEvent) map[string]any {
	hooks, _ := doc["hooks"].(map[string]any)
	for _, ev := range events {
		groups, _ := hooks[ev.event].([]any)
		kept := []any{}
		for _, g := range groups {
			group := g.(map[string]any)
			inner, _ := group["hooks"].([]any)
			rest := []any{}
			for _, h := range inner {
				if command, _ := h.(map[string]any)["command"].(string); !isTTHook(command, ev.name) {
					rest = append(rest, h)
				}
			}
			if len(rest) > 0 {
				group["hooks"] = rest
				kept = append(kept, group)
			}
		}
		if len(kept) > 0 {
			hooks[ev.event] = kept
		} else {
			delete(hooks, ev.event)
		}
	}
	return doc
}

func TestHostSetupFreshHost(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	source := s.artifact("tt-v1")
	out := s.mustRun("--from", source)
	info, err := os.Stat(s.p.install)
	if err != nil || info.Mode().Perm()&0o111 == 0 || s.hash(s.p.install) != s.hash(source) {
		t.Fatalf("installed tt is wrong: %v %v\n%s", info, err, out)
	}
	if exists(s.p.rollback) || exists(s.p.staged) || exists(s.p.rollbackTmp) {
		t.Fatal("a fresh host got a rollback or staging file")
	}
	s.requireCanonicalHooks()
	plist, err := os.ReadFile(s.p.agentPlist)
	if err != nil || !strings.Contains(string(plist), "<string>"+s.p.install+"</string>") || strings.Contains(string(plist), "UserName") {
		t.Fatalf("agent plist: %v\n%s", err, plist)
	}
	if info, _ := os.Stat(s.p.agentPlist); info.Mode().Perm() != 0o600 {
		t.Fatalf("agent plist mode %v", info.Mode())
	}
	calls := s.calls()
	if !hasCall(calls, fmt.Sprintf("bootstrap gui/%d %s", os.Getuid(), s.p.agentPlist)) {
		t.Fatalf("no agent bootstrap in %q", calls)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "sudo ") {
			t.Fatalf("agent mode used sudo: %q", calls)
		}
	}
	for _, want := range []string{"installed  binary", "installed  codex-hooks", "installed  claude-hooks", "installed  relay-service", "current    doctor", "OK relay running", "host setup: ok"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	s.hubMu.Lock()
	defer s.hubMu.Unlock()
	if len(s.hubPaths) == 0 {
		t.Fatal("doctor did not ask the hub")
	}
	for _, p := range s.hubPaths {
		if p != "/v1/whoami" {
			t.Fatalf("host setup asked the hub for %s", p)
		}
	}
}

func TestHostSetupUpdate(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	s.mustRun("--from", v1)
	s.calls()
	out := s.mustRun("--from", v2)
	if s.hash(s.p.install) != s.hash(v2) || s.hash(s.p.rollback) != s.hash(v1) {
		t.Fatalf("after the update tt or tt.previous has the wrong hash:\n%s", out)
	}
	if exists(s.p.staged) || exists(s.p.rollbackTmp) {
		t.Fatal("a staging file remains")
	}
	if !strings.Contains(out, s.hash(v1)) || !strings.Contains(out, s.hash(v2)) || !strings.Contains(out, s.p.rollback) {
		t.Fatalf("output does not name both hashes and the rollback path:\n%s", out)
	}
	if calls := s.calls(); !hasCall(calls, "kickstart -k "+s.agentTarget()) || callIndex(calls, "bootstrap") >= 0 || callIndex(calls, "bootout") >= 0 {
		t.Fatalf("update calls = %q", calls)
	}
}

func TestHostSetupAlreadyCurrent(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	s.mustRun("--from", v1)
	s.mustRun("--from", v2)
	s.calls()
	before := s.tree()
	out := s.mustRun("--from", v2)
	if after := s.tree(); !reflect.DeepEqual(before, after) {
		t.Fatalf("a re-run changed files:\nbefore %v\nafter  %v", before, after)
	}
	if s.hash(s.p.rollback) != s.hash(v1) {
		t.Fatal("a re-run replaced the rollback copy")
	}
	if calls := s.calls(); len(calls) == 0 || !onlyPrint(calls) {
		t.Fatalf("a re-run did more than print: %q", calls)
	}
	for _, step := range []string{"binary", "hub-config", "codex-hooks", "claude-hooks", "relay-service", "doctor"} {
		if !strings.Contains(out, fmt.Sprintf("%-9s  %s", "current", step)) {
			t.Fatalf("step %s is not current:\n%s", step, out)
		}
	}
	// Running the installed binary against itself is current too.
	if out := s.mustRun("--from", s.p.install); !strings.Contains(out, "current    binary") {
		t.Fatalf("installing tt from itself:\n%s", out)
	}
}

const (
	userClaudeSettings = `{
  "model": "opus",
  "big": 12345678901234567890,
  "permissions": {"allow": ["Bash(ls:*)"], "deny": []},
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "say <done> & exit", "timeout": 5}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "guard.sh"}]}]
  }
}
`
	userCodexHooks = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"notify-me"}]}],"PreToolUse":[{"hooks":[{"type":"command","command":"other-tool check"}]}]},"version":1}`
)

func TestHostSetupMergesHooks(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	s.write(s.p.claudeSettings, userClaudeSettings, 0o640)
	s.write(s.p.codexHooks, userCodexHooks, 0o600)
	wantClaude, wantCodex := decodeJSONFile(t, s.p.claudeSettings), decodeJSONFile(t, s.p.codexHooks)
	out := s.mustRun("--from", s.artifact("tt-v1"))
	s.requireCanonicalHooks()
	// The capture status line is the one other key host setup adds.
	wantClaude["statusLine"] = map[string]any{"type": "command", "command": s.p.claudeUsageScript}
	if got := withoutTTHooks(decodeJSONFile(t, s.p.claudeSettings), claudeHookEvents); !reflect.DeepEqual(got, wantClaude) {
		t.Fatalf("Claude settings lost or changed user content:\n got %v\nwant %v", got, wantClaude)
	}
	if got := withoutTTHooks(decodeJSONFile(t, s.p.codexHooks), codexHookEvents); !reflect.DeepEqual(got, wantCodex) {
		t.Fatalf("Codex hooks lost or changed user content:\n got %v\nwant %v", got, wantCodex)
	}
	raw, _ := os.ReadFile(s.p.claudeSettings)
	if !strings.Contains(string(raw), "say <done> & exit") || !strings.Contains(string(raw), "12345678901234567890") {
		t.Fatalf("Claude settings were re-encoded lossily:\n%s", raw)
	}
	if info, _ := os.Stat(s.p.claudeSettings); info.Mode().Perm() != 0o640 {
		t.Fatalf("Claude settings mode changed to %v", info.Mode())
	}
	for path, original := range map[string]string{s.p.claudeSettings: userClaudeSettings, s.p.codexHooks: userCodexHooks} {
		if backup, err := os.ReadFile(path + hostBackupSuffix); err != nil || string(backup) != original {
			t.Fatalf("%s backup: %v\n%s", path, err, backup)
		}
	}
	if !strings.Contains(out, "updated    claude-hooks") || !strings.Contains(out, "updated    codex-hooks") {
		t.Fatalf("hook steps not reported as updated:\n%s", out)
	}
	before := s.tree()
	s.mustRun("--from", s.artifact("tt-v1"))
	if after := s.tree(); !reflect.DeepEqual(before, after) {
		t.Fatalf("a second run changed files:\nbefore %v\nafter  %v", before, after)
	}
}

// The tool-call ledger events: each gets one unmatched tt hook tool group
// beside the user's own matched PreToolUse entry, a tt entry a matcher would
// restrict is moved out of it, every tool entry carries the timeout (one
// installed without it, or with another, is upgraded in place), the four
// older hooks get no timeout, and a second run changes nothing.
func TestHostSetupInstallsToolHooks(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	s.write(s.p.claudeSettings, `{"hooks":{
		"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"guard.sh"},{"type":"command","command":"/old/tt hook tool"}]}],
		"PostToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"tt hook tool"}]}],
		"PostToolUseFailure":[{"note":"mine","hooks":[{"type":"command","command":"`+adapters.HookCommand(s.p.install, "tool")+`","async":false},{"type":"command","command":"after.sh","timeout":60}]}],
		"Stop":[{"hooks":[{"type":"command","command":"`+adapters.HookCommand(s.p.install, "stop")+`"}]}]
	}}`, 0o600)
	out := s.mustRun("--from", s.artifact("tt-v1"))
	s.requireCanonicalHooks()
	tool := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, "tool"), "timeout": json.Number("5")}}}
	handoff := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, "handoff"), "timeout": json.Number("5")}}}
	plain := func(name string) []any {
		return []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, name)}}}}
	}
	hooks := decodeJSONFile(t, s.p.claudeSettings)["hooks"].(map[string]any)
	for event, want := range map[string][]any{
		"PreToolUse":  {map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{"type": "command", "command": "guard.sh"}}}, tool},
		"PostToolUse": {tool},
		"PostToolUseFailure": {map[string]any{"note": "mine", "hooks": []any{
			map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, "tool"), "async": false, "timeout": json.Number("5")},
			map[string]any{"type": "command", "command": "after.sh", "timeout": json.Number("60")}}}},
		"SessionStart":     append(plain("session-start"), handoff),
		"PreCompact":       {handoff},
		"SessionEnd":       {handoff},
		"UserPromptSubmit": plain("prompt"),
		"Stop":             plain("stop"),
		"Notification":     plain("notification"),
	} {
		if got := hooks[event]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s after setup:\n got %v\nwant %v", event, got, want)
		}
	}
	// SessionStart carries two tt hooks, so the events are one fewer.
	if len(hooks) != len(claudeHookEvents)-1 {
		t.Errorf("settings wire %d events; want %d", len(hooks), len(claudeHookEvents)-1)
	}
	if !strings.Contains(out, "updated    claude-hooks") {
		t.Fatalf("tool hooks not reported as updated:\n%s", out)
	}
	before := s.tree()
	if out := s.mustRun("--from", s.artifact("tt-v1")); !strings.Contains(out, "current    claude-hooks") {
		t.Fatalf("a second run did not report the hooks current:\n%s", out)
	}
	if after := s.tree(); !reflect.DeepEqual(before, after) {
		t.Fatalf("a second run changed files:\nbefore %v\nafter  %v", before, after)
	}
}

func TestHostSetupHookStaleEntries(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	s.write(s.p.codexHooks, `{"hooks":{"Stop":[
		{"note":"keep me","hooks":[{"type":"command","command":"tt hook stop","timeout":7},{"type":"command","command":"user-sibling"}]},
		{"hooks":[{"type":"command","command":"/old/place/tt hook stop"}]},
		{"matcher":"x","hooks":[{"type":"command","command":"/elsewhere/tt hook stop"},{"type":"command","command":"matcher-sibling"}]}
	]}}`, 0o600)
	// Claude: the only tt Stop entry sits in a matcher group, so it does not count.
	s.write(s.p.claudeSettings, `{"hooks":{"Stop":[{"matcher":"m","hooks":[{"type":"command","command":"tt hook stop"}]}]}}`, 0o600)
	out := s.mustRun("--from", s.artifact("tt-v1"))
	s.requireCanonicalHooks()
	canonical := adapters.HookCommand(s.p.install, "stop")
	want := map[string]any{"hooks": map[string]any{"Stop": []any{
		map[string]any{"note": "keep me", "hooks": []any{
			map[string]any{"type": "command", "command": canonical, "timeout": json.Number("7")},
			map[string]any{"type": "command", "command": "user-sibling"}}},
		map[string]any{"matcher": "x", "hooks": []any{map[string]any{"type": "command", "command": "matcher-sibling"}}},
	}, "UserPromptSubmit": []any{
		map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, "prompt")}}},
	}, "PreToolUse": []any{
		map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, "tool-deny"), "timeout": json.Number("5")}}},
	}}}
	if got := decodeJSONFile(t, s.p.codexHooks); !reflect.DeepEqual(got, want) {
		t.Fatalf("Codex hooks after stale entries:\n got %v\nwant %v", got, want)
	}
	stop := decodeJSONFile(t, s.p.claudeSettings)["hooks"].(map[string]any)["Stop"].([]any)
	if len(stop) != 1 || !reflect.DeepEqual(stop[0], map[string]any{"hooks": []any{map[string]any{"type": "command", "command": canonical}}}) {
		t.Fatalf("Claude Stop after a matcher-only tt entry = %v", stop)
	}
	if !strings.Contains(out, "updated    codex-hooks") {
		t.Fatalf("stale Codex entries not reported as updated:\n%s", out)
	}
	if !codexStopHookInstalled() {
		t.Fatal("the canonical Codex hook is not recognised")
	}
}

func TestHostSetupHookRejects(t *testing.T) {
	for _, c := range []struct{ name, content, want string }{
		{"invalid JSON", `{"hooks": {`, "not valid JSON"},
		{"trailing content", `{"hooks": {}} {"more": 1}`, "trailing content"},
		{"top level array", `[{"hooks": {}}]`, "top level is not a JSON object"},
		{"hooks a string", `{"hooks": "none"}`, "hooks is not an object"},
		{"event an object", `{"hooks": {"Stop": {"hooks": []}}}`, "hooks.Stop is not an array"},
		{"group a string", `{"hooks": {"Stop": ["tt hook stop"]}}`, "hooks.Stop[0] is not an object"},
		{"inner hooks an object", `{"hooks": {"Stop": [{"hooks": {}}]}}`, "hooks.Stop[0].hooks is not an array"},
		{"command a number", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": 7}]}]}}`, "hooks.Stop[0].hooks[0].command is not a string"},
	} {
		for _, runtime := range []string{"codex", "claude"} {
			t.Run(c.name+"/"+runtime, func(t *testing.T) {
				s := newHostSandbox(t, "home")
				s.holdRelayLock()
				path := s.p.codexHooks
				if runtime == "claude" {
					path = s.p.claudeSettings
				}
				s.write(path, c.content, 0o600)
				before := s.tree()[path]
				out, code := s.run("--from", s.artifact("tt-v1"))
				if code != 1 || !strings.Contains(out, c.want) || !strings.Contains(out, "failed     "+runtime+"-hooks") {
					t.Fatalf("exit %d:\n%s", code, out)
				}
				if raw, _ := os.ReadFile(path); string(raw) != c.content || s.tree()[path] != before {
					t.Fatalf("the rejected file was changed: %s", raw)
				}
				if exists(path+hostBackupSuffix) || exists(path+".tmp") {
					t.Fatal("a rejected file got a backup or temporary file")
				}
				if runtime == "codex" { // tt hooks codex --install is as strict
					if _, err := captureStdout(t, func() error { return installCodexStopHook("/usr/local/bin/tt") }); err == nil || !strings.Contains(err.Error(), c.want) {
						t.Fatalf("tt hooks codex --install accepted it: %v", err)
					}
					if raw, _ := os.ReadFile(path); string(raw) != c.content || exists(path+hostBackupSuffix) {
						t.Fatal("tt hooks codex --install changed a rejected file")
					}
				}
			})
		}
	}
}

func TestHostSetupHookSymlink(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	target := s.write(filepath.Join(s.root, "dotfiles", "claude-settings.json"), userClaudeSettings, 0o600)
	if err := os.MkdirAll(filepath.Dir(s.p.claudeSettings), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, s.p.claudeSettings); err != nil {
		t.Fatal(err)
	}
	var report hostReport
	out, _ := s.run("--check", "--json", "--from", s.artifact("tt-v1"))
	if err := json.Unmarshal([]byte(out[:strings.LastIndex(out, "}")+1]), &report); err != nil || report.Paths["claudeSettings"] != target {
		t.Fatalf("--check --json does not report the resolved link target: %v\n%s", err, out)
	}
	s.mustRun("--from", s.artifact("tt-v1"))
	if info, err := os.Lstat(s.p.claudeSettings); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("settings.json is no longer a symlink: %v", err)
	}
	if got := ttCommands(t, target, "Stop", "stop"); len(got) != 1 {
		t.Fatalf("the link target was not updated: %q", got)
	}
	if backup, err := os.ReadFile(target + hostBackupSuffix); err != nil || string(backup) != userClaudeSettings {
		t.Fatalf("no backup beside the link target: %v", err)
	}

	// A dangling link fails without writing anything.
	if err := os.Remove(s.p.codexHooks); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(s.root, "dotfiles", "missing.json")
	if err := os.Symlink(missing, s.p.codexHooks); err != nil {
		t.Fatal(err)
	}
	before := s.tree()
	out, code := s.run("--from", s.artifact("tt-v1"))
	if code != 1 || !strings.Contains(out, "failed     codex-hooks") || !strings.Contains(out, "target does not exist") {
		t.Fatalf("dangling link: exit %d\n%s", code, out)
	}
	if exists(missing) || !reflect.DeepEqual(before, s.tree()) {
		t.Fatal("a dangling link was written through")
	}
}

func TestHostSetupHomeWithSpaces(t *testing.T) {
	s := newHostSandbox(t, "ho me's")
	s.holdRelayLock()
	s.mustRun("--from", s.artifact("tt-v1"))
	s.requireCanonicalHooks()
	for _, ev := range claudeHookEvents {
		command := ttCommands(t, s.p.claudeSettings, ev.event, ev.name)[0]
		if !strings.HasPrefix(command, "'") {
			t.Fatalf("command is not quoted: %s", command)
		}
		mark := filepath.Join(s.root, "mark-"+ev.name)
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env = []string{"TT_MARK=" + mark, "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -c %s: %v\n%s", command, err, out)
		}
		if got, _ := os.ReadFile(mark); string(got) != "hook "+ev.name {
			t.Fatalf("sh -c %s ran the installed tt with %q", command, got)
		}
	}
	if !codexStopHookInstalled() {
		t.Fatal("a quoted Codex hook is not recognised")
	}
	plist, _ := os.ReadFile(s.p.agentPlist)
	if !strings.Contains(string(plist), "<string>"+strings.ReplaceAll(s.p.install, "'", "&#39;")+"</string>") {
		t.Fatalf("plist does not carry the escaped install path:\n%s", plist)
	}
	s.calls()
	before := s.tree()
	out := s.mustRun("--from", s.artifact("tt-v1"))
	if !reflect.DeepEqual(before, s.tree()) || !onlyPrint(s.calls()) {
		t.Fatalf("a re-run in a home with spaces was not a no-op:\n%s", out)
	}
}

func TestHostSetupCheck(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	before := s.tree()
	out, code := s.run("--check", "--from", v1)
	if code != 1 {
		t.Fatalf("--check on a fresh home exited %d:\n%s", code, out)
	}
	for _, step := range []string{"binary", "codex-hooks", "claude-hooks", "relay-service"} {
		if !strings.Contains(out, "missing    "+step) {
			t.Fatalf("fresh --check does not list %s as missing:\n%s", step, out)
		}
	}
	if !reflect.DeepEqual(before, s.tree()) || exists(s.home) {
		t.Fatal("--check changed a fresh home")
	}
	if calls := s.calls(); len(calls) == 0 || !onlyPrint(calls) {
		t.Fatalf("fresh --check calls = %q", calls)
	}

	s.mustRun("--from", v1)
	// An outdated host: a new binary and a hook that lost its absolute path.
	s.write(s.p.codexHooks, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"tt hook stop"}]}]}}`, 0o600)
	s.calls()
	before = s.tree()
	out, code = s.run("--check", "--from", v2)
	if code != 1 || !strings.Contains(out, "outdated   binary") || !strings.Contains(out, "outdated   codex-hooks") || !strings.Contains(out, "current    claude-hooks") || !strings.Contains(out, "current    relay-service") {
		t.Fatalf("--check on an outdated home exited %d:\n%s", code, out)
	}
	if !reflect.DeepEqual(before, s.tree()) {
		t.Fatal("--check changed an outdated home")
	}
	if calls := s.calls(); len(calls) == 0 || !onlyPrint(calls) {
		t.Fatalf("outdated --check calls = %q", calls)
	}

	s.mustRun("--from", v2)
	s.calls()
	before = s.tree()
	if out, code := s.run("--check", "--from", v2); code != 0 || !strings.Contains(out, "host check: ok") {
		t.Fatalf("--check on a current home exited %d:\n%s", code, out)
	}
	if !reflect.DeepEqual(before, s.tree()) || !onlyPrint(s.calls()) {
		t.Fatal("--check changed a current home")
	}

	for _, args := range [][]string{{"--check", "--rollback"}, {"--service", "cron"}, {"extra"}, {"--bogus"}, {"--rollback", "--from", v1}} {
		if out, code := s.run(args...); code != 2 {
			t.Fatalf("%v exited %d:\n%s", args, code, out)
		}
	}
	if err := cmdHost([]string{"teardown"}); err == nil || !strings.Contains(err.Error(), "usage: tt host setup") {
		t.Fatalf("tt host teardown: %v", err)
	}
}

func TestHostSetupService(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1 := s.artifact("tt-v1")
	s.mustRun("--from", v1)
	s.calls()
	launchctl, agent, daemon := hostSetupLaunchctl, s.agentTarget(), "system/"+hostRelayLabel

	out := s.mustRun("--from", v1, "--service", "daemon")
	calls := s.calls()
	bootout, install, bootstrap := callIndex(calls, "bootout "+agent), callIndex(calls, "sudo install -o root -g wheel -m 0644 "), callIndex(calls, "sudo "+launchctl+" bootstrap system "+s.p.daemonPlist)
	if bootout < 0 || install < bootout || bootstrap < install || callIndex(calls[bootout+1:], "print "+agent) != 0 {
		t.Fatalf("switch to daemon calls = %q", calls)
	}
	if exists(s.p.agentPlist) {
		t.Fatal("the agent plist remains after switching to the daemon")
	}
	plist, err := os.ReadFile(s.p.daemonPlist)
	if err != nil || !strings.Contains(string(plist), "<key>UserName</key>") || !strings.Contains(string(plist), "<key>HOME</key>") {
		t.Fatalf("daemon plist: %v\n%s", err, plist)
	}
	if !strings.Contains(out, "relay-service") || !strings.Contains(out, "daemon relay installed") {
		t.Fatalf("output:\n%s", out)
	}

	// With no flag the installed mode is kept.
	if out := s.mustRun("--from", v1); !strings.Contains(out, "current    relay-service  daemon relay") || !onlyPrint(s.calls()) {
		t.Fatalf("a re-run did not keep the daemon:\n%s", out)
	}
	// A daemon restart goes through sudo.
	s.mustRun("--from", s.artifact("tt-v2"))
	if calls := s.calls(); !hasCall(calls, "sudo "+launchctl+" kickstart -k "+daemon) {
		t.Fatalf("daemon update calls = %q", calls)
	}

	s.mustRun("--from", s.artifact("tt-v2"), "--service", "agent")
	calls = s.calls()
	bootout, remove, bootstrap := callIndex(calls, "sudo "+launchctl+" bootout "+daemon), callIndex(calls, "sudo rm -f "+s.p.daemonPlist), callIndex(calls, fmt.Sprintf("bootstrap gui/%d %s", os.Getuid(), s.p.agentPlist))
	if bootout < 0 || remove < bootout || bootstrap < remove {
		t.Fatalf("switch back to agent calls = %q", calls)
	}
	if exists(s.p.daemonPlist) || !exists(s.p.agentPlist) {
		t.Fatal("after switching back the plists are wrong")
	}
}

func TestHostSetupServiceFailures(t *testing.T) {
	type sandbox = *hostSandbox
	agentUp := func(t *testing.T) (sandbox, string) {
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		v1 := s.artifact("tt-v1")
		s.mustRun("--from", v1)
		s.calls()
		return s, v1
	}
	t.Run("bootout fails while the service is still leaving", func(t *testing.T) {
		s, v1 := agentUp(t)
		s.state("bootout-mode", "fail-slow")
		hostSetupStopWait = time.Hour // ends when the service is gone, however slow the host
		out := s.mustRun("--from", v1, "--service", "daemon")
		calls := s.calls()
		bootout, bootstrap := callIndex(calls, "bootout "+s.agentTarget()), callIndex(calls, "sudo "+hostSetupLaunchctl+" bootstrap system")
		if bootout < 0 || bootstrap < bootout+3 || !onlyPrint(calls[bootout+1:bootout+4]) || !exists(s.p.daemonPlist) || exists(s.p.agentPlist) {
			t.Fatalf("the switch did not wait for the boot-out to finish: %q\n%s", calls, out)
		}
	})
	t.Run("bootout fails but the service is already absent", func(t *testing.T) {
		s, v1 := agentUp(t)
		s.state("bootout-mode", "fail-absent")
		out := s.mustRun("--from", v1, "--service", "daemon")
		if !exists(s.p.daemonPlist) || exists(s.p.agentPlist) || callIndex(s.calls(), "sudo "+hostSetupLaunchctl+" bootstrap system") < 0 {
			t.Fatalf("the daemon was not installed:\n%s", out)
		}
	})
	for _, mode := range []string{"fail-loaded", "stuck"} {
		t.Run("bootout "+mode+" leaves the service loaded", func(t *testing.T) {
			s, v1 := agentUp(t)
			s.state("bootout-mode", mode)
			out, code := s.run("--from", v1, "--service", "daemon")
			calls := s.calls()
			if code != 1 || !strings.Contains(out, "failed     relay-service") || !strings.Contains(out, "still loaded") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
			if exists(s.p.daemonPlist) || !exists(s.p.agentPlist) || callIndex(calls, "bootstrap") >= 0 || callIndex(calls, "sudo "+hostSetupLaunchctl+" bootstrap") >= 0 || callIndex(calls, "sudo install") >= 0 {
				t.Fatalf("a new service was written or started: %q", calls)
			}
		})
	}
	t.Run("sudo refuses to remove the daemon", func(t *testing.T) {
		s, v1 := agentUp(t)
		s.mustRun("--from", v1, "--service", "daemon")
		s.calls()
		s.state("sudo-refuse", "rm")
		out, code := s.run("--from", v1, "--service", "agent")
		calls := s.calls()
		if code != 1 || !strings.Contains(out, "failed     relay-service") || !strings.Contains(out, "agent relay was not started") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if exists(s.p.agentPlist) || callIndex(calls, "bootstrap") >= 0 {
			t.Fatalf("the agent was started: %q", calls)
		}
	})
	t.Run("sudo refuses to boot out the daemon", func(t *testing.T) {
		s, v1 := agentUp(t)
		s.mustRun("--from", v1, "--service", "daemon")
		s.calls()
		s.state("sudo-refuse", hostSetupLaunchctl)
		out, code := s.run("--from", v1, "--service", "agent")
		if calls := s.calls(); code != 1 || exists(s.p.agentPlist) || !exists(s.p.daemonPlist) || callIndex(calls, "bootstrap") >= 0 {
			t.Fatalf("exit %d, calls %q:\n%s", code, calls, out)
		}
	})
	t.Run("probe returns an unexpected code", func(t *testing.T) {
		s, v1 := agentUp(t)
		s.state("print-exit", "5")
		out, code := s.run("--from", v1)
		if calls := s.calls(); code != 1 || !strings.Contains(out, "state is unknown") || !onlyPrint(calls) {
			t.Fatalf("exit %d, calls %q:\n%s", code, calls, out)
		}
		if out, code := s.run("--check", "--from", v1); code != 1 || !strings.Contains(out, "failed     relay-service") {
			t.Fatalf("--check exit %d:\n%s", code, out)
		}
	})
	t.Run("launchctl cannot run", func(t *testing.T) {
		s, v1 := agentUp(t)
		hostSetupLaunchctl = filepath.Join(s.root, "fake", "absent-launchctl")
		if out, code := s.run("--from", v1); code != 1 || !strings.Contains(out, "did not run") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
	})
	t.Run("both services loaded at the end", func(t *testing.T) {
		s, v1 := agentUp(t)
		s.state("bootstrap-also-loads", s.agentTarget())
		out, code := s.run("--from", v1, "--service", "daemon")
		if code != 1 || !strings.Contains(out, "failed     relay-service") || !strings.Contains(out, "both the agent and the daemon relay are loaded") {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		s.calls()
		for _, args := range [][]string{{"--check", "--from", v1, "--service", "daemon"}, {"--check", "--from", v1}} {
			out, code = s.run(args...)
			if code != 1 || !strings.Contains(out, "conflict   relay-service") || !onlyPrint(s.calls()) {
				t.Fatalf("%v exit %d:\n%s", args, code, out)
			}
		}
	})
	t.Run("not macOS", func(t *testing.T) {
		s, v1 := agentUp(t)
		hostSetupGOOS = "linux"
		if out := s.mustRun("--from", v1); !strings.Contains(out, "current    relay-service  not macOS") || len(s.calls()) != 0 {
			t.Fatalf("output:\n%s", out)
		}
	})
}

// a12 of the session handoff: setup adds tt hook handoff to SessionStart,
// PreCompact and SessionEnd with the timeout; tt hook session-start stays on
// SessionStart with none; the user's own entries on those events are kept; a
// handoff entry installed without the timeout, under a matcher or twice is
// brought to one unmatched entry; a second run changes nothing; handoff.json
// is never created; and a rollback leaves the settings file as it was.
func TestHostSetupInstallsHandoffHooks(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	t.Setenv("TAILTERM_HANDOFF_CONFIG", "")
	t.Setenv("TAILTERM_HANDOFF_DIR", "")
	s.write(s.p.claudeSettings, `{"hooks":{
		"SessionStart":[{"hooks":[{"type":"command","command":"mine-start.sh"}]},{"matcher":"startup","hooks":[{"type":"command","command":"tt hook handoff"}]}],
		"PreCompact":[{"matcher":"manual","hooks":[{"type":"command","command":"mine-compact.sh","timeout":30}]},{"hooks":[{"type":"command","command":"/old/tt hook handoff"}]},{"hooks":[{"type":"command","command":"/old/tt hook handoff","timeout":60}]}],
		"SessionEnd":[{"hooks":[{"type":"command","command":"mine-end.sh"}]}]
	}}`, 0o600)
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	s.mustRun("--from", v1)
	s.requireCanonicalHooks()
	entry := func(name string, timeout bool) map[string]any {
		e := map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, name)}
		if timeout {
			e["timeout"] = json.Number("5")
		}
		return e
	}
	hooks := decodeJSONFile(t, s.p.claudeSettings)["hooks"].(map[string]any)
	for event, want := range map[string][]any{
		"SessionStart": {
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "mine-start.sh"}}},
			map[string]any{"hooks": []any{entry("session-start", false)}},
			map[string]any{"hooks": []any{entry("handoff", true)}}},
		"PreCompact": {
			map[string]any{"matcher": "manual", "hooks": []any{map[string]any{"type": "command", "command": "mine-compact.sh", "timeout": json.Number("30")}}},
			map[string]any{"hooks": []any{entry("handoff", true)}}},
		"SessionEnd": {
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "mine-end.sh"}}},
			map[string]any{"hooks": []any{entry("handoff", true)}}},
	} {
		if got := hooks[event]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s after setup:\n got %v\nwant %v", event, got, want)
		}
	}
	// The timeout is on the handoff entry only: no session-start entry has one.
	for _, g := range hooks["SessionStart"].([]any) {
		for _, h := range g.(map[string]any)["hooks"].([]any) {
			hook := h.(map[string]any)
			if _, timed := hook["timeout"]; timed != strings.HasSuffix(hook["command"].(string), " hook handoff") {
				t.Errorf("SessionStart entry has the wrong timeout: %v", hook)
			}
		}
	}
	before := s.tree()
	s.mustRun("--from", v1)
	if after := s.tree(); !reflect.DeepEqual(before, after) {
		t.Fatalf("a second run changed files:\nbefore %v\nafter  %v", before, after)
	}
	s.mustRun("--from", v2)
	settings := s.hash(s.p.claudeSettings)
	if out := s.mustRun("--rollback"); s.hash(s.p.claudeSettings) != settings || !strings.Contains(out, "host rollback: ok") {
		t.Fatalf("rollback changed the settings file:\n%s", out)
	}
	for path := range s.tree() {
		if strings.Contains(path, "handoff") {
			t.Errorf("host setup created %s", path)
		}
	}
	if exists(filepath.Join(s.home, ".config", "tailterm", "handoff.json")) || exists(filepath.Join(s.home, ".local", "state", "tailterm", "handoff")) {
		t.Error("host setup created the handoff setting or state")
	}
}

func TestHostSetupRollback(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	s.mustRun("--from", v1)
	s.mustRun("--from", v2)
	hooks := s.hash(s.p.claudeSettings)
	s.calls()
	out := s.mustRun("--rollback")
	if s.hash(s.p.install) != s.hash(v1) || s.hash(s.p.rollback) != s.hash(v2) || exists(s.p.staged) || exists(s.p.rollbackTmp) {
		t.Fatalf("rollback left the wrong binaries:\n%s", out)
	}
	if info, _ := os.Stat(s.p.install); info.Mode().Perm()&0o111 == 0 {
		t.Fatal("the restored tt is not executable")
	}
	if calls := s.calls(); !hasCall(calls, "kickstart -k "+s.agentTarget()) || callIndex(calls, "bootstrap") >= 0 || callIndex(calls, "bootout") >= 0 {
		t.Fatalf("rollback calls = %q", calls)
	}
	if s.hash(s.p.claudeSettings) != hooks || !strings.Contains(out, "host rollback: ok") {
		t.Fatalf("rollback touched hooks or did not report ok:\n%s", out)
	}
	// A second rollback undoes the first.
	s.mustRun("--rollback")
	if s.hash(s.p.install) != s.hash(v2) || s.hash(s.p.rollback) != s.hash(v1) {
		t.Fatal("a second rollback did not undo the first")
	}

	// No rollback copy: nothing changes and nothing restarts.
	if err := os.Remove(s.p.rollback); err != nil {
		t.Fatal(err)
	}
	s.calls()
	before := s.tree()
	out, code := s.run("--rollback")
	if code != 1 || !strings.Contains(out, "no rollback copy at "+s.p.rollback) {
		t.Fatalf("rollback with no copy exited %d:\n%s", code, out)
	}
	if calls := s.calls(); !reflect.DeepEqual(before, s.tree()) || len(calls) != 0 {
		t.Fatalf("rollback with no copy changed something: %q", calls)
	}
}

func TestDoctorChecks(t *testing.T) {
	s := newHostSandbox(t, "home")
	release := s.holdRelayLock()
	e := readEnv()
	out, err := captureStdout(t, func() error { return cmdDoctor(e) })
	if err != nil {
		t.Fatalf("doctor with a hub and a running relay: %v\n%s", err, out)
	}
	for _, want := range []string{"OK tmux 3.05", "Installed runtimes: claude, codex", "OK hub reachable", "OK relay running"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output lacks %q:\n%s", want, out)
		}
	}
	release()
	out, err = captureStdout(t, func() error { return cmdDoctor(e) })
	if doctorExitCode(err) != 1 || !strings.Contains(err.Error(), "failed: relay") {
		t.Fatalf("doctor with the lock free: %v", err)
	}
	for _, want := range []string{"OK tmux 3.05", "Installed runtimes: claude, codex", "OK hub reachable", "FAIL relay"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output lacks %q:\n%s", want, out)
		}
	}
	// Every check still runs when the first ones fail.
	spawn.Tmux = filepath.Join(s.root, "fake", "no-tmux")
	e.hub = "http://127.0.0.1:1"
	out, err = captureStdout(t, func() error { return cmdDoctor(e) })
	if doctorExitCode(err) != 1 || !strings.Contains(err.Error(), "failed: tmux, hub, relay") {
		t.Fatalf("doctor with everything down: %v", err)
	}
	for _, want := range []string{"FAIL tmux", "Installed runtimes", "FAIL hub", "FAIL relay"} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output lacks %q:\n%s", want, out)
		}
	}
	// Host setup reports the same failure and exits 1 with the steps current.
	spawn.Tmux = filepath.Join(s.root, "fake", "tmux")
	v1 := s.artifact("tt-v1")
	if out, code := s.run("--from", v1); code != 1 || !strings.Contains(out, "failed     doctor") || !strings.Contains(out, "failed: relay") || !strings.Contains(out, "installed  binary") {
		t.Fatalf("host setup with the relay down exited %d:\n%s", code, out)
	}
}

// productionHubDeadline gives writeStatus its real 5 s per try for the rest
// of the test, instead of the package's raised test floor.
func productionHubDeadline(t *testing.T) {
	previous := minCommandTimeout
	minCommandTimeout = productionMinCommandTimeout
	t.Cleanup(func() { minCommandTimeout = previous })
}

// doctorHub is a fake hub for the doctor's hub check. Each whoami or agent
// read is numbered from 1; answer decides what that read gets. "hang" holds
// the read until the caller gives up, so it costs writeStatus's full 5 s.
type doctorHub struct {
	url   string
	mu    sync.Mutex
	paths []string
}

func newDoctorHub(t *testing.T, answer func(path string, n int) string) *doctorHub {
	t.Helper()
	h := &doctorHub{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.paths = append(h.paths, r.URL.Path)
		n := 0
		for _, p := range h.paths {
			if p == r.URL.Path {
				n++
			}
		}
		h.mu.Unlock()
		switch answer(r.URL.Path, n) {
		case "hang":
			<-r.Context().Done()
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"unauthorized"}`)
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"boom"}`)
		case "busy":
			// The hub's admission gate, as hub/internal/server sends it.
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"this caller already has 4 hub requests in flight or waiting; run hub reads one at a time","code":"caller-busy"}`)
		case "single-read-loop":
			// A 429 with another code, which is not a request to retry.
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":"too many single-message reads from one caller","code":"single-read-loop"}`)
		case "whoami":
			fmt.Fprint(w, `{"node":"sandbox","user":"tester"}`)
		case "agent":
			fmt.Fprint(w, `{"id":"agt_doctor","name":"doctor","status":"running","unread":2}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	h.url = server.URL
	t.Setenv(spawn.EnvHub, server.URL)
	return h
}

func (h *doctorHub) count(path string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, p := range h.paths {
		if p == path {
			n++
		}
	}
	return n
}

// The doctor's hub check gives a slow hub more tries inside a bounded window
// before it fails: host setup, its rollback and tt doctor share the rule.
func TestDoctorHubRetry(t *testing.T) {
	const whoami = "/v1/whoami"
	t.Run("slow on the first try", func(t *testing.T) {
		productionHubDeadline(t)
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		// whoami 1 (setup v1, try 1) and 4 (the rollback, try 1) hang.
		hub := newDoctorHub(t, func(path string, n int) string {
			if path == whoami && (n == 1 || n == 4) {
				return "hang"
			}
			return "whoami"
		})
		out, code := s.run("--from", s.artifact("tt-v1"))
		if code != 0 || !strings.Contains(out, "current    doctor") || !strings.Contains(out, "OK hub reachable (slow: answered on try 2 after ") {
			t.Fatalf("host setup with a hub slow once exited %d:\n%s", code, out)
		}
		if got := hub.count(whoami); got != 2 {
			t.Fatalf("whoami calls after setup = %d, want 2", got)
		}
		if n := strings.Count(out, "hub      "+hub.url); n != 1 {
			t.Fatalf("status lines printed %d times, want once (the answering try only):\n%s", n, out)
		}
		if strings.Contains(out, "FAIL hub") {
			t.Fatalf("a hub that answered on a retry reported a failure:\n%s", out)
		}
		// The rollback's doctor step follows the same rule.
		if out := s.mustRun("--from", s.artifact("tt-v2")); !strings.Contains(out, "OK hub reachable\n") {
			t.Fatalf("a quick hub was not reported plainly:\n%s", out)
		}
		out, code = s.run("--rollback")
		if code != 0 || !strings.Contains(out, "host rollback: ok") || !strings.Contains(out, "OK hub reachable (slow: answered on try 2 after ") {
			t.Fatalf("rollback with a hub slow once exited %d:\n%s", code, out)
		}
		if got := hub.count(whoami); got != 5 {
			t.Fatalf("whoami calls = %d, want 5", got)
		}
	})
	t.Run("hangs on every try", func(t *testing.T) {
		productionHubDeadline(t)
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		hub := newDoctorHub(t, func(string, int) string { return "hang" })
		// Each hung try costs writeStatus's own 5 s; a 6 s window starts a
		// second try at about 5 s and no third one after it.
		doctorHubWindow = 6 * time.Second
		start := time.Now()
		out, code := s.run("--from", s.artifact("tt-v1"))
		took := time.Since(start)
		if code != 1 || !strings.Contains(out, "failed     doctor") || !strings.Contains(out, "failed: hub") || !strings.Contains(out, "FAIL hub: ") || !strings.Contains(out, "deadline exceeded") {
			t.Fatalf("host setup with a hung hub exited %d:\n%s", code, out)
		}
		if got := hub.count(whoami); got != 2 {
			t.Fatalf("whoami calls = %d, want 2 (the window stops a third)", got)
		}
		if bound := doctorHubWindow + 5*time.Second + 2*time.Second; took > bound {
			t.Fatalf("host setup took %v, more than the window plus one try (%v)", took, bound)
		}
		if n := strings.Count(out, "hub      "+hub.url); n != 1 || strings.Count(out, "FAIL hub") != 1 {
			t.Fatalf("want one set of status lines and one FAIL hub:\n%s", out)
		}
	})
	t.Run("at most three tries", func(t *testing.T) {
		newHostSandbox(t, "home")
		hub := newDoctorHub(t, func(string, int) string { return "500" })
		out, err := captureStdout(t, func() error { return cmdDoctor(readEnv()) })
		if doctorExitCode(err) != 1 || !strings.Contains(err.Error(), "failed: hub") || !strings.Contains(out, "FAIL hub: hub unreachable: hub: 500 boom") {
			t.Fatalf("doctor with a failing hub: %v\n%s", err, out)
		}
		if got := hub.count(whoami); got != 3 {
			t.Fatalf("whoami calls = %d, want 3", got)
		}
	})
	// A 4xx is a wrong URL or token, or a refusal that a retry cannot fix;
	// that includes a 429 whose code is not caller-busy.
	for _, c := range []struct{ answer, fail string }{
		{"401", "FAIL hub: hub unreachable: hub: 401 unauthorized"},
		{"single-read-loop", "FAIL hub: hub unreachable: hub: 429 too many single-message reads from one caller"},
	} {
		t.Run("a 4xx fails with no retry: "+c.answer, func(t *testing.T) {
			newHostSandbox(t, "home")
			hub := newDoctorHub(t, func(string, int) string { return c.answer })
			out, err := captureStdout(t, func() error { return cmdDoctor(readEnv()) })
			if doctorExitCode(err) != 1 || !strings.Contains(err.Error(), "failed: hub") || !strings.Contains(out, c.fail) {
				t.Fatalf("doctor with a %s hub: %v\n%s", c.answer, err, out)
			}
			if got := hub.count(whoami); got != 1 {
				t.Fatalf("whoami calls = %d, want 1 (no retry on a 4xx)", got)
			}
		})
	}
	// The hub's 429 caller-busy answer asks for a retry after 1 s, so it is a
	// failed try like a slow answer, not a client error.
	t.Run("caller-busy once", func(t *testing.T) {
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		// The production pause (2 s), which is longer than the 1 s the hub
		// asks for.
		doctorHubBackoff = 2 * time.Second
		hub := newDoctorHub(t, func(path string, n int) string {
			if path == whoami && n == 1 {
				return "busy"
			}
			return "whoami"
		})
		start := time.Now()
		out, code := s.run("--from", s.artifact("tt-v1"))
		took := time.Since(start)
		if code != 0 || !strings.Contains(out, "current    doctor") || !strings.Contains(out, "OK hub reachable (slow: answered on try 2 after ") || strings.Contains(out, "FAIL hub") {
			t.Fatalf("host setup with a hub busy once exited %d:\n%s", code, out)
		}
		if got := hub.count(whoami); got != 2 {
			t.Fatalf("whoami calls = %d, want 2", got)
		}
		if took < doctorHubBackoff {
			t.Fatalf("host setup took %v, less than the %v pause before the retry", took, doctorHubBackoff)
		}
		if n := strings.Count(out, "hub      "+hub.url); n != 1 {
			t.Fatalf("status lines printed %d times, want once (the answering try only):\n%s", n, out)
		}
	})
	t.Run("caller-busy on every try", func(t *testing.T) {
		newHostSandbox(t, "home")
		hub := newDoctorHub(t, func(string, int) string { return "busy" })
		out, err := captureStdout(t, func() error { return cmdDoctor(readEnv()) })
		if doctorExitCode(err) != 1 || !strings.Contains(err.Error(), "failed: hub") || !strings.Contains(out, "FAIL hub: hub unreachable: hub: 429 this caller already has 4 hub requests in flight or waiting") {
			t.Fatalf("doctor with a hub busy on every try: %v\n%s", err, out)
		}
		if got := hub.count(whoami); got != doctorHubTries {
			t.Fatalf("whoami calls = %d, want %d (busy is retried up to the bound)", got, doctorHubTries)
		}
		if strings.Count(out, "FAIL hub") != 1 || strings.Contains(out, "OK hub") {
			t.Fatalf("want one FAIL hub and no OK hub:\n%s", out)
		}
	})
	t.Run("agent read hangs once", func(t *testing.T) {
		productionHubDeadline(t)
		// rel_c50abf69b93742ae: whoami answered, the agent read on the same
		// 5 s context did not, and the release rolled back.
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		const agentPath = "/v1/tasks/tsk_doctor/agents/agt_doctor"
		hub := newDoctorHub(t, func(path string, n int) string {
			switch {
			case path == whoami:
				return "whoami"
			case path == agentPath && n == 1:
				return "hang"
			case path == agentPath:
				return "agent"
			}
			return ""
		})
		t.Setenv(spawn.EnvTask, "tsk_doctor")
		t.Setenv(spawn.EnvAgent, "agt_doctor")
		out, code := s.run("--from", s.artifact("tt-v1"))
		if code != 0 || !strings.Contains(out, "current    doctor") || !strings.Contains(out, "OK hub reachable (slow: answered on try 2 after ") || !strings.Contains(out, "status   running") {
			t.Fatalf("host setup with the agent read hung once exited %d:\n%s", code, out)
		}
		if hub.count(whoami) != 2 || hub.count(agentPath) != 2 {
			t.Fatalf("whoami %d and agent reads %d, want 2 each", hub.count(whoami), hub.count(agentPath))
		}
		if n := strings.Count(out, "caller   sandbox (tester)"); n != 1 {
			t.Fatalf("caller line printed %d times, want once:\n%s", n, out)
		}
	})
}

func TestHostSetupHubConfig(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1 := s.artifact("tt-v1")
	if out, code := s.run("--check", "--from", v1, "--hub", s.hubURL); code != 1 || !strings.Contains(out, "missing    hub-config") || exists(s.p.hubConfig) {
		t.Fatalf("--check with --hub exited %d:\n%s", code, out)
	}
	out := s.mustRun("--from", v1, "--hub", s.hubURL)
	info, err := os.Stat(s.p.hubConfig)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("hub.json: %v %v", info, err)
	}
	var config map[string]string
	raw, _ := os.ReadFile(s.p.hubConfig)
	if json.Unmarshal(raw, &config) != nil || !reflect.DeepEqual(config, map[string]string{"url": s.hubURL}) || !strings.Contains(out, "installed  hub-config") {
		t.Fatalf("hub.json = %s\n%s", raw, out)
	}
	before := s.tree()
	if out := s.mustRun("--from", v1, "--hub", s.hubURL); !strings.Contains(out, "current    hub-config") || !reflect.DeepEqual(before, s.tree()) {
		t.Fatalf("the same hub URL was not a no-op:\n%s", out)
	}

	const token = "SECRET-token-7f3a9c"
	stored := `{"url":"https://other-hub.example:8443","token":"` + token + `"}`
	s.write(s.p.hubConfig, stored, 0o600)
	before = s.tree()
	for _, args := range [][]string{{"--from", v1, "--hub", s.hubURL}, {"--from", v1, "--hub", s.hubURL, "--json"}, {"--check", "--from", v1, "--hub", s.hubURL}, {"--from", v1}} {
		out, code := s.run(args...)
		if strings.Contains(out, token) || strings.Contains(out, "other-hub.example") {
			t.Fatalf("%v printed the stored hub or token:\n%s", args, out)
		}
		if len(args) > 2 && (code != 1 || !strings.Contains(out, "different hub")) {
			t.Fatalf("%v did not refuse a different hub URL (exit %d):\n%s", args, code, out)
		}
	}
	if raw, _ := os.ReadFile(s.p.hubConfig); string(raw) != stored || !reflect.DeepEqual(before, s.tree()) {
		t.Fatalf("a refused hub URL changed hub.json: %s", raw)
	}
}

// Review f1: a relay restart that failed is still owed on the next run.
func TestHostSetupRestartPending(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	s.mustRun("--from", v1)
	if exists(s.p.restartPending) {
		t.Fatal("a successful first setup left a pending restart")
	}
	s.state("kickstart-exit", "1")
	s.calls()
	out, code := s.run("--from", v2)
	if code != 1 || !strings.Contains(out, "updated    binary") || !strings.Contains(out, "failed     relay-service") || s.hash(s.p.install) != s.hash(v2) {
		t.Fatalf("update with a failing kickstart exited %d:\n%s", code, out)
	}
	s.calls()
	before := s.tree()
	out, code = s.run("--check", "--from", v2)
	if code != 1 || !strings.Contains(out, "current    binary") || !strings.Contains(out, "outdated   relay-service") || !strings.Contains(out, "still runs the previous binary") {
		t.Fatalf("--check after a failed restart exited %d:\n%s", code, out)
	}
	if calls := s.calls(); !onlyPrint(calls) || !reflect.DeepEqual(before, s.tree()) {
		t.Fatalf("--check changed something: %q", calls)
	}
	// Still failing: the restart stays owed.
	if out, code := s.run("--from", v2); code != 1 || !strings.Contains(out, "failed     relay-service") {
		t.Fatalf("a second failing restart exited %d:\n%s", code, out)
	}
	s.clearState("kickstart-exit")
	s.calls()
	out = s.mustRun("--from", v2)
	if calls := s.calls(); !hasCall(calls, "kickstart -k "+s.agentTarget()) || !strings.Contains(out, "current    binary") || !strings.Contains(out, "updated    relay-service") {
		t.Fatalf("the re-run did not restart the relay: %q\n%s", calls, out)
	}
	if exists(s.p.restartPending) || s.hash(s.p.rollback) != s.hash(v1) {
		t.Fatal("the pending restart was not cleared, or the rollback copy changed")
	}
	if out := s.mustRun("--check", "--from", v2); !strings.Contains(out, "current    relay-service") || !onlyPrint(s.calls()) {
		t.Fatalf("after the restart --check is not current:\n%s", out)
	}

	// The same holds for a rollback whose restart failed.
	s.state("kickstart-exit", "1")
	if out, code := s.run("--rollback"); code != 1 || s.hash(s.p.install) != s.hash(v1) || !strings.Contains(out, "failed     relay-service") {
		t.Fatalf("rollback with a failing kickstart exited %d:\n%s", code, out)
	}
	s.clearState("kickstart-exit")
	s.calls()
	out = s.mustRun("--from", s.p.install)
	if calls := s.calls(); !hasCall(calls, "kickstart -k "+s.agentTarget()) || exists(s.p.restartPending) {
		t.Fatalf("setup after a rollback with a failed restart did not restart the relay: %q\n%s", calls, out)
	}
}

// Review f2: as root nothing is written, in any mode.
func TestHostSetupRefusesRoot(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	v1 := s.artifact("tt-v1")
	hostSetupUID = func() int { return 0 }
	before := s.tree()
	for _, args := range [][]string{{"--from", v1}, {"--from", v1, "--service", "agent"}, {"--from", v1, "--service", "daemon"}, {"--check", "--from", v1}, {"--rollback"}, {"--from", v1, "--hub", s.hubURL, "--json"}} {
		out, code := s.run(args...)
		if code != 1 || !strings.Contains(out, "not root") {
			t.Fatalf("%v as root exited %d:\n%s", args, code, out)
		}
		if calls := s.calls(); len(calls) != 0 || exists(s.home) || !reflect.DeepEqual(before, s.tree()) {
			t.Fatalf("%v as root wrote or called something: %q", args, calls)
		}
	}
}

// Review f3: the relay lock is not probed while a restarted relay starts.
func TestHostSetupRelayProbeSchedule(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	// Nothing here depends on how fast the host is: the checks are probe
	// counts and lower bounds on pauses, and a sleep never returns early.
	const pause = 20 * time.Millisecond
	hostSetupRelayProbe = pause
	var probes []time.Time
	var start time.Time
	answer := func(nth int) bool { return false }
	relayRunningProbe = func() bool { probes = append(probes, time.Now()); return answer(len(probes)) }
	reset := func() { probes, start = nil, time.Now() }

	reset()
	if waitForRelay(0) || len(probes) != 1 {
		t.Fatalf("no wait: %d probes", len(probes))
	}
	reset()
	if waitForRelay(5*pause) || len(probes) == 0 || probes[0].Sub(start) < pause {
		t.Fatalf("a relay that never starts: %d probes, first after %v", len(probes), probes[0].Sub(start))
	}
	for i := 1; i < len(probes)-1; i++ { // the last pause may be cut short by the deadline
		if gap := probes[i].Sub(probes[i-1]); gap < pause {
			t.Fatalf("probes %d and %d are only %v apart", i-1, i, gap)
		}
	}
	answer = func(nth int) bool { return true }
	reset()
	if !waitForRelay(time.Hour) || len(probes) != 1 || probes[0].Sub(start) < pause {
		t.Fatalf("a relay that started: %d probes", len(probes))
	}

	// Through host setup. The fake relay is "running" only from the second
	// probe of a run, so a run that waits for a restarted relay makes two
	// probes and passes, while a run that restarts nothing makes exactly one
	// and reports the relay down. The wait is far longer than any run.
	hostSetupRelayWait = time.Hour
	answer = func(nth int) bool { return nth >= 2 }
	v1, v2 := s.artifact("tt-v1"), s.artifact("tt-v2")
	for _, c := range []struct {
		name  string
		args  []string
		waits bool
	}{
		{"fresh install", []string{"--from", v1}, true},
		{"current", []string{"--from", v1}, false},
		{"update", []string{"--from", v2}, true},
		{"current again", []string{"--from", v2}, false},
		{"rollback", []string{"--rollback"}, true},
		{"check", []string{"--check", "--from", v1}, false},
	} {
		reset()
		out, code := s.run(c.args...)
		if c.waits {
			if code != 0 || len(probes) != 2 || probes[0].Sub(start) < pause || probes[1].Sub(probes[0]) < pause {
				t.Fatalf("%s: exit %d, %d probes; want a wait and two spaced probes:\n%s", c.name, code, len(probes), out)
			}
		} else if code != 1 || len(probes) != 1 || !strings.Contains(out, "failed: relay") {
			t.Fatalf("%s: exit %d, %d probes; want one immediate probe and no wait:\n%s", c.name, code, len(probes), out)
		}
	}
}

// statusLineOf reads the statusLine value of a settings file.
func statusLineOf(t *testing.T, path string) any {
	t.Helper()
	return decodeJSONFile(t, path)["statusLine"]
}

// a18: host setup installs the capture command and its statusLine entry,
// keeps the settings backup, changes nothing on a second run, and --check
// reports missing, outdated and current.
func TestHostSetupClaudeUsageInstallAndCheck(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	s.write(s.p.claudeSettings, userClaudeSettings, 0o600)
	source := s.artifact("tt-v1")
	script := s.p.claudeUsageScript
	if script != filepath.Join(s.home, ".local", "bin", "tt-claude-usage-capture") || claudeUsageScriptPath() != script || claudeUsageCapturePath() != filepath.Join(s.home, ".local", "state", "tailterm", "claude-usage.json") {
		t.Fatalf("capture paths %s %s %s", script, claudeUsageScriptPath(), claudeUsageCapturePath())
	}
	// Before anything is installed, --check says missing and writes nothing.
	out, code := s.run("--check", "--from", source)
	if code != 1 || !strings.Contains(out, "missing    claude-usage   would install "+script+" and set it as the statusLine in "+s.p.claudeSettings) || exists(script) {
		t.Fatalf("check of a fresh host (exit %d):\n%s", code, out)
	}
	if raw, _ := os.ReadFile(s.p.claudeSettings); string(raw) != userClaudeSettings {
		t.Fatal("--check changed the settings")
	}
	out = s.mustRun("--from", source)
	if !strings.Contains(out, "installed  claude-usage   "+script+" set as the statusLine in "+s.p.claudeSettings+"; remove with tt host setup --remove-claude-usage") {
		t.Fatalf("install output:\n%s", out)
	}
	data, err := os.ReadFile(script)
	info, statErr := os.Stat(script)
	if err != nil || statErr != nil || string(data) != claudeUsageCaptureScript || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed capture command: %v %v %v", err, statErr, info)
	}
	want := map[string]any{"type": "command", "command": script}
	if got := statusLineOf(t, s.p.claudeSettings); !reflect.DeepEqual(got, want) {
		t.Fatalf("statusLine %v, want %v", got, want)
	}
	// The settings as they were before Tailterm first changed them are kept,
	// and everything the user had is still there.
	if backup, err := os.ReadFile(s.p.claudeSettings + hostBackupSuffix); err != nil || string(backup) != userClaudeSettings {
		t.Fatalf("settings backup: %v\n%s", err, backup)
	}
	doc := decodeJSONFile(t, s.p.claudeSettings)
	if doc["model"] != "opus" || fmt.Sprint(doc["big"]) != "12345678901234567890" || doc["permissions"] == nil {
		t.Fatalf("user settings lost: %v", doc)
	}
	s.requireCanonicalHooks()

	// A second run changes nothing.
	s.calls()
	before := s.tree()
	out = s.mustRun("--from", source)
	if after := s.tree(); !reflect.DeepEqual(before, after) {
		t.Fatalf("a re-run changed files:\nbefore %v\nafter  %v", before, after)
	}
	if !strings.Contains(out, "current    claude-usage   "+script+" is the statusLine in "+s.p.claudeSettings) {
		t.Fatalf("re-run output:\n%s", out)
	}
	if out, code := s.run("--check", "--from", source); code != 0 || !strings.Contains(out, "current    claude-usage") {
		t.Fatalf("check of a current host (exit %d):\n%s", code, out)
	}

	// Outdated: an older version of the command is installed.
	s.write(script, "#!/bin/sh\n# an older capture\nexit 0\n", 0o755)
	before = s.tree()
	out, code = s.run("--check", "--from", source)
	if code != 1 || !strings.Contains(out, "outdated   claude-usage   would update "+script) || !reflect.DeepEqual(before, s.tree()) {
		t.Fatalf("check of an outdated command (exit %d):\n%s", code, out)
	}
	if out = s.mustRun("--from", source); !strings.Contains(out, "updated    claude-usage   "+script) {
		t.Fatalf("update output:\n%s", out)
	}
	if data, _ := os.ReadFile(script); string(data) != claudeUsageCaptureScript {
		t.Fatal("the outdated command was not replaced")
	}
	// A command that lost its execute bit is outdated too.
	if err := os.Chmod(script, 0o644); err != nil {
		t.Fatal(err)
	}
	if out, code = s.run("--check", "--from", source); code != 1 || !strings.Contains(out, "outdated   claude-usage") {
		t.Fatalf("check of a non-executable command (exit %d):\n%s", code, out)
	}
	s.mustRun("--from", source)
	if info, _ := os.Stat(script); info.Mode().Perm() != 0o755 {
		t.Fatalf("command mode %v", info.Mode())
	}

	// Missing: the command is gone though its entry is there, and the entry
	// is gone though the command is there.
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	if out, code = s.run("--check", "--from", source); code != 1 || !strings.Contains(out, "missing    claude-usage   would install "+script) {
		t.Fatalf("check with the command removed (exit %d):\n%s", code, out)
	}
	s.mustRun("--from", source)
	withoutEntry := decodeJSONFile(t, s.p.claudeSettings)
	delete(withoutEntry, "statusLine")
	raw, _ := json.Marshal(withoutEntry)
	s.write(s.p.claudeSettings, string(raw), 0o600)
	if out, code = s.run("--check", "--from", source); code != 1 || !strings.Contains(out, "missing    claude-usage   would set "+script+" as the statusLine in "+s.p.claudeSettings) {
		t.Fatalf("check with the entry removed (exit %d):\n%s", code, out)
	}
	if out = s.mustRun("--from", source); !strings.Contains(out, "updated    claude-usage") || !reflect.DeepEqual(statusLineOf(t, s.p.claudeSettings), want) {
		t.Fatalf("entry restored:\n%s", out)
	}
	// The backup is still the file as it was before the first change.
	if backup, _ := os.ReadFile(s.p.claudeSettings + hostBackupSuffix); string(backup) != userClaudeSettings {
		t.Fatal("a later run replaced the settings backup")
	}
	var report hostReport
	out = s.mustRun("--check", "--from", source, "--json")
	if err := json.Unmarshal([]byte(out[:strings.LastIndex(out, "}")+1]), &report); err != nil || report.Paths["claudeUsageScript"] != script {
		t.Fatalf("json report paths %v %v", report.Paths, err)
	}
}

// a18: a different existing statusLine is left byte-identical and reported as
// a conflict showing its value; nothing of the capture is written.
func TestHostSetupClaudeUsageConflict(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	source := s.artifact("tt-v1")
	// The hooks are installed first, so the only thing left to change is the
	// status line.
	s.mustRun("--from", source)
	s.mustRun("--remove-claude-usage")
	doc := decodeJSONFile(t, s.p.claudeSettings)
	doc["statusLine"] = map[string]any{"type": "command", "command": "~/bin/my-status --fancy", "padding": 0}
	raw, _ := json.MarshalIndent(doc, "", "    ")
	settings := string(raw) + "\n"
	s.write(s.p.claudeSettings, settings, 0o600)
	before := s.tree()
	for _, args := range [][]string{{"--check", "--from", source}, {"--from", source}} {
		out, code := s.run(args...)
		if code != 1 || !strings.Contains(out, "conflict   claude-usage   "+s.p.claudeSettings+" already has a different statusLine, left unchanged: ") ||
			!strings.Contains(out, `"command":"~/bin/my-status --fancy"`) || !strings.Contains(out, "Claude usage is not captured on this host") {
			t.Fatalf("%v with another statusLine (exit %d):\n%s", args, code, out)
		}
		if got, _ := os.ReadFile(s.p.claudeSettings); string(got) != settings {
			t.Fatalf("%v changed the settings:\n%s", args, got)
		}
		if exists(s.p.claudeUsageScript) || !reflect.DeepEqual(before, s.tree()) {
			t.Fatalf("%v wrote files beside a different statusLine", args)
		}
	}
	// Removal leaves a different status line alone and says so.
	out := s.mustRun("--remove-claude-usage")
	if !strings.Contains(out, "current    claude-usage   the capture status line was not installed; a different statusLine is set and was left unchanged: ") || !strings.Contains(out, "my-status") {
		t.Fatalf("removal beside another statusLine:\n%s", out)
	}
	if got, _ := os.ReadFile(s.p.claudeSettings); string(got) != settings || !reflect.DeepEqual(before, s.tree()) {
		t.Fatal("removal changed files beside a different statusLine")
	}
	// A statusLine that only mentions the capture command is still different.
	doc["statusLine"] = map[string]any{"type": "command", "command": s.p.claudeUsageScript + " | tee /dev/null"}
	raw, _ = json.Marshal(doc)
	s.write(s.p.claudeSettings, string(raw), 0o600)
	if out, code := s.run("--check", "--from", source); code != 1 || !strings.Contains(out, "conflict   claude-usage") {
		t.Fatalf("a wrapping statusLine (exit %d):\n%s", code, out)
	}
}

// a18: one command removes the capture status line and its command, and
// nothing else; it takes no other option.
func TestHostSetupClaudeUsageRemove(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	s.write(s.p.claudeSettings, userClaudeSettings, 0o600)
	source := s.artifact("tt-v1")
	s.mustRun("--from", source)
	withCapture := decodeJSONFile(t, s.p.claudeSettings)
	s.calls()
	out := s.mustRun("--remove-claude-usage")
	if !strings.Contains(out, "removed    claude-usage   removed "+s.p.claudeUsageScript+" and its statusLine entry in "+s.p.claudeSettings) || !strings.Contains(out, "host remove-claude-usage: ok") {
		t.Fatalf("removal output:\n%s", out)
	}
	if exists(s.p.claudeUsageScript) {
		t.Fatal("the capture command was left behind")
	}
	after := decodeJSONFile(t, s.p.claudeSettings)
	if _, set := after["statusLine"]; set {
		t.Fatalf("statusLine left behind: %v", after["statusLine"])
	}
	delete(withCapture, "statusLine")
	if !reflect.DeepEqual(after, withCapture) {
		t.Fatalf("removal changed other settings:\n%v\n%v", after, withCapture)
	}
	s.requireCanonicalHooks()
	// Nothing else ran: no service command, and tt itself is still installed.
	if calls := s.calls(); len(calls) != 0 || !exists(s.p.install) {
		t.Fatalf("removal ran %q", calls)
	}
	before := s.tree()
	if out = s.mustRun("--remove-claude-usage"); !strings.Contains(out, "current    claude-usage   the capture status line was not installed") || !reflect.DeepEqual(before, s.tree()) {
		t.Fatalf("a second removal:\n%s", out)
	}
	for _, args := range [][]string{{"--remove-claude-usage", "--check"}, {"--remove-claude-usage", "--rollback"}, {"--remove-claude-usage", "--from", source}, {"--remove-claude-usage", "--hub", s.hubURL}, {"--remove-claude-usage", "--service", "agent"}} {
		if out, code := s.run(args...); code != 2 || !strings.Contains(out, "--remove-claude-usage takes no other option but --json") {
			t.Fatalf("%v (exit %d):\n%s", args, code, out)
		}
	}
	// Host setup installs it again.
	if out = s.mustRun("--from", source); !strings.Contains(out, "installed  claude-usage") || !exists(s.p.claudeUsageScript) {
		t.Fatalf("install after removal:\n%s", out)
	}
}

// a18: without the Claude runtime the step is not needed and writes nothing.
func TestHostSetupClaudeUsageWithoutClaude(t *testing.T) {
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	hostSetupRuntimes = func() []string { return []string{"codex"} }
	out := s.mustRun("--from", s.artifact("tt-v1"))
	if !strings.Contains(out, "current    claude-usage   claude runtime not installed; usage capture not needed") || exists(s.p.claudeUsageScript) || exists(s.p.claudeSettings) {
		t.Fatalf("a host without claude:\n%s", out)
	}
}

// a18: the installed command, fed a sample status JSON on stdin, prints
// nothing and writes a file the reader parses. It runs under the sandbox
// home only.
func TestHostSetupClaudeUsageCommandCaptures(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("the capture command needs python3, which this host lacks")
	}
	s := newHostSandbox(t, "home")
	s.holdRelayLock()
	s.mustRun("--from", s.artifact("tt-v1"))
	capture := claudeUsageCapturePath()
	if !strings.HasPrefix(capture, s.home+string(filepath.Separator)) {
		t.Fatalf("capture file %s is outside the sandbox home", capture)
	}
	run := func(stdin string) string {
		t.Helper()
		cmd := exec.Command(s.p.claudeUsageScript)
		cmd.Env = []string{"HOME=" + s.home, "PATH=" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("capture command: %v\n%s", err, out)
		}
		return string(out)
	}
	sample := `{"session_id":"s","model":{"id":"claude-opus-5-5","display_name":"Opus"},"version":"2.1.292","workspace":{"current_dir":"/work"},
 "rate_limits":{"five_hour":{"used_percentage":13,"resets_at":1791470000},"seven_day":{"used_percentage":37.5,"resets_at":1791970000}}}`
	started := time.Now().Add(-2 * time.Second)
	if out := run(sample); out != "" {
		t.Fatalf("the capture command printed %q", out)
	}
	got := readClaudeUsageCapture(capture)
	if got.State != api.ProviderUsageOK || got.Version != "2.1.292" || len(got.Windows) != 2 || got.Windows[0].UsedPercent != 13 || got.Windows[1].UsedPercent != 37.5 ||
		got.Windows[0].ResetsAt != time.Unix(1791470000, 0).UTC().Format(time.RFC3339) || got.CapturedAt.Before(started) || got.CapturedAt.After(time.Now().Add(2*time.Second)) {
		t.Fatalf("captured reading %+v", got)
	}
	// Only the fields the budget needs are saved.
	saved := decodeJSONFile(t, capture)
	if len(saved) != 3 || saved["rate_limits"] == nil || saved["capturedAt"] == nil || saved["version"] != "2.1.292" {
		t.Fatalf("capture file %v", saved)
	}
	// Input that is not a status object leaves the last capture in place.
	for _, bad := range []string{"", "not json", "[1,2]"} {
		if out := run(bad); out != "" {
			t.Fatalf("the capture command printed %q for %q", out, bad)
		}
		if again := readClaudeUsageCapture(capture); again.State != api.ProviderUsageOK || !again.CapturedAt.Equal(got.CapturedAt) {
			t.Fatalf("after %q: %+v", bad, again)
		}
	}
	// A status without rate limits leaves the last capture in place too.
	if out := run(`{"version":"2.1.292"}`); out != "" || readClaudeUsageCapture(capture).State != api.ProviderUsageOK || !readClaudeUsageCapture(capture).CapturedAt.Equal(got.CapturedAt) {
		t.Fatalf("a status without rate limits: %q %+v", out, readClaudeUsageCapture(capture))
	}
	entries, _ := os.ReadDir(filepath.Dir(capture))
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("the capture command left a temporary file: %s", entry.Name())
		}
	}
}

// A woken Codex turn runs tt hook prompt: host setup and tt hooks codex
// --install add the UserPromptSubmit hook beside Stop, and a host with only
// the Stop hook is reported outdated until it is re-run.
func TestHostSetupCodexPromptHook(t *testing.T) {
	t.Run("fresh", func(t *testing.T) {
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		s.mustRun("--from", s.artifact("tt-v1"))
		s.requireCanonicalHooks()
		hooks := decodeJSONFile(t, s.p.codexHooks)["hooks"].(map[string]any)
		want := map[string]any{}
		for _, ev := range []hookEvent{{"UserPromptSubmit", "prompt"}, {"Stop", "stop"}} {
			want[ev.event] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, ev.name)}}}}
		}
		// The host kill refusal (wi_029d1d82821b8513): PreToolUse runs tt
		// hook tool-deny, with the tool hook's timeout in seconds.
		want["PreToolUse"] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": adapters.HookCommand(s.p.install, "tool-deny"), "timeout": json.Number("5")}}}}
		if !reflect.DeepEqual(hooks, want) {
			t.Fatalf("fresh Codex hooks:\n got %v\nwant %v", hooks, want)
		}
	})
	t.Run("prompt and stop only", func(t *testing.T) {
		// A host set up before the refusal is outdated until host setup runs
		// again, which adds PreToolUse once and keeps a foreign group there.
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		v1 := s.artifact("tt-v1")
		s.mustRun("--from", v1)
		old := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"` + adapters.HookCommand(s.p.install, "prompt") + `"}]}],"Stop":[{"hooks":[{"type":"command","command":"` + adapters.HookCommand(s.p.install, "stop") + `"}]}],"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"other-tool check"}]}]}}`
		s.write(s.p.codexHooks, old, 0o600)
		wantUser := withoutTTHooks(decodeJSONFile(t, s.p.codexHooks), codexHookEvents)
		if out, code := s.run("--check", "--from", v1); code != 1 || !strings.Contains(out, "outdated   codex-hooks") {
			t.Fatalf("--check on a pre-refusal Codex hooks.json exited %d:\n%s", code, out)
		}
		if out := s.mustRun("--from", v1); !strings.Contains(out, "updated    codex-hooks") {
			t.Fatalf("the tool-deny hook was not reported as added:\n%s", out)
		}
		s.requireCanonicalHooks()
		if got := withoutTTHooks(decodeJSONFile(t, s.p.codexHooks), codexHookEvents); !reflect.DeepEqual(got, wantUser) {
			t.Fatalf("adding the tool-deny hook changed user content:\n got %v\nwant %v", got, wantUser)
		}
		pre := decodeJSONFile(t, s.p.codexHooks)["hooks"].(map[string]any)["PreToolUse"].([]any)
		if len(pre) != 2 || !strings.Contains(fmt.Sprint(pre[0]), "other-tool check") {
			t.Fatalf("PreToolUse groups = %v; want the foreign group, then tt's", pre)
		}
		before := s.tree()
		if out := s.mustRun("--from", v1); !strings.Contains(out, "current    codex-hooks") {
			t.Fatalf("a second run did not report the Codex hooks current:\n%s", out)
		}
		if after := s.tree(); !reflect.DeepEqual(before, after) {
			t.Fatalf("a second run changed files:\nbefore %v\nafter  %v", before, after)
		}
	})
	t.Run("stop only", func(t *testing.T) {
		s := newHostSandbox(t, "home")
		s.holdRelayLock()
		v1 := s.artifact("tt-v1")
		s.mustRun("--from", v1)
		stopOnly := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + adapters.HookCommand(s.p.install, "stop") + `"}]}],"PreToolUse":[{"hooks":[{"type":"command","command":"other-tool check"}]}]}}`
		s.write(s.p.codexHooks, stopOnly, 0o600)
		wantUser := withoutTTHooks(decodeJSONFile(t, s.p.codexHooks), codexHookEvents)
		before := s.hash(s.p.codexHooks)
		out, code := s.run("--check", "--from", v1)
		if code != 1 || !strings.Contains(out, "outdated   codex-hooks") || !strings.Contains(out, "current    claude-hooks") {
			t.Fatalf("--check on a Stop-only Codex hooks.json exited %d:\n%s", code, out)
		}
		if s.hash(s.p.codexHooks) != before {
			t.Fatal("--check changed the Codex hooks.json")
		}
		if out := s.mustRun("--from", v1); !strings.Contains(out, "updated    codex-hooks") {
			t.Fatalf("the prompt hook was not reported as added:\n%s", out)
		}
		s.requireCanonicalHooks()
		if got := withoutTTHooks(decodeJSONFile(t, s.p.codexHooks), codexHookEvents); !reflect.DeepEqual(got, wantUser) {
			t.Fatalf("adding the prompt hook changed user content:\n got %v\nwant %v", got, wantUser)
		}
		if out := s.mustRun("--from", v1); !strings.Contains(out, "current    codex-hooks") {
			t.Fatalf("a second run did not report the Codex hooks current:\n%s", out)
		}
	})
	t.Run("install", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("CODEX_HOME", home)
		path := filepath.Join(home, "hooks.json")
		if err := os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/usr/local/bin/tt hook stop"}]}]}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		install := func() {
			t.Helper()
			if _, err := captureCLIOutput(t, func() error { return installCodexStopHook("/usr/local/bin/tt") }); err != nil {
				t.Fatal(err)
			}
		}
		install()
		for _, ev := range codexHookEvents {
			if got := ttCommands(t, path, ev.event, ev.name); len(got) != 1 || got[0] != "/usr/local/bin/tt hook "+ev.name {
				t.Fatalf("Codex %s tt entries after install = %q", ev.event, got)
			}
		}
		first, _ := os.ReadFile(path)
		install()
		if second, _ := os.ReadFile(path); !bytes.Equal(first, second) {
			t.Fatalf("a second install changed hooks.json:\n%s\n%s", first, second)
		}
		if !codexStopHookInstalled() {
			t.Fatal("the Stop hook is no longer recognised after adding the prompt hook")
		}
	})
}

// tt hook prompt with the payload Codex 0.160.0 sends on UserPromptSubmit
// marks the exact run running, prints the unread nudge as plain text (Codex
// reads non-JSON stdout as context) and does nothing for a stale run or
// without an agent identity.
func TestHookPromptCodexMarksRunRunning(t *testing.T) {
	const payload = `{"session_id":"s","turn_id":"t","transcript_path":null,"cwd":"/tmp","hook_event_name":"UserPromptSubmit","model":"m","permission_mode":"bypassPermissions","prompt":"p"}`
	ctx := context.Background()
	setup := func(t *testing.T) (env, *api.Client, api.Agent, api.Agent) {
		t.Helper()
		e, c, task, lead := cliWorkItemFixture(t)
		self, err := c.GetAgent(ctx, task.ID, e.agent)
		if err != nil {
			t.Fatal(err)
		}
		e.runID = self.RunID
		if _, err := c.PostEvent(ctx, task.ID, api.PostEventRequest{Kind: api.EventDone, AgentID: self.ID, RunID: self.RunID}); err != nil {
			t.Fatal(err)
		}
		return e, c, self, lead
	}
	prompt := func(t *testing.T, e env) string {
		t.Helper()
		var out string
		var err error
		withStdin(t, payload, func() {
			out, err = captureCLIOutput(t, func() error { return cmdHook(e, []string{"prompt"}) })
		})
		if err != nil {
			t.Fatalf("tt hook prompt returned %v", err)
		}
		return out
	}
	status := func(t *testing.T, c *api.Client, e env) api.Agent {
		t.Helper()
		a, err := c.GetAgent(ctx, e.task, e.agent)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	t.Run("woken", func(t *testing.T) {
		e, c, self, _ := setup(t)
		if got := status(t, c, e); got.Status != api.AgentDone {
			t.Fatalf("fixture agent is %s before the hook; want done", got.Status)
		}
		if out := prompt(t, e); out != "" {
			t.Fatalf("hook printed %q with nothing unread", out)
		}
		if got := status(t, c, e); got.Status != api.AgentRunning || got.RunID != self.RunID {
			t.Fatalf("after the prompt hook the agent is %s on run %s; want running on %s", got.Status, got.RunID, self.RunID)
		}
	})
	t.Run("unread", func(t *testing.T) {
		e, c, _, lead := setup(t)
		if _, err := c.PostMessage(ctx, e.task, api.PostMessageRequest{AgentID: lead.ID, RunID: lead.RunID, To: e.agent, Text: "a note for the handler"}); err != nil {
			t.Fatal(err)
		}
		out := prompt(t, e)
		if !strings.Contains(out, "[tailterm] 1 unread") || strings.HasPrefix(strings.TrimSpace(out), "{") {
			t.Fatalf("unread nudge = %q; want plain text naming 1 unread", out)
		}
		if got := status(t, c, e); got.Status != api.AgentRunning {
			t.Fatalf("after the prompt hook the agent is %s; want running", got.Status)
		}
	})
	t.Run("stale run", func(t *testing.T) {
		e, c, _, _ := setup(t)
		e.runID = api.NewID("run")
		prompt(t, e)
		if got := status(t, c, e); got.Status != api.AgentDone {
			t.Fatalf("a stale run moved the agent to %s; want done", got.Status)
		}
	})
	t.Run("no identity", func(t *testing.T) {
		e, c, _, _ := setup(t)
		empty := e
		empty.agent, empty.agentName, empty.runID = "", "", ""
		if out := prompt(t, empty); out != "" {
			t.Fatalf("hook without an identity printed %q", out)
		}
		if got := status(t, c, e); got.Status != api.AgentDone {
			t.Fatalf("hook without an identity moved the agent to %s", got.Status)
		}
	})
}
