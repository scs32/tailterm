package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The would-deny report (feature wi_23ca1183c7d59c79). On PreToolUse the
// tool-call ledger classifies a Bash command against four protected-operation
// rules and appends one would_deny row per matched rule. Three rules only
// report. host-pkill refuses the call (owner decision 59026 option (a),
// wi_029d1d82821b8513): tool_ledger.go writes the reason on stderr and exits
// 2. Any failure in the check refuses nothing and writes nothing extra. It
// only reads the command text: no process is started, no file is read and
// the hub is never asked. Besides the text it knows only
// the caller's own user, read once when tt starts, so that a pkill scoped
// to that user is not taken as narrowed. See docs/claude-wake.md.
//
// The handler-gate report (feature wi_cbc08bd2b2a419a0) is report-only too
// and shares that check: the same parse of the same command is also matched
// against three rules for work the database handler owns, and each match
// appends one would_report row tagged with who ran it. It opens no file and
// takes the hub address from the TAILTERM_HUB environment value alone.

// Variables rather than constants so tests can change them. A hook call
// copies them once, before its goroutine starts.
var (
	toolDenyCheck      = toolLedger.wouldDeny
	toolDenyMaxCommand = 64 << 10 // a longer command is not classified at all
	toolGateOn         = true     // off, the handler-gate rules are not matched
	// Read once per classified command, so a test can make the gate panic.
	toolGateMatch = (*toolDenyScan).gateCommand
)

const (
	toolDenyMaxShells    = 3   // bash -c, eval and ssh commands classified inside one another
	toolDenyMaxNest      = 8   // substitutions inside one another
	toolDenyMaxParts     = 8   // summary words before the rest are only counted
	toolDenySummaryBytes = 120 // largest stored summary

	toolDenyHostPkill = "host-pkill"
	toolDenyDeployer  = "deployer-signal"
	toolDenyOldSite   = "old-site-deploy"
	toolDenyTrueNAS   = "truenas-tailscale"

	toolDenyDeployerPrefix = "tt-deployer"

	toolGateWorkItem = "work-item-write"
	toolGateHubWrite = "hub-direct-write"
	toolGateHubDB    = "hub-db-direct"

	toolGateTagHelper   = "owner-helper"
	toolGateTagHandler  = "handler"
	toolGateTagLead     = "lead-allowed"
	toolGateTagVerifier = "verifier-allowed"
	toolGateTagNone     = "none"

	toolGateHandlerPrefix  = "db-handler"
	toolGateLeadPrefix     = "lead-"
	toolGateVerifierPrefix = "verifier-"
	toolGateLeadForm       = "lead-form"    // the kind of a write the item lead may make itself
	toolGateReceiptForm    = "receipt-form" // the kind of the one the plan's verifier may make too

	toolGateHubPort   = "18765"
	toolGateHubDir    = "/mnt/deepfreeze/tailterm-hub"
	toolGateTargetHub = "hub"        // the authority of TAILTERM_HUB
	toolGateTargetAny = "port-18765" // the hub's port on any other host
)

// toolDenyRules is the order matches are returned in.
var toolDenyRules = []string{toolDenyHostPkill, toolDenyDeployer, toolDenyOldSite, toolDenyTrueNAS}

// toolDenyTrueNASAddrs holds the addresses that mean the TrueNAS host. A
// host name is recognised by containing "truenas". docs/handoff.md gives
// the address.
var toolDenyTrueNASAddrs = []string{"100.116.238.37"}

var toolDenySignals = map[string]bool{
	"HUP": true, "INT": true, "QUIT": true, "ILL": true, "TRAP": true, "ABRT": true, "EMT": true, "FPE": true,
	"KILL": true, "BUS": true, "SEGV": true, "SYS": true, "PIPE": true, "ALRM": true, "TERM": true, "URG": true,
	"STOP": true, "TSTP": true, "CONT": true, "CHLD": true, "TTIN": true, "TTOU": true, "IO": true, "XCPU": true,
	"XFSZ": true, "VTALRM": true, "PROF": true, "WINCH": true, "INFO": true, "USR1": true, "USR2": true,
}

// The tmux subcommands that end or type into a session, with their aliases.
var toolDenyTmuxCommands = map[string]string{
	"kill-session": "kill-session", "kill-window": "kill-window", "killw": "kill-window",
	"kill-pane": "kill-pane", "killp": "kill-pane", "send-keys": "send-keys", "send": "send-keys",
	"respawn-pane": "respawn-pane", "respawnp": "respawn-pane",
	"respawn-window": "respawn-window", "respawnw": "respawn-window",
}

var toolDenyTailscaleCommands = map[string]bool{
	"up": true, "down": true, "set": true, "status": true, "serve": true, "funnel": true,
	"login": true, "logout": true, "update": true, "cert": true, "ip": true,
}

// Package manager options that take the next word as their value.
var toolDenyNpmValued = map[string]bool{
	"--prefix": true, "-C": true, "--dir": true, "--cwd": true, "--filter": true, "-w": true, "--workspace": true,
}

var toolDenyNodeValued = map[string]bool{
	"-r": true, "--require": true, "--import": true, "--loader": true, "--experimental-loader": true,
	"--env-file": true, "-C": true, "--conditions": true, "--title": true, "--inspect-port": true,
}

// Long options of the wrapper commands that take the next word.
var toolDenyWrapperValued = map[string]bool{
	"--user": true, "--group": true, "--host": true, "--prompt": true, "--chdir": true, "--unset": true,
	"--signal": true, "--kill-after": true, "--max-args": true, "--max-procs": true, "--replace": true,
	"--delimiter": true, "--arg-file": true, "--max-lines": true, "--max-chars": true, "--eof": true,
}

// toolDenyUser is the user a check runs as: a uid in decimal and a login
// name, either empty when it is not known.
type toolDenyUser struct{ uid, name string }

// toolDenyCaller is the caller's own user, read once. Every agent on a host
// runs as it, so a pkill scoped to it still reaches them all.
var toolDenyCaller = func() toolDenyUser {
	name := os.Getenv("USER")
	if name == "" {
		name = os.Getenv("LOGNAME")
	}
	return toolDenyUser{strconv.Itoa(os.Getuid()), name}
}()

// wide reports whether the value of a pkill or pgrep -u or -U leaves the
// match as wide as no scope: one of the users in its comma list is the
// caller's own, or one cannot be told from the text. A word with a variable
// or a substitution in it, such as $USER or $(id -u), cannot be told, nor can
// a number or a name when the caller's uid or name is not known.
func (u toolDenyUser) wide(value string) bool {
	for _, user := range strings.Split(value, ",") {
		switch {
		case user == "" || strings.ContainsAny(user, "$`"):
			return true
		case toolDenyDigits(user):
			if u.uid == "" || strings.TrimLeft(user, "0")+"0" == strings.TrimLeft(u.uid, "0")+"0" {
				return true
			}
		case u.name == "" || user == u.name:
			return true
		}
	}
	return false
}

// toolDenyMatch is one rule a command matched. parts are the words of its
// summary: fixed words the classifier recognised and a count of the rest,
// never text copied from the command.
type toolDenyMatch struct {
	rule, kind string
	parts      []string
}

// toolDenyClassify returns at most one match per rule, the first found, in
// rule order. It is a pure function of the text and the caller's user. A
// command it cannot follow to the end, nested too deep or too often, matches
// nothing.
func toolDenyClassify(command string) []toolDenyMatch {
	return toolDenyClassifyAs(command, toolDenyCaller)
}

// toolDenyClassifyAs is toolDenyClassify for a check run as self.
func toolDenyClassifyAs(command string, self toolDenyUser) []toolDenyMatch {
	deny, _ := toolGateClassifyAs(command, "", false, self)
	return deny
}

// toolGateClassify parses the command once and returns the deny matches as
// toolDenyClassify does and, when gate is set, the handler-gate matches the
// same way: at most one per rule, in toolGateRules order. hub is the
// TAILTERM_HUB value. The gate matches never change the deny matches.
func toolGateClassify(command, hub string, gate bool) (deny, gates []toolDenyMatch) {
	return toolGateClassifyAs(command, hub, gate, toolDenyCaller)
}

func toolGateClassifyAs(command, hub string, gate bool, self toolDenyUser) (deny, gates []toolDenyMatch) {
	c := toolDenyScan{budget: 8*len(command) + 1024, gate: gate, self: self}
	if gate {
		c.hubHost, c.hubPort = toolGateAuthority(hub, "")
	}
	c.shell(command, 0)
	if c.failed {
		return nil, nil
	}
	ordered := func(rules []string, found []toolDenyMatch) (matches []toolDenyMatch) {
		for _, rule := range rules {
			for _, m := range found {
				if m.rule == rule {
					matches = append(matches, m)
				}
			}
		}
		return
	}
	return ordered(toolDenyRules, c.matches), ordered(toolGateRules, c.gates)
}

type toolDenyScan struct {
	budget  int // bytes of shell text still allowed, nested commands included
	failed  bool
	self    toolDenyUser // who the check runs as
	matches []toolDenyMatch
	// The handler-gate report.
	gate             bool
	hubHost, hubPort string
	gates            []toolDenyMatch
	fed              bool // the command being matched has its standard input fed
	// The loop variables that hold PIDs a pgrep or a filtered ps listing
	// chose, by name, with the kind and summary a kill of one is reported
	// with (wi_24d427e326911404). Kept for the rest of the command.
	lists map[string]toolDenyList
}

// toolDenyList is a loop variable a kill of which fires host-pkill.
type toolDenyList struct {
	kind string
	sum  toolDenySum
}

// toolDenyPgrep is what a pgrep tells a command it pipes into: its summary,
// and whether no option narrows its match.
type toolDenyPgrep struct {
	sum  toolDenySum
	wide bool
}

// with returns a copy of a summary with more fixed words, sharing nothing.
func (s toolDenySum) with(parts ...string) toolDenySum {
	out := toolDenySum{parts: append([]string(nil), s.parts...), omitted: s.omitted}
	for _, part := range parts {
		out.add(part)
	}
	return out
}

func (c *toolDenyScan) list(name, kind string, sum toolDenySum) {
	if c.lists == nil {
		c.lists = map[string]toolDenyList{}
	}
	c.lists[name] = toolDenyList{kind, sum}
}

func (c *toolDenyScan) add(rule, kind string, sum toolDenySum) {
	for _, m := range c.matches {
		if m.rule == rule {
			return
		}
	}
	c.matches = append(c.matches, toolDenyMatch{rule, kind, sum.done()})
}

// shell classifies every simple command in a piece of shell text.
func (c *toolDenyScan) shell(text string, depth int) {
	if c.failed {
		return
	}
	if c.budget -= len(text); c.budget < 0 {
		c.failed = true
		return
	}
	p := toolDenyParser{s: text, self: c.self}
	p.parse(0, 0, 0)
	if p.failed {
		c.failed = true
		return
	}
	// The pgrep calls of this text, by index, for a kill or a read they pipe
	// into.
	var pgreps map[int]*toolDenyPgrep
	loops := p.sourceLoops()
	for i, words := range p.cmds {
		in := p.stdin[i]
		in.pgrepSub, in.psSub = p.pgreps[i], p.psLists[i]
		if loops != nil {
			in.loopPgrep, in.loopPs = loops[i]&toolDenyFromPgrep != 0, loops[i]&toolDenyFromPs != 0
		}
		if in.from > 0 {
			in.pgrep = pgreps[in.from-1]
		}
		if pgrep := c.command(words, depth, in); pgrep != nil {
			if pgreps == nil {
				pgreps = map[int]*toolDenyPgrep{}
			}
			pgreps[i] = pgrep
		}
	}
}

func (c *toolDenyScan) nested(text string, depth int) {
	if text != "" && depth < toolDenyMaxShells {
		c.shell(text, depth+1)
	}
}

// command classifies one simple command. For a pgrep it returns its summary
// and whether an option narrows it, for a kill or a read it pipes into.
func (c *toolDenyScan) command(words []string, depth int, in toolDenyStdin) *toolDenyPgrep {
	words = toolDenyCommandWords(words)
	if len(words) == 0 {
		return nil
	}
	name, args := toolDenyBase(words[0]), words[1:]
	switch name {
	case "pkill", "killall", "kill":
		if toolDenySendsNothing(name, args) {
			return nil
		}
		if name == "kill" && in.pgrep != nil && in.pgrep.wide {
			// pgrep -f PATTERN | xargs kill signals all that pgrep lists.
			c.add(toolDenyHostPkill, "pgrep", in.pgrep.sum.with("|", "kill"))
		}
		if name == "kill" && in.psFed {
			// ps aux | grep node | awk '{print $2}' | xargs kill signals
			// every PID the filter picks (wi_135bd8782614e590), and a wide
			// ps listing, one not narrowed to PIDs, a parent, a group, a
			// terminal or other users, with no filter all it lists
			// (wi_9abac23013520426).
			sum := toolDenySum{omitted: len(args)}
			sum.add("ps")
			sum.add("|")
			sum.add("kill")
			c.add(toolDenyHostPkill, "ps", sum)
		}
		if name == "kill" {
			c.kill(args, in)
		} else {
			c.pkill(name, args)
		}
		c.deployer(name, name, "", 0, args)
	case "pgrep":
		sum, wide := c.pkillScope(name, args)
		return &toolDenyPgrep{sum, wide}
	case "for":
		c.forLoop(args, in)
	case "read":
		// pgrep node | while read p; do kill $p; done, or the loop's done
		// fed by < <(pgrep node) or <<< "$(pgrep node)": any pgrep, as for a
		// pgrep substitution in a kill. The same for a filtered ps listing,
		// piped in or on the done, and for a read with no loop, or a loop in
		// a brace group or subshell that takes such input
		// (wi_135bd8782614e590). A wide ps listing, as toolDenyPsWide reads
		// it, counts as a filtered one (wi_9abac23013520426).
		var sum toolDenySum
		kind := "pgrep"
		switch {
		case in.pgrep != nil:
			sum = in.pgrep.sum.with("|", "read", "kill")
		case in.psFed:
			kind, sum = "ps", sum.with("ps", "|", "read", "kill")
		case in.loopPgrep:
			sum = sum.with("read", "$(pgrep)", "kill")
		case in.loopPs:
			kind, sum = "ps", sum.with("read", "$(ps)", "kill")
		default:
			return nil
		}
		for _, v := range toolDenyReadNames(args) {
			c.list(v, kind, sum)
		}
	case "tmux":
		c.tmux(args)
	case "npm", "pnpm", "yarn", "bun":
		c.npm(name, args)
	case "node":
		c.node(args)
	case "deploy-static.mjs":
		sum := toolDenySum{}
		sum.add(name)
		sum.omitted += len(args)
		c.add(toolDenyOldSite, "node-script", sum)
	case "ssh":
		c.ssh(args, depth, in)
	case "tt", "curl", "wget", "http", "https", "xh", "sqlite3":
		if c.gate {
			c.fed = in.fed
			c.guarded(name, args)
		}
	case "bash", "sh", "zsh":
		inline, stdin := toolDenyShellArgs(args)
		c.nested(inline, depth)
		if stdin {
			c.nested(in.doc, depth) // a heredoc fed to the shell is its script
		}
	case "eval":
		c.nested(strings.Join(args, " "), depth)
	}
	return nil
}

// forLoop reads the head of a for loop, for NAME in WORDS, as a command of
// its own: the parser ends it at the ";" or new line before "do". When a
// word of the list holds a substitution that runs pgrep, or that filters a
// ps listing with grep, awk or sed, or that runs a wide ps listing
// (wi_9abac23013520426), NAME holds the PIDs it chose and a kill of it later
// in the command fires host-pkill. A list of recorded PIDs or of a PID
// file's contents does not.
func (c *toolDenyScan) forLoop(args []string, in toolDenyStdin) {
	if len(args) < 2 || args[1] != "in" || !toolDenyAssignment(args[0]+"=") {
		return // for ((;;)), or for NAME with no list: "$@"
	}
	kind, word := "", ""
	switch {
	case in.pgrepSub:
		kind, word = "pgrep", "$(pgrep)"
	case in.psSub:
		kind, word = "ps", "$(ps)"
	default:
		return
	}
	sum := toolDenySum{omitted: len(args) - 2}
	sum.add("for")
	sum.add(word)
	sum.add("kill")
	c.list(args[0], kind, sum)
}

// toolDenyReadNames returns the variables a read sets: its operands after
// its options, the array of -a, or REPLY when it names none. The values of
// -d, -i, -n, -N, -p, -t and -u are stepped over.
func toolDenyReadNames(args []string) (names []string) {
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if len(a) < 2 || a[0] != '-' {
			break
		}
		at := strings.IndexAny(a[1:], "adinNptu") + 1
		if at == 0 {
			continue
		}
		value := a[at+1:]
		if value == "" && i+1 < len(args) {
			i++
			value = args[i]
		}
		if a[at] == 'a' {
			names = append(names, value)
		}
	}
	names = append(names, args[min(i, len(args)):]...)
	if len(names) == 0 {
		names = []string{"REPLY"}
	}
	return names
}

// listed returns the first loop variable in c.lists that a word expands, as
// $NAME or ${NAME...}, and false when it expands none.
func (c *toolDenyScan) listed(word string) (toolDenyList, bool) {
	for i := 0; i < len(word); i++ {
		if word[i] != '$' {
			continue
		}
		start := i + 1
		if start < len(word) && word[start] == '{' {
			start++
		}
		end := start
		for end < len(word) && toolDenyIdentByte(word[end]) {
			end++
		}
		if l, ok := c.lists[word[start:end]]; ok && end > start {
			return l, true
		}
		i = end - 1
	}
	return toolDenyList{}, false
}

func toolDenyIdentByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// toolDenyShellArgs reads the options of bash, sh or zsh. It returns the
// text of -c when there is one, and otherwise whether the shell reads its
// commands from standard input: with -s, or with no script file named.
func toolDenyShellArgs(args []string) (inline string, stdin bool) {
	i := 0
	for ; i < len(args) && (strings.HasPrefix(args[i], "-") || strings.HasPrefix(args[i], "+")); i++ {
		a := args[i]
		if a == "-o" || a == "+o" || a == "-O" || a == "+O" {
			i++
			continue
		}
		if a[0] == '-' && !strings.HasPrefix(a, "--") {
			if strings.Contains(a, "c") {
				if i+1 < len(args) {
					inline = args[i+1]
				}
				return inline, false
			}
			stdin = stdin || strings.Contains(a, "s")
		}
	}
	return "", stdin || i >= len(args)
}

// toolDenySendsNothing reports a kill, pkill or killall that signals no
// process: it asks for help or a version, probes with signal 0 or, for
// killall, only lists (-l), shows (-s) or describes (-d) what it would do.
//
// Each word counts only where the tool reads it. --help, --version and -0
// count as the first argument, where kill and pkill take their signal: later
// they are a pattern, an operand or a usage error. killall reads options up
// to its first operand, so its -0, -l, -s and -d count anywhere before it,
// the values of -u, -t and -c stepped over. A -s whose value is a signal,
// as toolDenyKillallSignal reads it, is Linux killall's "-s SIGNAL", which
// sends it unless a later option only lists or shows: its value is stepped
// over too.
func toolDenySendsNothing(name string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if a := args[0]; a == "--help" || a == "--version" || a == "-0" {
		return true
	}
	if name != "killall" {
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' || a[1] == '-' {
			return false // the first operand, or "--"
		}
		if a == "-0" {
			return true
		}
		if _, signal := toolDenySignal(a[1:]); signal {
			continue
		}
		if _, at, signal := toolDenyKillallSignal(args, i); signal {
			if at == len(a)-1 {
				i++ // the value is the next word
			}
			continue
		}
		if strings.ContainsAny(a[1:], "lsd") {
			return true
		}
		if len(a) == 2 && strings.IndexByte("utc", a[1]) >= 0 {
			i++
		}
	}
	return false
}

// toolDenyKillallSignal reads the -s in killall's option word args[i] as
// Linux killall's "-s SIGNAL". The value is the rest of the word, or the
// next word when nothing follows the s, and a group such as -vs reads as
// its letters given separately: an -l or -d before the s still only lists
// or shows. It returns the signal and the index of the s in the word, and
// false when the word holds no -s whose value is a signal.
func toolDenyKillallSignal(args []string, i int) (sig string, at int, ok bool) {
	a := args[i]
	at = strings.IndexByte(a, 's')
	if at <= 0 || strings.ContainsAny(a[1:at], "ld") {
		return "", 0, false
	}
	value := a[at+1:]
	if value == "" && i+1 < len(args) {
		value = args[i+1]
	}
	sig, ok = toolDenySignal(value)
	return sig, at, ok
}

// kill fires host-pkill for a kill that reaches every process the caller
// may signal (owner decision 59026 option (a), wi_029d1d82821b8513):
//   - one whose operand is the target -1, read after kill's signal word (the
//     first argument when it is -SIGNAL, -NUMBER, or -s or -n with its value)
//     and one "--". So kill -9 -1, kill -TERM -1, kill -- -1 and kill -1 -1
//     fire, and kill -1 12345, a HUP to one PID, does not;
//   - one a word of which holds a $( ) or backtick substitution running
//     pgrep (in.pgrepSub), whatever options the pgrep has: kill $(pgrep -f
//     node) and kill "$(pgrep -P $$ sleep)" both fire. A PID from $! or a
//     recorded PID is the safe form;
//   - one a word of which holds a substitution that filters a ps listing
//     with grep, awk or sed (in.psSub, wi_24d427e326911404): kill $(ps aux |
//     grep node | awk '{print $2}'), or that runs a wide ps listing, as
//     toolDenyPsWide reads its options (wi_9abac23013520426): kill $(ps -o
//     pid=). kill $(ps -o pid= -p 123) is narrowed to one PID, filters
//     nothing and does not fire;
//   - one whose operand expands a loop variable in c.lists: the NAME of a
//     for loop over either substitution, or a variable a read fed by pgrep
//     sets (wi_24d427e326911404), or by a filtered ps listing, piped in or
//     on its loop's done, or by either on the done of a loop in a brace
//     group or subshell given that input (wi_135bd8782614e590).
//
// The summary holds fixed words only: kill, its signal when it is a known
// one, -1, $(pgrep) or $(ps), and a count of the rest; for a loop variable,
// the loop's summary. A kill whose standard input is a filtered ps listing
// or a wide one (in.psFed), directly or through xargs, fires in
// command, before this.
func (c *toolDenyScan) kill(args []string, in toolDenyStdin) {
	sum := toolDenySum{}
	sum.add("kill")
	i := 0
	if len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && args[0] != "--" {
		word := args[0][1:]
		if args[0] == "-s" || args[0] == "-n" {
			word = ""
			if i++; i < len(args) {
				word = args[i]
			}
		}
		if sig, ok := toolDenySignal(word); ok {
			sum.add("-" + sig)
		} else {
			sum.omitted++
		}
		i++
	}
	if i < len(args) && args[i] == "--" {
		i++
	}
	all, looped := false, false
	var list toolDenyList
	for _, a := range args[min(i, len(args)):] {
		all = all || len(a) > 1 && a[0] == '-' && toolDenyDigits(a[1:]) && strings.TrimLeft(a[1:], "0") == "1"
		if !looped && len(c.lists) > 0 {
			list, looped = c.listed(a)
		}
	}
	switch {
	case all:
		sum.add("-1")
		sum.omitted += len(args) - min(i, len(args)) - 1
		c.add(toolDenyHostPkill, "kill", sum)
	case in.pgrepSub, in.psSub:
		kind, word := "pgrep", "$(pgrep)"
		if !in.pgrepSub {
			kind, word = "ps", "$(ps)"
		}
		sum = toolDenySum{}
		sum.add("kill")
		sum.add(word)
		sum.omitted += len(args)
		c.add(toolDenyHostPkill, kind, sum)
	case looped:
		c.add(toolDenyHostPkill, list.kind, list.sum)
	}
}

// toolDenyRefuses reports whether a set of would-deny matches is refused:
// only host-pkill is (owner decision 59026 option (a)). The other rules stay
// report-only.
func toolDenyRefuses(matches []toolDenyMatch) bool {
	for _, m := range matches {
		if m.rule == toolDenyHostPkill {
			return true
		}
	}
	return false
}

// The options of macOS pkill and pgrep that take a value, attached or as
// the next word, and the ones of those that narrow the match: to a parent,
// a process group, a real group, a session, a terminal or a pid file. -u and
// -U narrow it to users unless toolDenyUser.wide says otherwise.
const (
	toolDenyPkillValued  = "FGMNPUcdgstu"
	toolDenyPkillScoping = "FGPgst"
)

// pkillScope reads the options of pkill or pgrep as macOS getopt does: up
// to the first word that is not an option, or "--". Every later word is a
// pattern however it is spelled, so pkill -f node -u 501 has the three
// patterns node, -u and 501 and is not narrowed (the pkill of 2026-11-03,
// bug wi_de679d2a42cdaec2). A group such as -fu reads as its letters given
// separately, and a letter that takes a value ends its word: the value is
// the rest of the word or, when nothing follows, the next word. A -v among
// the options inverts the selection, so every process the pattern and the
// other options do not select is signalled: with it no option narrows the
// match (bug wi_28df1ec85544c660). It returns the match's summary and whether
// no option narrows it.
func (c *toolDenyScan) pkillScope(name string, args []string) (sum toolDenySum, wide bool) {
	sum.add(name)
	narrowed, inverted := false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || len(a) < 2 || a[0] != '-' {
			sum.omitted += len(args) - i // "--" or the first pattern, and the rest
			break
		}
		if strings.HasPrefix(a, "--") {
			sum.omitted++
			continue
		}
		if sig, ok := toolDenySignal(a[1:]); ok {
			sum.add("-" + sig)
			continue
		}
		at := strings.IndexAny(a[1:], toolDenyPkillValued) + 1
		if at == 0 {
			inverted = inverted || strings.IndexByte(a, 'v') > 0
			sum.flags(a, "fxinolav")
			continue
		}
		inverted = inverted || strings.IndexByte(a[:at], 'v') > 0 // a v in the value is not an option
		value := a[at+1:]
		if value == "" && i+1 < len(args) {
			i++
			value = args[i]
			sum.omitted++
		}
		switch letter := a[at]; {
		case letter == 'u' || letter == 'U':
			narrowed = narrowed || !c.self.wide(value)
		case strings.IndexByte(toolDenyPkillScoping, letter) >= 0:
			narrowed = true
		}
		sum.flags(a[:at+1], "fxinolav") // the valued letter is not one: the word is counted
	}
	return sum, inverted || !narrowed
}

// toolDenyPkillEnd returns the index in args of pkill's first pattern, or
// of "--", reading options as pkillScope does: the value of a letter that
// takes one, as the next word, is stepped over. It is len(args) when every
// word is an option or a value.
func toolDenyPkillEnd(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || len(a) < 2 || a[0] != '-' {
			return i
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		if _, ok := toolDenySignal(a[1:]); ok {
			continue
		}
		if at := strings.IndexAny(a[1:], toolDenyPkillValued) + 1; at > 0 && at == len(a)-1 {
			i++ // the value is the next word
		}
	}
	return len(args)
}

// pkill fires host-pkill unless an option narrows the match, as pkillScope
// reads pkill's options, or for killall to a user or terminal, or only
// lists. A killall -s whose value is a signal sends it and narrows nothing.
// killall's options end at its first operand, as toolDenySendsNothing reads
// them: a later word is an operand however it is spelled.
func (c *toolDenyScan) pkill(name string, args []string) {
	if name != "killall" {
		if sum, wide := c.pkillScope(name, args); wide {
			c.add(toolDenyHostPkill, name, sum)
		}
		return
	}
	scoping, flags := "utls", "eIqvwm" // -l lists signals, a show-only -s only shows what it would do
	sum := toolDenySum{}
	sum.add(name)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			sum.omitted += len(args) - i
			break
		}
		if len(a) < 2 || a[0] != '-' || strings.HasPrefix(a, "--") {
			sum.omitted += len(args) - i
			break
		}
		if sig, ok := toolDenySignal(a[1:]); ok {
			sum.add("-" + sig)
			continue
		}
		if a == "-c" && i+1 < len(args) {
			sum.omitted += 2 // -c and the name it limits the match to
			i++
			continue
		}
		if sig, at, ok := toolDenyKillallSignal(args, i); ok {
			// Only the letters before the s are options; the rest is the value.
			if strings.ContainsAny(a[1:at], scoping) {
				return
			}
			sum.flags(a[:at], flags)
			sum.add("-" + sig)
			if at == len(a)-1 {
				i++ // the value is the next word
			}
			continue
		}
		if strings.ContainsAny(a[1:], scoping) {
			return
		}
		sum.flags(a, flags)
	}
	c.add(toolDenyHostPkill, name, sum)
}

// deployer fires deployer-signal for a signalling command whose own words
// name the deployer's tmux session. For tmux, sub is the subcommand and at
// the index of its word; the caller has checked that its target is named.
// pkill's options end where pkillScope ends them: a later word spelled as
// an option is a pattern and is counted, not named.
func (c *toolDenyScan) deployer(name, kind, sub string, at int, args []string) {
	named := false
	for _, a := range args {
		if strings.Contains(a, toolDenyDeployerPrefix) {
			named = true
			break
		}
	}
	if !named {
		return
	}
	flags := ""
	switch name {
	case "pkill":
		flags = "fxinola"
	case "killall":
		flags = "eIqvwm"
	case "tmux":
		flags = "t"
	}
	sum := toolDenySum{}
	sum.add(name)
	skip := 0
	if sub != "" {
		sum.add(sub)
		// The words before the subcommand, and the word itself, are tmux's own.
		sum.omitted += at
		skip = at + 1
	}
	named = false
	end := len(args) // pkill only: where its options end
	if name == "pkill" {
		end = toolDenyPkillEnd(args)
	}
	for i := skip; i < len(args); i++ {
		a := args[i]
		ended := i >= end
		switch {
		case toolDenyDeployerName(a):
			sum.add(a)
			named = true
		case strings.Contains(a, toolDenyDeployerPrefix):
			if !named {
				sum.add(toolDenyDeployerPrefix)
				named = true
			}
			sum.omitted++
		case !ended && len(a) > 1 && a[0] == '-' && !strings.HasPrefix(a, "--"):
			if sig, ok := toolDenySignal(a[1:]); ok && name != "tmux" {
				sum.add("-" + sig)
			} else {
				sum.flags(a, flags)
			}
		default:
			sum.omitted++
		}
	}
	c.add(toolDenyDeployer, kind, sum)
}

// tmux fires deployer-signal for the first of its commands that ends or
// types into a session and whose target, the value of -t, names the
// deployer. One call may hold several commands, separated by a ";" word.
func (c *toolDenyScan) tmux(args []string) {
	i := 0
	for ; i < len(args) && len(args[i]) > 1 && args[i][0] == '-'; i++ {
		if a := args[i]; len(a) == 2 && strings.IndexByte("LSfcT", a[1]) >= 0 {
			i++
		}
	}
	for i < len(args) {
		end := i
		for end < len(args) && args[end] != ";" {
			end++
		}
		if sub := toolDenyTmuxCommands[args[i]]; sub != "" && toolDenyTmuxTarget(args[i+1:end]) {
			c.deployer("tmux", "tmux-"+sub, sub, i, args)
			return
		}
		i = end + 1
	}
}

// toolDenyTmuxTarget reports whether the options of one tmux command give a
// target that names the deployer. The words after the options, such as the
// keys of send-keys, are not a target.
func toolDenyTmuxTarget(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' || a == "--" {
			break
		}
		// The first letter that takes a value ends the option letters.
		at := strings.IndexAny(a, "tNce")
		if at < 0 {
			continue
		}
		value := a[at+1:]
		if value == "" && i+1 < len(args) {
			i++
			value = args[i]
		}
		if a[at] == 't' && strings.Contains(value, toolDenyDeployerPrefix) {
			return true
		}
	}
	return false
}

// npm fires old-site-deploy for `run deploy:static` or `run-script
// deploy:static`, with any options before either word. yarn runs a script
// named without `run` too.
func (c *toolDenyScan) npm(name string, args []string) {
	sum := toolDenySum{}
	sum.add(name)
	i := 0
	options := func() {
		for i < len(args) && strings.HasPrefix(args[i], "-") {
			a := args[i]
			i++
			opt, _, attached := strings.Cut(a, "=")
			if opt == "--prefix" {
				sum.add(opt)
			} else {
				sum.omitted++
			}
			if !attached && toolDenyNpmValued[a] && i < len(args) {
				i++
				sum.omitted++
			}
		}
	}
	options()
	if i < len(args) && (args[i] == "run" || args[i] == "run-script") {
		sum.add(args[i])
		i++
		options()
	} else if name != "yarn" {
		return
	}
	if i >= len(args) || args[i] != "deploy:static" {
		return
	}
	sum.add("deploy:static")
	sum.omitted += len(args) - i - 1
	c.add(toolDenyOldSite, "npm-run", sum)
}

// node fires old-site-deploy when the script it runs is deploy-static.mjs.
// A syntax check or an inline script, asked for before the file name, does
// not run it. What follows the name is the script's own and changes nothing.
func (c *toolDenyScan) node(args []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			switch a {
			case "--check", "-c", "-e", "--eval", "-p", "--print":
				return
			}
			if toolDenyNodeValued[a] {
				i++
			}
			continue
		}
		if toolDenyBase(a) != "deploy-static.mjs" {
			return
		}
		sum := toolDenySum{}
		sum.add("node")
		sum.add("deploy-static.mjs")
		sum.omitted += len(args) - 1
		c.add(toolDenyOldSite, "node-script", sum)
		return
	}
}

// ssh fires truenas-tailscale when the destination is the TrueNAS host and
// the remote command names tailscale. The remote command of any ssh is also
// classified as shell text of its own. A heredoc is the remote command when
// none is given, or when the one given is a shell reading its standard input.
func (c *toolDenyScan) ssh(args []string, depth int, in toolDenyStdin) {
	sum := toolDenySum{}
	sum.add("ssh")
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' {
			break
		}
		if a == "--" {
			i++
			break
		}
		if len(a) == 2 && strings.IndexByte("opilt", a[1]) >= 0 {
			sum.add(a)
		} else {
			sum.omitted++
		}
		// The first letter that takes a value ends the option letters; the
		// value is the rest of the word or, when nothing is left, the next.
		if at := strings.IndexAny(a[1:], "bcDEeFIiJLlmOopQRSWwB"); at == len(a)-2 && i+1 < len(args) {
			i++
			sum.omitted++
		}
	}
	if i >= len(args) {
		return
	}
	host := args[i]
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	}
	remote := strings.Join(args[i+1:], " ")
	if in.doc != "" {
		shell := toolDenyCommandWords(strings.Fields(remote))
		stdin := len(shell) == 0
		if !stdin && (toolDenyBase(shell[0]) == "bash" || toolDenyBase(shell[0]) == "sh" || toolDenyBase(shell[0]) == "zsh") {
			_, stdin = toolDenyShellArgs(shell[1:])
		}
		if stdin {
			remote = in.doc
		}
	}
	label := ""
	if strings.Contains(strings.ToLower(host), "truenas") {
		label = "truenas"
	}
	for _, addr := range toolDenyTrueNASAddrs {
		if host == addr {
			label = addr
		}
	}
	if label != "" && strings.Contains(strings.ToLower(remote), "tailscale") {
		sum.add(label)
		sum.add("tailscale")
		fields := strings.Fields(remote)
		sum.omitted += len(fields)
		for at, field := range fields {
			if strings.ToLower(toolDenyBase(field)) != "tailscale" {
				continue
			}
			sum.omitted--
			if at+1 < len(fields) && toolDenyTailscaleCommands[fields[at+1]] {
				sum.add(fields[at+1])
				sum.omitted--
			}
			break
		}
		c.add(toolDenyTrueNAS, "ssh", sum)
	}
	c.nested(remote, depth)
}

// toolDenySum builds a summary from words the classifier chose. Callers pass
// add a fixed word or a value checked against a fixed form; everything else
// is counted, not kept.
type toolDenySum struct {
	parts   []string
	omitted int
}

func (s *toolDenySum) add(part string) {
	if len(s.parts) >= toolDenyMaxParts {
		s.omitted++
		return
	}
	s.parts = append(s.parts, part)
}

// flags adds each letter of an option word when all are in the allowed set,
// and counts the word otherwise. An option's value is never a letter here.
func (s *toolDenySum) flags(word, allowed string) {
	for i := 1; i < len(word); i++ {
		if strings.IndexByte(allowed, word[i]) < 0 {
			s.omitted++
			return
		}
	}
	for i := 1; i < len(word); i++ {
		s.add("-" + word[i:i+1])
	}
}

func (s toolDenySum) done() []string {
	if s.omitted > 0 {
		return append(s.parts, fmt.Sprintf("(+%d args)", s.omitted))
	}
	return s.parts
}

// toolDenySignal reports a signal option's canonical text: a number from 1
// to 31, or a known name without its SIG prefix.
func toolDenySignal(s string) (string, bool) {
	if len(s) == 0 || len(s) > 9 {
		return "", false
	}
	if s[0] >= '0' && s[0] <= '9' {
		n := 0
		for i := 0; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				return "", false
			}
			n = n*10 + int(s[i]-'0')
		}
		if n < 1 || n > 31 {
			return "", false
		}
		return fmt.Sprint(n), true
	}
	name := strings.TrimPrefix(strings.ToUpper(s), "SIG")
	return name, toolDenySignals[name]
}

// toolDenyDeployerName reports whether a whole word is a deployer session
// name: tt-deployer alone or with one suffix of lower-case letters and
// digits, at most 32.
func toolDenyDeployerName(word string) bool {
	rest, ok := strings.CutPrefix(word, toolDenyDeployerPrefix)
	if !ok || rest == "" {
		return ok
	}
	if rest[0] != '-' || len(rest) < 2 || len(rest) > 33 {
		return false
	}
	for i := 1; i < len(rest); i++ {
		if c := rest[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func toolDenyBase(word string) string {
	return word[strings.LastIndexByte(word, '/')+1:]
}

func toolDenyAssignment(word string) bool {
	for i := 0; i < len(word); i++ {
		c := word[i]
		if c == '=' {
			return i > 0
		}
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return false
}

// toolDenyCommandWords drops what stands before the command a simple
// command really runs: assignments, shell keywords and wrapper commands
// with their own options.
func toolDenyCommandWords(words []string) []string {
	for n := 0; n < 8; n++ {
		for len(words) > 0 && toolDenyAssignment(words[0]) {
			words = words[1:]
		}
		if len(words) == 0 {
			return nil
		}
		switch toolDenyBase(words[0]) {
		case "if", "then", "else", "elif", "do", "while", "until", "!", "nohup":
			words = words[1:]
		case "sudo":
			words = toolDenySkipOptions(words[1:], "ughpCDRTU")
		case "env":
			words = toolDenySkipOptions(words[1:], "uCSP")
		case "command":
			if len(words) > 1 && (strings.HasPrefix(words[1], "-v") || strings.HasPrefix(words[1], "-V")) {
				return nil // a lookup, nothing runs
			}
			words = toolDenySkipOptions(words[1:], "")
		case "builtin": // runs the shell's own kill, read or eval (wi_24d427e326911404)
			words = toolDenySkipOptions(words[1:], "")
		case "exec":
			words = toolDenySkipOptions(words[1:], "a")
		case "time":
			words = toolDenySkipOptions(words[1:], "")
		case "nice":
			words = toolDenySkipOptions(words[1:], "n")
		case "timeout":
			if words = toolDenySkipOptions(words[1:], "sk"); len(words) > 0 {
				words = words[1:] // the duration
			}
		case "xargs":
			words = toolDenySkipOptions(words[1:], "InPLsEdaJRS")
		default:
			return words
		}
	}
	return words
}

// toolDenySkipOptions drops leading option words. valued holds the short
// options that take a value, attached or as the next word.
func toolDenySkipOptions(words []string, valued string) []string {
	for len(words) > 0 {
		w := words[0]
		if len(w) < 2 || w[0] != '-' {
			break
		}
		words = words[1:]
		if w == "--" {
			break
		}
		if strings.HasPrefix(w, "--") {
			if toolDenyWrapperValued[w] && len(words) > 0 {
				words = words[1:]
			}
			continue
		}
		if at := strings.IndexAny(w[1:], valued); valued != "" && at == len(w)-2 && len(words) > 0 {
			words = words[1:]
		}
	}
	return words
}

// toolDenyParser splits shell text into simple commands, each a list of
// words with the quoting removed. Text inside quotes is part of a word and
// never a command, and neither are the words of an array literal, a case
// pattern, a [[ ]] condition or an arithmetic (( )). A heredoc body is kept
// for the command it feeds and is otherwise skipped. A substitution is kept,
// as written, in the word that holds it and its commands are listed too.
type toolDenyParser struct {
	s     string
	cmds  [][]string
	stdin map[int]toolDenyStdin // by index in cmds, for the commands that are fed
	// By index in cmds, the commands one of whose words holds a substitution
	// that runs pgrep, however deep (wi_029d1d82821b8513).
	pgreps map[int]bool
	// The same for a substitution that filters a ps listing: a grep, awk or
	// sed that ps pipes into, directly or through other commands
	// (wi_24d427e326911404), or a wide ps listing (psFilters).
	psLists map[int]bool
	// By index in cmds: psPipes, a ps or a command a ps pipeline pipes into;
	// psFilters, a grep, awk or sed among those, or a ps whose listing
	// toolDenyPsWide calls wide: with no filter it picks all it lists
	// (wi_9abac23013520426).
	psPipes, psFilters map[int]bool
	// The caller's own user, for a ps -u or -U. The zero value, which the
	// other readers of the parser leave, takes every user as the caller's.
	self toolDenyUser
	// By index in cmds, the commands whose standard input is a process
	// substitution or a here-string that runs pgrep (toolDenyFromPgrep) or
	// filters a ps listing (toolDenyFromPs): done < <(pgrep node), done <<<
	// "$(pgrep node)" (wi_24d427e326911404), done < <(ps aux | grep node)
	// (wi_135bd8782614e590).
	stdinSources map[int]byte
	// The brace groups and subshells given such input, which passes to each
	// done in them with no redirect of its own (wi_135bd8782614e590).
	groups []toolDenyGroup
	// By index in cmds, the commands whose standard input is a process
	// substitution, whatever it runs: done < <(cat job.pid).
	procStdin map[int]bool
	scanned   int  // bytes read looking for the end of an arithmetic
	failed    bool // substitutions nested too deep to follow
}

// toolDenyGroup is a brace group or subshell, the commands cmds[start:end],
// whose standard input is from toolDenyFrom bits from.
type toolDenyGroup struct {
	start, end int
	from       byte
}

// The sources of a command's standard input that toolDenyParser.stdinSources
// records, as bits.
const (
	toolDenyFromPgrep byte = 1 << iota
	toolDenyFromPs
)

// toolDenyStdin is what a simple command's standard input is known to be.
type toolDenyStdin struct {
	fed  bool   // a pipe, a redirect or a heredoc feeds it
	doc  string // the body of its heredoc
	from int    // 1 + the index in cmds of the command that pipes into it, or 0
	// The pipeline that feeds it filters a ps listing: a ps pipes into a
	// grep, awk or sed, which pipes into it, directly or through other
	// commands (wi_135bd8782614e590); or a wide ps listing pipes into it
	// the same way (wi_9abac23013520426).
	psFed bool
	// Set by the scan, not the parser: a pgrep that pipes into it.
	pgrep *toolDenyPgrep
	// Not about standard input: one of its words holds a substitution that
	// runs pgrep, from the parser's pgreps, or one that filters a ps
	// listing, from its psLists.
	pgrepSub, psSub bool
	// Set by the scan from the parser's sourceLoops: its own standard input,
	// or that of a while or until loop's done it is inside, is a process
	// substitution or here-string that runs pgrep (loopPgrep) or filters a
	// ps listing (loopPs).
	loopPgrep, loopPs bool
}

// sources reports, as toolDenyFrom bits, whether a command listed from index
// from on runs pgrep or filters a ps listing, or is a wide ps listing
// (psFilters).
func (p *toolDenyParser) sources(from int) (found byte) {
	for i := min(from, len(p.cmds)); i < len(p.cmds) && found != toolDenyFromPgrep|toolDenyFromPs; i++ {
		if words := toolDenyCommandWords(p.cmds[i]); len(words) > 0 && toolDenyBase(words[0]) == "pgrep" {
			found |= toolDenyFromPgrep
		}
		if p.psFilters[i] {
			found |= toolDenyFromPs
		}
	}
	return found
}

func (p *toolDenyParser) stdinFrom(cmd int, from byte) {
	if p.stdinSources == nil {
		p.stdinSources = map[int]byte{}
	}
	p.stdinSources[cmd] |= from
}

// groupFrom records the standard input of a brace group or subshell, the
// commands cmds[start:end]: { while read p; do kill $p; done; } < <(pgrep
// node) (wi_135bd8782614e590). sourceLoops passes it to each done in the
// group that has no redirect of its own.
func (p *toolDenyParser) groupFrom(start, end int, from byte) {
	if end > start {
		p.groups = append(p.groups, toolDenyGroup{start, end, from})
	}
}

// sourceLoops returns, by index in cmds, the toolDenyFrom bits of the
// standard input of a command: its own (stdinSources), or that of a while
// or until loop's done it is inside; or nil when no command's is from pgrep
// or a filtered ps. A done with no redirect of its own inside a group in
// p.groups takes the group's. A read there is fed by it although the parser
// lists the source after the loop's kill, or before the done. Loops are
// matched to their done by nesting, for and select loops included.
// Difference arrays per source, for the loops and for the groups, keep the
// marking linear however deep they nest.
func (p *toolDenyParser) sourceLoops() []byte {
	if len(p.stdinSources) == 0 && len(p.groups) == 0 {
		return nil
	}
	var diff, cover [2][]int // by bit: toolDenyFromPgrep, toolDenyFromPs
	for b := range diff {
		diff[b] = make([]int, len(p.cmds)+1)
		cover[b] = make([]int, len(p.cmds)+1)
	}
	for _, g := range p.groups {
		for b := range cover {
			if g.from&(1<<b) != 0 {
				cover[b][g.start]++
				cover[b][min(g.end, len(p.cmds))]--
			}
		}
	}
	var covered [2]int // the groups with each source around the command
	var open []int     // the index of each loop's first command, or -1 for for or select
	for i, words := range p.cmds {
		for b := range covered {
			covered[b] += cover[b][i]
		}
		if len(words) > 0 && words[0] == "done" {
			from := p.stdinSources[i]
			if !p.stdin[i].fed && !p.procStdin[i] {
				for b := range covered {
					if covered[b] > 0 {
						from |= 1 << b
					}
				}
			}
			if n := len(open); n > 0 {
				if at := open[n-1]; at >= 0 {
					for b := range diff {
						if from&(1<<b) != 0 {
							diff[b][at]++
							diff[b][i]--
						}
					}
				}
				open = open[:n-1]
			}
			continue
		}
		for _, w := range words {
			if w == "while" || w == "until" {
				open = append(open, i)
				break
			}
			if w == "for" || w == "select" {
				open = append(open, -1)
				break
			}
			if !toolDenyLeads(w) {
				break
			}
		}
	}
	in := make([]byte, len(p.cmds))
	for b := range diff {
		for i, n := 0, 0; i < len(p.cmds); i++ {
			if n += diff[b][i]; n > 0 {
				in[i] |= 1 << b
			}
		}
	}
	for i, from := range p.stdinSources {
		in[i] |= from // read p < <(pgrep node) with no loop
	}
	return in
}

// toolDenyFilters are the commands that pick PIDs out of a ps listing.
var toolDenyFilters = map[string]bool{
	"grep": true, "egrep": true, "fgrep": true, "awk": true, "gawk": true, "mawk": true, "nawk": true, "sed": true, "gsed": true,
}

// The option letters of ps: those that take a value, attached or as the next
// word, in a word with a dash and in a BSD word, where u is a format and
// takes none; those that make a listing wide whatever else it selects
// (every process, every user's with a terminal, by command name, or the
// selection inverted); and those that narrow it with their value: by
// process group or session, PID or terminal, and -u or -U unless
// toolDenyUser.wide calls the value wide.
const (
	toolDenyPsValued     = "CGOUgoptu"
	toolDenyPsBSDValued  = "GOUopt"
	toolDenyPsAll        = "ACNadex"
	toolDenyPsNarrow     = "gptuU"
	toolDenyPsBSDNarrow  = "ptU"
	toolDenyPsUnreadable = "$`" // an option letter or long name that is one is not read
)

// toolDenyPsWide reports whether the options of a ps, args, leave its
// listing wide (wi_9abac23013520426): a listing is wide unless its
// selection is narrow. Narrow means it selects only by PID (-p, --pid or a
// bare PID word such as 123 or 123,456), by parent (--ppid), by process
// group or session (-g), by terminal (-t), or by users all known not to be
// the caller (-u or -U with a value self.wide does not call wide). So a
// listing with no selection, plain ps or ps -o pid=, is wide. These make it
// wide beside any narrow one: -A, -e or -x, which select every process or
// every process of the caller, -d, every process but session leaders, -a,
// -C, a -u or -U value that is the
// caller's, and -N or --deselect, which invert the selection; ps -A -p 1
// lists every process. Options are read by letter, inside a group such as
// -ef, -eo or -ax too, and a word with no dash that is not a PID word is a
// BSD word of options, such as ax, aux or x. A letter that takes a value
// ends its word: the value is the rest of the word or, when nothing
// follows, the next word, and its letters are not options, so -o pid=,time=
// selects nothing. A long option other than --pid, --ppid and --deselect
// is stepped over with the next word when that has no dash and the option
// no "=". After "--" only PID words are read.
//
// An option letter, or a long option's name, that is a variable or a
// substitution, such as $PS_OPTS or -$FLAGS, cannot be read; a value can,
// so -p $PID and --ppid=$$ still narrow. Unless an option that can be read
// makes the listing wide, a listing with one that cannot is taken as
// narrow, as the check took every ps with no filter before this item.
func toolDenyPsWide(args []string, self toolDenyUser) bool {
	narrow, unread, operands := false, false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case toolDenyPsPIDs(a):
			narrow = true
			continue
		case operands:
			continue
		case a == "--":
			operands = true
			continue
		case strings.HasPrefix(a, "--"):
			name, _, valued := strings.Cut(a[2:], "=")
			if strings.ContainsAny(name, toolDenyPsUnreadable) {
				unread = true
				continue
			}
			if name == "deselect" {
				return true
			}
			if !valued && i+1 < len(args) && (name == "pid" || name == "ppid" || !strings.HasPrefix(args[i+1], "-")) {
				i++
			}
			narrow = narrow || name == "pid" || name == "ppid"
			continue
		}
		letters, valued, narrows := a, toolDenyPsBSDValued, toolDenyPsBSDNarrow
		if a != "" && a[0] == '-' {
			letters, valued, narrows = a[1:], toolDenyPsValued, toolDenyPsNarrow
		}
		for j := 0; j < len(letters); j++ {
			letter := letters[j]
			if strings.IndexByte(toolDenyPsUnreadable, letter) >= 0 {
				unread = true // the rest of the word is not read
				break
			}
			if strings.IndexByte(toolDenyPsAll, letter) >= 0 {
				return true
			}
			if strings.IndexByte(valued, letter) < 0 {
				continue
			}
			value := letters[j+1:]
			if value == "" && i+1 < len(args) {
				i++
				value = args[i]
			}
			if (letter == 'u' || letter == 'U') && self.wide(value) {
				return true
			}
			narrow = narrow || strings.IndexByte(narrows, letter) >= 0
			break
		}
	}
	return !narrow && !unread
}

// toolDenyPsPIDs reports whether a word is a bare list of PIDs: digits,
// commas between them allowed.
func toolDenyPsPIDs(word string) bool {
	digits := false
	for i := 0; i < len(word); i++ {
		switch c := word[i]; {
		case c >= '0' && c <= '9':
			digits = true
		case c != ',':
			return false
		}
	}
	return digits
}

// toolDenySpecial marks the bytes that can end a run of plain word text.
var toolDenySpecial = func() (special [256]bool) {
	for _, c := range []byte("`)( \t\r\n;|&<>#{}\\'\"$") {
		special[c] = true
	}
	return
}()

type toolDenyHeredoc struct {
	end   string
	tabs  bool // <<-: leading tabs are stripped from the terminator line
	stdin bool // it is standard input, not another descriptor
	cmd   int  // the index in cmds of the command it feeds, or -1
}

// toolDenyLeads reports whether a word is a shell keyword that leaves the
// next word at the start of a command.
func toolDenyLeads(word string) bool {
	switch word {
	case "if", "then", "else", "elif", "do", "while", "until", "!", "time":
		return true
	}
	return false
}

// toolDenyArrayName reports whether a word is NAME= or NAME+=, which an
// opening parenthesis turns into an array assignment.
func toolDenyArrayName(word string) bool {
	name, ok := strings.CutSuffix(word, "=")
	return ok && toolDenyAssignment(strings.TrimSuffix(name, "+")+"=")
}

// parse reads from pos to the terminator of a substitution, ')' or '`', or
// to the end of the text when term is 0. It returns the terminator's index.
func (p *toolDenyParser) parse(pos int, term byte, nest int) int {
	s := p.s
	var (
		words    []string
		word     strings.Builder
		inWord   bool
		skipNext bool // the next word is a redirect's target
		heredocs []toolDenyHeredoc
		docsFrom int  // heredocs[docsFrom:] were opened by the command being read
		fed      bool // the command being read has its standard input redirected
		piped    bool // the command before this one pipes into it
		pipeFrom int  // then 1 + its index in cmds
		parens   int
		array    bool // inside NAME=( ), whose words are values
		cases    int  // case statements not yet closed by esac
		caseWait int  // words still to come before the "in" of a case
		pattern  bool // inside a case pattern list, up to its ")"
		cond     bool // inside [[ ]]
		pgrepSub bool // a substitution in the command's words runs pgrep
		psSub    bool // one filters a ps listing
		// Standard input from pgrep (wi_24d427e326911404): stdinRedir, the
		// redirect target skipNext waits for is standard input's; procIn, the
		// next "(" opens a process substitution that is that target, as in
		// done < <(pgrep node); procDepth, procCmd and procStart, the parens
		// depth of that substitution while it is open, the index of the
		// command it feeds and of its first command; hereFrom, the command
		// count when a <<< here-string opened, or -1; hereSources, the
		// toolDenyFrom bits of the here-string of the command being read.
		stdinRedir, procIn            bool
		hereSources                   byte
		procDepth, procCmd, procStart int
		hereFrom                      = -1
		// Brace groups and subshells (wi_135bd8782614e590): braces and
		// subshells, the command count at each open one, a subshell pushed
		// for every "(" that parens counts; group, a group spanning
		// cmds[groupStart:groupEnd] has just closed and no word has followed,
		// so a redirect now is the group's; procGroup, the open process
		// substitution feeds that group rather than procCmd; procNext, the
		// next "(" opens a process substitution, <( ) or >( ), and not a
		// subshell, whatever it feeds.
		braces, subshells          []int
		group, procGroup, procNext bool
		groupStart, groupEnd       int
		procGStart, procGEnd       int
		// Every word of the command so far is a keyword, so the next starts
		// a command. Kept as words grows, never found by reading them again.
		leads = true
	)
	endWord := func() {
		if !inWord {
			return
		}
		w := word.String()
		word.Reset()
		inWord = false
		if skipNext {
			skipNext, stdinRedir = false, false
			if hereFrom >= 0 {
				hereSources |= p.sources(hereFrom)
				hereFrom = -1
			}
			return
		}
		group = false
		switch {
		case array:
			return
		case pattern:
			if w == "esac" {
				cases--
				pattern = false
			}
			return
		case cond:
			cond = w != "]]"
		case caseWait > 0:
			if caseWait--; caseWait == 0 && w == "in" {
				cases++
				pattern = true
				words, leads = nil, true
				return
			}
		case w == "esac" && cases > 0 && len(words) == 0:
			cases--
			return
		case w == "case" && leads:
			caseWait = 2
		case w == "[[" && leads:
			cond = true
		}
		words = append(words, w)
		leads = leads && toolDenyLeads(w)
	}
	endCmd := func() {
		endWord()
		skipNext, stdinRedir, hereFrom = false, false, -1
		caseWait = 0
		switch {
		case hereSources == 0:
		case len(words) > 0:
			p.stdinFrom(len(p.cmds), hereSources)
		case group: // { …; } <<< "$(pgrep node)"
			p.groupFrom(groupStart, groupEnd, hereSources)
		}
		hereSources = 0
		if len(words) > 0 {
			if fed || piped {
				if p.stdin == nil {
					p.stdin = map[int]toolDenyStdin{}
				}
				in := toolDenyStdin{fed: true}
				if piped {
					in.from = pipeFrom
					in.psFed = p.psFilters[pipeFrom-1] || p.stdin[pipeFrom-1].psFed
				}
				p.stdin[len(p.cmds)] = in
			}
			for i := docsFrom; i < len(heredocs); i++ {
				if heredocs[i].stdin {
					heredocs[i].cmd = len(p.cmds)
				}
			}
			if pgrepSub {
				if p.pgreps == nil {
					p.pgreps = map[int]bool{}
				}
				p.pgreps[len(p.cmds)] = true
			}
			if psSub {
				if p.psLists == nil {
					p.psLists = map[int]bool{}
				}
				p.psLists[len(p.cmds)] = true
			}
			// A ps, or a command a ps pipeline pipes into; and a grep, awk or
			// sed fed that way, which filters the listing, or a wide ps
			// listing, which picks all it lists.
			if cmd := toolDenyCommandWords(words); len(cmd) > 0 {
				name := toolDenyBase(cmd[0])
				fromPs := piped && p.psPipes[pipeFrom-1]
				if name == "ps" || fromPs {
					if p.psPipes == nil {
						p.psPipes = map[int]bool{}
					}
					p.psPipes[len(p.cmds)] = true
				}
				if fromPs && toolDenyFilters[name] || name == "ps" && toolDenyPsWide(cmd[1:], p.self) {
					if p.psFilters == nil {
						p.psFilters = map[int]bool{}
					}
					p.psFilters[len(p.cmds)] = true
				}
			}
			p.cmds = append(p.cmds, words)
			words, leads = nil, true
			piped = false
		}
		docsFrom = len(heredocs)
		fed, pgrepSub, psSub = false, false, false
	}
	// expanded notes a substitution read since the command count was from
	// that runs pgrep, or that filters a ps listing or is a wide one
	// (p.psFilters). The commands it lists come after from, its own and those
	// nested in it, so each is looked at once per level it is in.
	expanded := func(from int) {
		for j := from; j < len(p.cmds) && !(pgrepSub && psSub); j++ {
			words := toolDenyCommandWords(p.cmds[j])
			if len(words) == 0 {
				continue
			}
			pgrepSub = pgrepSub || toolDenyBase(words[0]) == "pgrep"
			psSub = psSub || p.psFilters[j]
		}
	}
	for pos < len(s) {
		c := s[pos]
		if cond && strings.IndexByte("()|&<>", c) >= 0 {
			// Operators of the condition, unless it has just been closed.
			if !inWord || word.String() != "]]" {
				word.WriteByte(c)
				inWord = true
				pos++
				continue
			}
			endWord()
		}
		if c == ')' && (array || pattern) {
			endWord()
			array, pattern = false, false
			pos++
			continue
		}
		if pattern && (c == '|' || c == '(') {
			endWord()
			pos++
			continue
		}
		switch {
		case c == '`' && term == '`':
			endCmd()
			return pos
		case c == ')':
			if term == ')' && parens == 0 {
				endCmd()
				return pos
			}
			closing := procDepth > 0 && parens == procDepth
			opened := -1
			if parens > 0 {
				parens--
				if n := len(subshells); n > 0 {
					opened, subshells = subshells[n-1], subshells[:n-1]
				}
			}
			endCmd()
			group = false
			if closing {
				// The process substitution feeding procCmd's standard input,
				// or the group's before it, ends.
				procDepth = 0
				if from := p.sources(procStart); from != 0 {
					if procGroup {
						p.groupFrom(procGStart, procGEnd, from)
					} else {
						p.stdinFrom(procCmd, from)
					}
				}
			} else if opened >= 0 {
				group, groupStart, groupEnd = true, opened, len(p.cmds)
			}
			pos++
		case c == '(':
			proc, sub := procIn, !procNext
			procIn, procNext = false, false
			if !inWord && strings.HasPrefix(s[pos:], "((") {
				if end := p.arithmetic(pos+2, nest); end >= 0 {
					pos = end
					continue
				}
			}
			if inWord && !array && toolDenyArrayName(word.String()) {
				word.Reset()
				inWord = false
				array = true
				pos++
				continue
			}
			before, grouped := len(p.cmds), group
			endCmd()
			group = false
			parens++
			if sub {
				subshells = append(subshells, len(p.cmds))
			} else {
				subshells = append(subshells, -1) // <( ) or >( ): no group
			}
			if proc && procDepth == 0 && (len(p.cmds) > before || grouped) {
				// done < <(pgrep node), or } < <(pgrep node) after a group.
				procCmd, procDepth, procStart = len(p.cmds)-1, parens, len(p.cmds)
				procGroup, procGStart, procGEnd = !(len(p.cmds) > before), groupStart, groupEnd
				if !procGroup {
					if p.procStdin == nil {
						p.procStdin = map[int]bool{}
					}
					p.procStdin[procCmd] = true
				}
			}
			pos++
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
			pos++
		case c == '\n':
			endCmd()
			group = false
			pos = p.heredocs(pos+1, heredocs)
			heredocs, docsFrom = nil, 0
		case c == ';' || c == '|':
			endCmd()
			group = false
			pos++
			switch {
			case c == '|' && pos < len(s) && s[pos] == '|': // "||" is not a pipe
				pos++
			case c == '|':
				piped, pipeFrom = true, len(p.cmds)
			case cases > 0 && pos < len(s) && (s[pos] == ';' || s[pos] == '&'):
				// ";;", ";&" and ";;&" end a case clause: patterns follow.
				for pos < len(s) && (s[pos] == ';' || s[pos] == '&') {
					pos++
				}
				pattern = true
			}
		case c == '&':
			if pos+1 < len(s) && s[pos+1] == '>' { // &> and &>> redirect
				endWord()
				for pos++; pos < len(s) && s[pos] == '>'; pos++ {
				}
				skipNext = true
			} else {
				endCmd()
				group = false
				pos++
			}
		case c == '<' || c == '>':
			stdin := c == '<'
			// A standard-input redirect waits for its target: a "<(" here
			// is the process substitution of done < <(pgrep node).
			target := skipNext && stdinRedir && !inWord
			here := strings.HasPrefix(s[pos:], "<<<")
			if inWord && toolDenyDigits(word.String()) {
				stdin = stdin && word.String() == "0"
				word.Reset() // the descriptor number of 2>file
				inWord = false
			} else {
				endWord()
			}
			if strings.HasPrefix(s[pos:], "<<") && !strings.HasPrefix(s[pos:], "<<<") {
				var doc toolDenyHeredoc
				if pos, doc = toolDenyHeredocWord(s, pos+2); doc.end != "" {
					doc.cmd, doc.stdin = -1, stdin
					heredocs = append(heredocs, doc)
					fed = fed || stdin
				}
				continue
			}
			for pos++; pos < len(s) && strings.IndexByte("<>&|", s[pos]) >= 0; pos++ {
			}
			// <(command) and >(command) hold a command, not a file name.
			skipNext = pos >= len(s) || s[pos] != '('
			fed = fed || stdin && skipNext
			procIn = c == '<' && target && !skipNext
			procNext = !skipNext
			stdinRedir = stdin && skipNext
			if here && stdinRedir {
				hereFrom = len(p.cmds) // the commands of its word come after
			}
		case c == '#' && !inWord:
			for pos < len(s) && s[pos] != '\n' {
				pos++
			}
		case c == '{' && !inWord && (pos+1 == len(s) || strings.IndexByte(" \t\n", s[pos+1]) >= 0):
			endCmd()
			group = false
			braces = append(braces, len(p.cmds))
			pos++
		case c == '}' && !inWord:
			endCmd()
			group = false
			if n := len(braces); n > 0 {
				group, groupStart, groupEnd = true, braces[n-1], len(p.cmds)
				braces = braces[:n-1]
			}
			pos++
		case c == '\\':
			if pos+1 < len(s) && s[pos+1] != '\n' {
				word.WriteByte(s[pos+1])
				inWord = true
			}
			pos += 2
		case c == '\'':
			end := strings.IndexByte(s[pos+1:], '\'')
			if end < 0 {
				end = len(s) - pos - 1
			}
			word.WriteString(s[pos+1 : pos+1+end])
			inWord = true
			pos += end + 2
		case c == '"':
			from := len(p.cmds)
			pos = p.quoted(pos+1, &word, nest)
			expanded(from)
			inWord = true
		case c == '$' || c == '`':
			from := len(p.cmds)
			pos = p.expansion(pos, &word, nest, false)
			expanded(from)
			inWord = true
		default:
			end := pos + 1
			for end < len(s) && !toolDenySpecial[s[end]] {
				end++
			}
			word.WriteString(s[pos:end])
			inWord = true
			pos = end
		}
	}
	endCmd()
	return len(s)
}

// arithmetic reads the body of (( )) or $(( )) from pos and returns the
// index after its "))", or -1 when the text is not one: then the parentheses
// are subshells. Only the substitutions inside it hold commands, so a "<<"
// there is a shift and opens no heredoc. The bytes read are bounded over the
// whole text, so many unclosed openings cost no more than a few passes.
func (p *toolDenyParser) arithmetic(pos, nest int) int {
	s := p.s
	if p.scanned > 4*len(s)+1024 {
		return -1
	}
	end, depth := -1, 0
	i := pos
	for ; i < len(s) && end < 0; i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			} else if i+1 < len(s) && s[i+1] == ')' {
				end = i
			} else {
				p.scanned += i - pos
				return -1
			}
		case '\\':
			i++
		case '\'', '"':
			quote := strings.IndexByte(s[i+1:], s[i])
			if quote < 0 {
				quote = len(s)
			}
			i += quote + 1
		}
	}
	p.scanned += i - pos
	if end < 0 {
		return -1
	}
	var unused strings.Builder
	for i = pos; i < end; {
		if s[i] == '`' || s[i] == '$' && s[i+1] == '(' {
			i = p.expansion(i, &unused, nest, true)
			unused.Reset()
		} else {
			i++
		}
	}
	return end + 2
}

// quoted reads a double-quoted string and returns the index after it.
func (p *toolDenyParser) quoted(pos int, word *strings.Builder, nest int) int {
	s := p.s
	for pos < len(s) {
		switch c := s[pos]; c {
		case '"':
			return pos + 1
		case '\\':
			if pos+1 < len(s) {
				if next := s[pos+1]; strings.IndexByte("$`\"\\", next) >= 0 {
					word.WriteByte(next)
				} else if next != '\n' {
					word.WriteByte(c)
					word.WriteByte(next)
				}
			}
			pos += 2
		case '$', '`':
			pos = p.expansion(pos, word, nest, true)
		default:
			end := pos + 1
			for end < len(s) && strings.IndexByte("\"\\$`", s[end]) < 0 {
				end++
			}
			word.WriteString(s[pos:end])
			pos = end
		}
	}
	return len(s)
}

// expansion reads what starts with '$' or '`' and returns the index after
// it. A command substitution is written to the word as it stands, and its
// commands are parsed into the list.
func (p *toolDenyParser) expansion(pos int, word *strings.Builder, nest int, quoted bool) int {
	s := p.s
	end := pos + 1
	switch {
	case s[pos] == '`':
		end = p.substitution(pos+1, '`', nest) + 1
	case strings.HasPrefix(s[pos:], "$("):
		end = -1
		if strings.HasPrefix(s[pos:], "$((") {
			end = p.arithmetic(pos+3, nest)
		}
		if end < 0 {
			end = p.substitution(pos+2, ')', nest) + 1
		}
	case strings.HasPrefix(s[pos:], "${"):
		if close := strings.IndexByte(s[pos:], '}'); close >= 0 {
			end = pos + close + 1
		} else {
			end = len(s)
		}
	case strings.HasPrefix(s[pos:], "$'") && !quoted:
		for end = pos + 2; end < len(s) && s[end] != '\''; end++ {
			if s[end] == '\\' {
				end++
			}
		}
		end++
	}
	if end > len(s) {
		end = len(s)
	}
	word.WriteString(s[pos:end])
	return end
}

func (p *toolDenyParser) substitution(pos int, term byte, nest int) int {
	if nest >= toolDenyMaxNest {
		p.failed = true
		return len(p.s)
	}
	return p.parse(pos, term, nest+1)
}

func toolDenyDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// toolDenyHeredocWord reads the terminator word after << and returns the
// index after it. Quotes around the word are dropped.
func toolDenyHeredocWord(s string, pos int) (int, toolDenyHeredoc) {
	var doc toolDenyHeredoc
	if pos < len(s) && s[pos] == '-' {
		doc.tabs = true
		pos++
	}
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	start := pos
	for pos < len(s) && strings.IndexByte(" \t\n;|&<>()", s[pos]) < 0 {
		pos++
	}
	doc.end = strings.NewReplacer(`'`, "", `"`, "", `\`, "").Replace(s[start:pos])
	return pos, doc
}

// heredocs returns the index after the bodies of the heredocs opened on the
// line that just ended, and keeps the body of each one that feeds a command.
func (p *toolDenyParser) heredocs(pos int, heredocs []toolDenyHeredoc) int {
	s := p.s
	for _, doc := range heredocs {
		start, end := pos, len(s)
		for pos < len(s) {
			at := pos
			line, next := s[pos:], len(s)
			if nl := strings.IndexByte(line, '\n'); nl >= 0 {
				line, next = line[:nl], pos+nl+1
			}
			pos = next
			if doc.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == doc.end {
				end = at
				break
			}
		}
		if doc.cmd >= 0 {
			in := p.stdin[doc.cmd]
			in.fed, in.doc = true, s[start:end]
			p.stdin[doc.cmd] = in
		}
	}
	return pos
}

// wouldDeny appends one would_deny row for each rule a Bash command
// matches, and one would_report row for each handler-gate rule it matches,
// in one write. When host-pkill is among the matches and the call can be
// refused, it removes the call's pending entry, publishes the refusal for
// the handler and marks that row denied. A command it cannot read or
// classify, a panic or a deadline that has passed leaves the ledger as it
// was and refuses nothing. The Codex hook (denyOnly) writes rows only for a
// refused call.
func (l toolLedger) wouldDeny(row toolLedgerRow, tool string, input json.RawMessage) {
	defer func() { _ = recover() }()
	// JSON writes one command byte as at most six, so a larger input cannot
	// hold a command within the cap and is not decoded.
	if tool != "Bash" || len(input) > 6*l.denyMax+4096 {
		return
	}
	var in struct {
		Command string `json:"command"`
	}
	// No partial classification: a cut inside a quote could invent a match.
	if json.Unmarshal(input, &in) != nil || in.Command == "" || len(in.Command) > l.denyMax {
		return
	}
	matches, gates := toolGateClassify(in.Command, l.hub, l.gate)
	refuse := l.refusal != nil && toolDenyRefuses(matches)
	if len(matches)+len(gates) == 0 || l.denyOnly && !refuse {
		return
	}
	exact := toolRedactExact(l.token)
	rows := make([]toolLedgerRow, 0, len(matches)+len(gates))
	call := row
	for _, m := range matches {
		row.Outcome, row.DenyRule, row.DenyKind = "would_deny", m.rule, m.kind
		row.DenySummary = toolDenySummary(m.parts, exact, l.started.Add(l.redactBudget))
		row.Denied = refuse && m.rule == toolDenyHostPkill
		rows = append(rows, row)
	}
	rows = append(rows, l.gateRows(call, gates, exact)...)
	if time.Since(l.started) >= l.deadline {
		return // the handler has already returned; write nothing late
	}
	if refuse {
		// The pending entry goes first, so a refused call never leaves one
		// that a later pre would evict as unknown. Should the handler have
		// stopped waiting meanwhile, the call runs without its pending
		// entry, and its post row has no measured duration.
		if l.pending != "" {
			_ = l.remove(filepath.Join(l.pendingDir(), l.pending))
		}
		if !l.refusal.CompareAndSwap(toolRefusalOpen, toolRefusalRefused) {
			return // the handler has already allowed the call; write nothing late
		}
	}
	l.append(rows...)
}

// toolDenySummary joins a match's parts and passes the text through the
// secret scan, replacing whatever it finds. A scan that did not finish
// gives no summary; the row still names its rule and kind.
func toolDenySummary(parts, exact []string, deadline time.Time) string {
	text := strings.Join(parts, " ")
	rewrite, counted, ok := redactScan(text, exact, deadline)
	if !ok {
		return ""
	}
	var out strings.Builder
	at := 0
	for _, span := range redactMerge(append(rewrite, counted...)) {
		out.WriteString(text[at:span.start])
		out.WriteString("[redacted]")
		at = span.end
	}
	out.WriteString(text[at:])
	return toolLedgerCutTo(out.String(), toolDenySummaryBytes)
}

// The handler-gate report: three rules for work the database handler owns.

// toolGateRules is the order gate matches are returned in.
var toolGateRules = []string{toolGateWorkItem, toolGateHubWrite, toolGateHubDB}

// toolGateWrites holds the tt subcommand words, as tt reads them by position,
// that change a work item, the Queue, the team queue or a verification
// record. Every other word in those positions is a read or no command.
var toolGateWrites = func() map[string]bool {
	writes := map[string]bool{}
	for prefix, subs := range map[string]string{
		"work-items":           "create update dispatch note evidence",
		"work-items scope":     "confirm save",
		"work-items narrative": "artifact-put link-put coverage-put report-put",
		"work-items triage":    "set confirm",
		"queue":                "action",
		"team queue":           "add policy limit provision scope rebind requeue fail accept integrated replace-lead remove reorder release abandon",
		"team queue wait":      "set clear",
		"verification":         "plan receipt",
	} {
		for _, sub := range strings.Fields(subs) {
			writes[prefix+" "+sub] = true
		}
	}
	return writes
}()

// toolGateOptions names the options of one client that take a value.
type toolGateOptions struct {
	short string
	long  map[string]bool
}

func toolGateLong(names string) map[string]bool {
	long := map[string]bool{}
	for _, name := range strings.Fields(names) {
		long["--"+name] = true
	}
	return long
}

var toolGateCurl = toolGateOptions{"AbcCdDeEFHKmoPQrtTuUwxXyYz", toolGateLong(`
	request data data-raw data-binary data-urlencode data-ascii json form form-string upload-file header user
	user-agent output output-dir cookie cookie-jar config connect-timeout max-time retry retry-delay retry-max-time
	proxy proxy-user proxy-header proxy-cacert proxy-cert proxy-key proxy-pass preproxy noproxy socks4 socks4a socks5
	socks5-hostname cacert capath cert cert-type key key-type pass pinnedpubkey crlfile ciphers tls-max tls13-ciphers
	resolve connect-to interface local-port dns-servers doh-url referer range write-out url oauth2-bearer aws-sigv4
	unix-socket abstract-unix-socket limit-rate rate max-redirs max-filesize dump-header trace trace-ascii stderr
	proto proto-default proto-redir keepalive-time netrc-file request-target expect100-timeout speed-limit speed-time
	time-cond quote continue-at alt-svc hsts etag-save etag-compare create-file-mode parallel-max delegation krb
	login-options service-name mail-from mail-rcpt mail-auth ftp-port ftp-account ftp-method pubkey engine
	happy-eyeballs-timeout-ms variable expand-url libcurl`)}

var toolGateWget = toolGateOptions{"OoPtTweUaiQlARDIXB", toolGateLong(`
	header post-data post-file body-data body-file method output-document output-file append-output user password
	user-agent directory-prefix tries timeout dns-timeout connect-timeout read-timeout wait waitretry execute
	input-file load-cookies save-cookies referer http-user http-password proxy-user proxy-password ca-certificate
	ca-directory certificate private-key bind-address limit-rate quota base level accept reject domains
	exclude-domains include-directories exclude-directories secure-protocol progress restrict-file-names
	max-redirect config`)}

// http, https and xh share HTTPie's options.
var toolGateHTTPie = toolGateOptions{"aAops", toolGateLong(`
	auth auth-type output session session-read-only proxy verify cert cert-key cert-key-pass timeout max-redirects
	max-headers print style pretty format-options response-charset response-mime raw boundary ssl ciphers
	default-scheme http-version unix-socket interface resolve`)}

var toolGateSqliteValued = map[string]bool{
	"cmd": true, "init": true, "separator": true, "newline": true, "nullvalue": true, "vfs": true,
	"maxsize": true, "mmap": true, "lookaside": true, "pagecache": true, "heap": true,
}

// The methods a summary may name. Any other is written as "method".
var toolGateMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true,
}

// walk hands every option to opt, with its value when the tables or an
// attached "=" give one, and every other word to pos. A value is never
// handed to pos, so a URL inside a header or a body is not a target.
func (o toolGateOptions) walk(args []string, opt func(name, value string), pos func(word string)) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			for _, word := range args[i+1:] {
				pos(word)
			}
			return
		case strings.HasPrefix(a, "--"):
			name, value, attached := strings.Cut(a, "=")
			if !attached && o.long[name] && i+1 < len(args) {
				i++
				value = args[i]
			}
			opt(name, value)
		case len(a) > 1 && a[0] == '-':
			// The first letter that takes a value ends the letters: its value
			// is the rest of the word or, when nothing is left, the next word.
			for at := 1; at < len(a); at++ {
				if strings.IndexByte(o.short, a[at]) < 0 {
					opt(a[:1]+a[at:at+1], "")
					continue
				}
				value := a[at+1:]
				if value == "" && i+1 < len(args) {
					i++
					value = args[i]
				}
				opt(a[:1]+a[at:at+1], value)
				break
			}
		default:
			pos(a)
		}
	}
}

// guarded runs the gate rules on one command. A panic there ends the gate
// for this call and leaves the deny matches as they are.
func (c *toolDenyScan) guarded(name string, args []string) {
	defer func() {
		if recover() != nil {
			c.gate, c.gates = false, nil
		}
	}()
	toolGateMatch(c, name, args)
}

func (c *toolDenyScan) gateCommand(name string, args []string) {
	switch name {
	case "tt":
		c.tt(args)
	case "sqlite3":
		c.sqlite(args)
	default:
		c.http(name, args)
	}
}

// addGate keeps one match per gate rule: the first found, except that a
// write a lead or a verifier may make itself gives way to a later one that
// fewer may make, so one allowed command cannot tag a whole call allowed.
func (c *toolDenyScan) addGate(rule, kind string, sum toolDenySum) {
	for i, m := range c.gates {
		if m.rule == rule {
			if toolGateRank(kind) > toolGateRank(m.kind) {
				c.gates[i] = toolDenyMatch{rule, kind, sum.done()}
			}
			return
		}
	}
	c.gates = append(c.gates, toolDenyMatch{rule, kind, sum.done()})
}

// toolGateRank orders the kinds of a work-item write by how few may make
// it: the lead and the verifier, the lead alone, the handler alone.
func toolGateRank(kind string) int {
	switch kind {
	case toolGateReceiptForm:
		return 0
	case toolGateLeadForm:
		return 1
	}
	return 2
}

// tt fires work-item-write when the leading words are a write subcommand.
func (c *toolDenyScan) tt(args []string) {
	words := 0
	for n := min(4, len(args)); n >= 2 && words == 0; n-- {
		if toolGateWrites[strings.Join(args[:n], " ")] {
			words = n
		}
	}
	if words == 0 {
		return
	}
	// A write subcommand alone, or followed only by help or version words,
	// is taken for a help call and not a write.
	asks := true
	for _, word := range args[words:] {
		switch word {
		case "-h", "-help", "--help", "-version", "--version":
		default:
			asks = false
		}
	}
	if asks {
		return
	}
	sum := toolDenySum{}
	sum.add("tt")
	for _, word := range args[:words] {
		sum.add(word)
	}
	kind, kept := "", words
	switch {
	case args[0] == "verification" && args[1] == "receipt":
		kind = toolGateReceiptForm
	case args[0] == "verification":
		kind = toolGateLeadForm
	case words == 3 && args[0] == "team" && args[2] == "scope":
		kind = toolGateLeadForm // the lead's scope amendment of its own queue entry
	case args[0] == "work-items" && args[1] == "update":
		// The done save with queue acceptance: --status done and all three
		// of --worktree, --branch and --commit. Only the option names are kept.
		done, seen, named := false, map[string]bool{}, 0
		for i := words; i < len(args); i++ {
			name, value, attached := strings.Cut(args[i], "=")
			if len(name) > 1 && name[0] == '-' && name[1] != '-' {
				name = "-" + name // tt's flags take one dash as well as two
			}
			switch name {
			case "--status":
				if !attached && i+1 < len(args) {
					i++
					value = args[i]
					named++
				}
				if done = value == "done"; done {
					named++
				}
			case "--worktree", "--branch", "--commit":
				if !seen[name] {
					named++
				}
				seen[name] = true
			}
		}
		if done && len(seen) == 3 {
			kind, kept = toolGateLeadForm, words+named
			for _, word := range []string{"--status", "done", "--worktree", "--branch", "--commit"} {
				sum.add(word)
			}
		}
	}
	sum.omitted += max(0, len(args)-kept)
	c.addGate(toolGateWorkItem, kind, sum)
}

// http fires hub-direct-write for a client whose own options make the
// request a write and one of whose URLs has the hub's authority.
func (c *toolDenyScan) http(name string, args []string) {
	var method, target string
	body, write := false, false
	scheme := ""
	if name == "https" {
		scheme = "https"
	}
	url := func(word string) {
		if target == "" {
			target = c.target(word, scheme)
		}
	}
	switch name {
	case "curl":
		// --next starts another request with its own options. The first
		// request that is a write to the hub is the match.
		var m, t string
		data, get, head := false, false, false
		request := func() {
			if !write && t != "" && (m != "" && m != "GET" || (data || head) && !get) {
				if method = m; head && m == "" {
					method = "HEAD"
				}
				target, body, write = t, data, true
			}
			m, t, data, get, head = "", "", false, false, false
		}
		toolGateCurl.walk(args, func(opt, value string) {
			switch opt {
			case "-X", "--request":
				m = strings.ToUpper(value)
			case "-d", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--json", "-F", "--form", "-T", "--upload-file":
				data = true
			case "-I", "--head":
				head = true
			case "-G", "--get": // the data becomes a query, so the request stays a GET
				get = true
			case "--url", "--expand-url":
				if t == "" {
					t = c.target(value, scheme)
				}
			case "--next", "-:":
				request()
			}
		}, func(word string) {
			if t == "" {
				t = c.target(word, scheme)
			}
		})
		request()
	case "wget":
		toolGateWget.walk(args, func(opt, value string) {
			switch opt {
			case "--post-data", "--post-file", "--body-data", "--body-file":
				body = true
			case "--method":
				method = strings.ToUpper(value)
			}
		}, url)
		write = body || method != "" && method != "GET"
	default:
		var words []string
		stdin := c.fed
		toolGateHTTPie.walk(args, func(opt, _ string) {
			switch opt {
			case "--raw":
				body = true
			case "--ignore-stdin", "-I":
				stdin = false
			}
		}, func(word string) { words = append(words, word) })
		// A first word made of letters, with another after it, is the method.
		if len(words) > 1 && toolGateLetters(words[0]) {
			method, words = strings.ToUpper(words[0]), words[1:]
		}
		if len(words) == 0 {
			return
		}
		// The first word is the URL; the rest are request items.
		url(words[0])
		for _, item := range words[1:] {
			body = body || toolGateBodyItem(item)
		}
		// Standard input that is fed is sent as the body.
		body = body || stdin
		write = body || method != "" && method != "GET"
	}
	if !write || target == "" {
		return
	}
	sum := toolDenySum{}
	sum.add(name)
	switch {
	case method == "" || method == "GET":
	case toolGateMethods[method]:
		sum.add(method)
	default:
		sum.add("method")
	}
	if body {
		sum.add("data")
	}
	sum.add(target)
	sum.omitted += len(args) - 1 // every word but the target
	c.addGate(toolGateHubWrite, "", sum)
}

func toolGateLetters(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i] | 0x20; c < 'a' || c > 'z' {
			return false
		}
	}
	return s != ""
}

// toolGateBodyItem reports whether an HTTPie request item is a body field:
// its first separator is =, := or @. A header (name:value) and a query
// parameter (name==value) leave the request a GET.
func toolGateBodyItem(item string) bool {
	at := strings.IndexAny(item, ":=@")
	if at < 0 {
		return false
	}
	rest := item[at:]
	return rest[0] == '@' || strings.HasPrefix(rest, ":=") || rest[0] == '=' && !strings.HasPrefix(rest, "==")
}

// target judges one word by its URL authority alone and returns the fixed
// word for the hub it names, or nothing. A path, a query and a fragment are
// never read. The parser keeps a variable as written, so a word that starts
// with the TAILTERM_HUB variable, whole or with one end stripped, has the
// hub in its authority position.
func (c *toolDenyScan) target(word, scheme string) string {
	rest, ok := strings.CutPrefix(word, "$TAILTERM_HUB")
	if !ok {
		// ${TAILTERM_HUB}, or with a strip of its end or start: ${TAILTERM_HUB%/}.
		if rest, ok = strings.CutPrefix(word, "${TAILTERM_HUB"); ok {
			end := strings.IndexByte(rest, '}')
			if ok = end == 0 || end > 0 && (rest[0] == '%' || rest[0] == '#'); ok {
				rest = rest[end+1:]
			}
		}
	}
	if ok && (rest == "" || strings.IndexByte("/?#", rest[0]) >= 0) {
		return toolGateTargetHub
	}
	host, port := toolGateAuthority(word, scheme)
	switch {
	case c.hubHost != "" && port == c.hubPort && strings.EqualFold(host, c.hubHost):
		return toolGateTargetHub
	case port == toolGateHubPort:
		return toolGateTargetAny
	}
	return ""
}

// toolGateAuthority returns the host and port of a URL's authority: what
// follows an optional scheme:// and an optional user:pass@, up to the first
// "/", "?" or "#". A missing port is the scheme's.
func toolGateAuthority(word, scheme string) (host, port string) {
	if at := strings.Index(word, "://"); at > 0 && toolGateScheme(word[:at]) {
		scheme, word = strings.ToLower(word[:at]), word[at+3:]
	}
	if end := strings.IndexAny(word, "/?#"); end >= 0 {
		word = word[:end]
	}
	word = word[strings.LastIndexByte(word, '@')+1:]
	host = word
	if end := strings.LastIndexByte(word, ']'); end >= 0 { // [address]:port
		host, port = word[:end+1], strings.TrimPrefix(word[end+1:], ":")
	} else if colon := strings.LastIndexByte(word, ':'); colon >= 0 {
		host, port = word[:colon], word[colon+1:]
	}
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	return host, port
}

func toolGateScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || (c < '0' || c > '9') && c != '+' && c != '-' && c != '.') {
			return false
		}
	}
	return s != ""
}

// sqlite fires hub-db-direct when the database operand, the first word that
// is neither an option nor an option's value, is the hub directory or under
// it. Later words are SQL text and are never judged.
func (c *toolDenyScan) sqlite(args []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) > 1 && a[0] == '-' {
			if toolGateSqliteValued[strings.TrimLeft(a, "-")] {
				i++
			}
			continue
		}
		if uri, ok := strings.CutPrefix(a, "file:"); ok {
			a = uri
			// file:///path and file://localhost/path name the same file.
			if rest, ok := strings.CutPrefix(a, "//"); ok {
				if slash := strings.IndexByte(rest, '/'); slash >= 0 && (rest[:slash] == "" || rest[:slash] == "localhost") {
					a = rest[slash:]
				}
			}
		}
		if query := strings.IndexByte(a, '?'); query >= 0 {
			a = a[:query]
		}
		if a == toolGateHubDir || strings.HasPrefix(a, toolGateHubDir+"/") {
			sum := toolDenySum{}
			sum.add("sqlite3")
			sum.add("hub-db")
			sum.omitted += len(args) - 1
			c.addGate(toolGateHubDB, "", sum)
		}
		return
	}
}

// gateTag names who ran a gate match, from what the hook already holds. The
// handler, the lead and the verifier are told by name prefix and, for the
// last two, by the form of the command: the hook cannot ask the hub whose
// entry or plan it names.
func (l toolLedger) gateTag(m toolDenyMatch) string {
	switch {
	case l.helper:
		return toolGateTagHelper
	case strings.HasPrefix(l.name, toolGateHandlerPrefix):
		return toolGateTagHandler
	case strings.HasPrefix(l.name, toolGateLeadPrefix) && (m.kind == toolGateLeadForm || m.kind == toolGateReceiptForm):
		return toolGateTagLead
	case strings.HasPrefix(l.name, toolGateVerifierPrefix) && m.kind == toolGateReceiptForm:
		return toolGateTagVerifier
	}
	return toolGateTagNone
}

// toolGateName is the agent name a gate row may hold: cut to the stored
// length, and nothing unless every byte is a letter, a digit, "_", "-" or ".".
func toolGateName(name string) string {
	name = toolLedgerCut(name)
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' && c != '.' {
			return ""
		}
	}
	return name
}

// gateRows builds the would_report row of each gate match from the call's
// row. A panic here gives no gate rows and leaves the would-deny rows alone.
func (l toolLedger) gateRows(call toolLedgerRow, gates []toolDenyMatch, exact []string) (rows []toolLedgerRow) {
	defer func() {
		if recover() != nil {
			rows = nil
		}
	}()
	name := toolGateName(l.name)
	for _, m := range gates {
		row := call
		row.Outcome, row.ReportRule, row.ReportTag, row.AgentName = toolScopeOutcome, m.rule, l.gateTag(m), name
		row.ReportSummary = toolDenySummary(m.parts, exact, l.started.Add(l.redactBudget))
		rows = append(rows, row)
	}
	return rows
}
