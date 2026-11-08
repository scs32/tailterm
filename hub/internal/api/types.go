// Package api defines the JSON shapes shared by the hub server and the tt CLI.
package api

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxNameLen       = 64
	MaxTextLen       = 8 * 1024
	MaxDataLen       = 4 * 1024
	MaxAgentsPerTask = 32
	MaxTasks         = 200
	MaxEventsPerTask = 10000
	MaxBody          = 64 * 1024
	// Agent registration embeds a complete prepared work-item context. The
	// context remains independently limited to 512 KiB after JSON decoding.
	MaxAgentWorkItemContextBytes = 512 * 1024
	// Go's JSON encoder can expand each raw context byte to a six-byte HTML-safe
	// escape. The extra 16 KiB covers the other validated registration fields.
	MaxAgentRegistrationBody = 6*MaxAgentWorkItemContextBytes + 16*1024
	MaxWait                  = 30 * time.Second
	MaxLimit                 = 200

	// wi_9db258bd5c7d929e: a queue launch whose complete explicit history
	// passes MaxAgentWorkItemContextBytes carries a bounded bundle under this
	// budget (shared/work-context.js BOUNDED_WORK_CONTEXT_BYTES).
	BoundedWorkContextBytes = MaxAgentWorkItemContextBytes - 64*1024
	BoundedWorkContextRule  = "newest-first-v1"

	// One verification plan or receipt save. A full approved matrix receipt
	// (69 checks, up to three attempts each, with log references) is about
	// 76 KB, over the shared MaxBody.
	MaxVerificationBody = 1024 * 1024

	// One team queue action. A freeze carries the frozen launch plan: every
	// member's prompt plus one prepared work-item context, which outgrows the
	// shared MaxBody once the role prompts pass about 64 KB.
	MaxTeamQueueActionBody = MaxAgentRegistrationBody + 1<<20
)

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// ValidName reports whether s is an acceptable agent or session name.
func ValidName(s string) bool { return nameRE.MatchString(s) }

// Task titles are display text, independent of tmux session names.
func ValidTaskName(s string) bool {
	if s == "" || strings.TrimSpace(s) != s || utf8.RuneCountInString(s) > 120 {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// ValidText rejects oversized text and control characters other than tab and newline.
func ValidText(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if r < 0x20 && r != '\n' && r != '\t' && r != '\r' {
			return false
		}
		if r == 0x7f {
			return false
		}
	}
	return true
}

// NewID returns a prefixed random identifier such as tsk_0123456789abcdef.
func NewID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

var idRE = regexp.MustCompile(`^(tsk|agt|wi)_[0-9a-f]{16}$`)

// ValidID reports whether s is a well-formed task or agent id with the given prefix.
func ValidID(s, prefix string) bool {
	return idRE.MatchString(s) && strings.HasPrefix(s, prefix+"_")
}

// Caller identifies who made a request, derived from Tailscale WhoIs.
type Caller struct {
	Node string `json:"node"`
	User string `json:"user"`
}

// Task statuses.
const (
	TaskOpen   = "open"
	TaskClosed = "closed"
)

// Project pause states are deliberately separate from Task.Status. A paused
// project remains open and readable; only team admission and automatic work
// delivery are fenced.
const (
	ProjectPauseActive         = "active"
	ProjectPauseCleanupPending = "cleanup_pending"
	ProjectPausePaused         = "paused"
	ProjectPauseResuming       = "resuming"
)

// Agent statuses.
const (
	AgentStarting   = "starting"
	AgentRunning    = "running"
	AgentDone       = "done"
	AgentRetired    = "retired"
	AgentNeedsInput = "needs_input"
	AgentClosed     = "closed"
	AgentExited     = "exited"
)

// Event kinds.
const (
	EventTaskCreated         = "task_created"
	EventTaskClosed          = "task_closed"
	EventTaskPauseRequested  = "task_pause_requested"
	EventTaskPaused          = "task_paused"
	EventTaskResumeRequested = "task_resume_requested"
	EventTaskResumed         = "task_resumed"
	EventAgentAdded          = "agent_added"
	EventStarted             = "started"
	EventRunning             = "running"
	EventDone                = "done"
	EventRetired             = "retired"
	EventResumed             = "resumed"
	EventNeedsInput          = "needs_input"
	EventClosed              = "closed"
	EventMessage             = "message"
	EventExited              = "exited"
	EventHeartbeat           = "heartbeat"
)

// LifecycleStatus maps an event kind to the agent status it implies, or "".
func LifecycleStatus(kind string) string {
	switch kind {
	case EventStarted, EventRunning:
		return AgentRunning
	case EventDone, EventResumed:
		return AgentDone
	case EventRetired:
		return AgentRetired
	case EventNeedsInput:
		return AgentNeedsInput
	case EventExited:
		return AgentExited
	case EventClosed:
		return AgentClosed
	}
	return ""
}

var postableKinds = map[string]bool{
	EventStarted: true, EventRunning: true, EventDone: true,
	EventNeedsInput: true, EventClosed: true, EventExited: true, EventHeartbeat: true,
}

// PostableKind reports whether clients may post this event kind directly.
func PostableKind(kind string) bool { return postableKinds[kind] }

type Task struct {
	PauseState          string     `json:"pauseState"`
	LifecycleGeneration int64      `json:"lifecycleGeneration"`
	PauseGeneration     int64      `json:"pauseGeneration"`
	PauseCleanupPending int        `json:"pauseCleanupPending"`
	PauseHandoffPending int        `json:"pauseHandoffPending"`
	PausedAt            *time.Time `json:"pausedAt"`
	LeadRevision        int64      `json:"leadRevision"`
	CleanupPending      int        `json:"cleanupPending"`
	Orchestrator        string     `json:"orchestrator"`
	Swarm               bool       `json:"swarm"`
	MaxNewAgents        int        `json:"maxNewAgents"`
	AllowAgentSpawn     bool       `json:"allowAgentSpawn"`
	ID                  string     `json:"id"`
	Name                string     `json:"name"`
	Goal                string     `json:"goal"`
	Status              string     `json:"status"`
	CreatedAt           time.Time  `json:"createdAt"`
	CreatedBy           Caller     `json:"createdBy"`
	ClosedAt            *time.Time `json:"closedAt"`

	// PrimaryHandlerID is the project's explicit primary database handler,
	// set by a committed handler rotation; empty keeps the legacy rules.
	PrimaryHandlerID string `json:"primaryHandlerId,omitempty"`
	HandlerRevision  int64  `json:"handlerRevision"`
}

type Agent struct {
	Activity         *AgentActivity        `json:"activity,omitempty"`
	ItemLead         bool                  `json:"itemLead,omitempty"`
	ItemLeadRevision int64                 `json:"itemLeadRevision,omitempty"`
	WorkItem         *AgentWorkItemBinding `json:"workItem,omitempty"`
	Role             string                `json:"role,omitempty"`
	CleanupDone      bool                  `json:"cleanupDone"`
	CleanupError     string                `json:"cleanupError,omitempty"`
	BlockedReason    string                `json:"blockedReason,omitempty"`
	BlockedText      string                `json:"blockedText,omitempty"`
	RunID            string                `json:"runId"`
	LastSeenAt       time.Time             `json:"lastSeenAt"`
	Online           bool                  `json:"online"`
	ID               string                `json:"id"`
	TaskID           string                `json:"taskId"`
	Name             string                `json:"name"`
	Host             string                `json:"host"`
	Session          string                `json:"session"`
	Runtime          string                `json:"runtime"`
	Cwd              string                `json:"cwd"`
	ParentAgentID    string                `json:"parentAgentId,omitempty"`
	Status           string                `json:"status"`
	Title            string                `json:"title"`
	CreatedAt        time.Time             `json:"createdAt"`
	LastEventAt      time.Time             `json:"lastEventAt"`
	Unread           int                   `json:"unread"`
	ReadUpTo         int64                 `json:"readUpTo"`

	// SuccessorID is set on a handler closed by a committed rotation.
	SuccessorID string `json:"successorId,omitempty"`
}

type Sender struct {
	AgentID string `json:"agentId,omitempty"`
	Node    string `json:"node"`
	User    string `json:"user"`
}

type Message struct {
	DecisionRequest  *DecisionRequest    `json:"decisionRequest,omitempty"`
	DecisionAnswer   *DecisionAnswer     `json:"decisionAnswer,omitempty"`
	Intervention     *Intervention       `json:"intervention,omitempty"`
	WorkItems        []MessageWorkItem   `json:"workItems,omitempty"`
	WorkOrderMessage *MessageReference   `json:"workOrderMessage,omitempty"`
	PostReceipt      *MessagePostReceipt `json:"postReceipt,omitempty"`
	SystemNotice     *SystemNotice       `json:"systemNotice,omitempty"`
	Broadcast        bool                `json:"broadcast,omitempty"`
	ReplyTo          int64               `json:"replyTo,omitempty"`
	Seq              int64               `json:"seq"`
	TaskID           string              `json:"taskId"`
	From             Sender              `json:"from"`
	To               string              `json:"to,omitempty"`
	Text             string              `json:"text"`
	Envelope         *Envelope           `json:"envelope,omitempty"`
	Source           *MessageSource      `json:"source,omitempty"`
	CreatedAt        time.Time           `json:"createdAt"`
}

// WorkContextBounds is history.coverage.bounded in a prepared work-item
// context bundle: present only when the complete explicit history passed the
// limit and some linked messages are carried by reference. It is not part of
// any history API response.
type WorkContextBounds struct {
	Rule                  string `json:"rule"`
	LimitBytes            int64  `json:"limitBytes"`
	BudgetBytes           int64  `json:"budgetBytes"`
	CompleteHistoryBytes  int64  `json:"completeHistoryBytes"`
	CompleteHistorySha256 string `json:"completeHistorySha256"`
	ReadWith              string `json:"readWith"`
	FullMessageCount      int64  `json:"fullMessageCount"`
	ReferenceMessageCount int64  `json:"referenceMessageCount"`
}

// WorkContextMessageReference is one history.messageReferences entry: a
// linked message carried by citation and the SHA-256 of its full text.
type WorkContextMessageReference struct {
	ItemRevision     int64     `json:"itemRevision"`
	RevisionCoverage string    `json:"revisionCoverage"`
	Source           bool      `json:"source,omitempty"`
	Relationship     string    `json:"relationship,omitempty"`
	TaskID           string    `json:"taskId"`
	Seq              int64     `json:"seq"`
	From             Sender    `json:"from"`
	Kind             string    `json:"kind"`
	Subject          string    `json:"subject"`
	CreatedAt        time.Time `json:"createdAt"`
	TextBytes        int64     `json:"textBytes"`
	TextSha256       string    `json:"textSha256"`
}

type Event struct {
	Seq       int64          `json:"seq"`
	TaskID    string         `json:"taskId"`
	Kind      string         `json:"kind"`
	AgentID   string         `json:"agentId,omitempty"`
	Text      string         `json:"text,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
	By        Caller         `json:"by"`
	CreatedAt time.Time      `json:"createdAt"`
}

// Request and response bodies.

type CreateTaskRequest struct {
	Orchestrator    string `json:"orchestrator"`
	Swarm           bool   `json:"swarm"`
	MaxNewAgents    *int   `json:"maxNewAgents"`
	AllowAgentSpawn bool   `json:"allowAgentSpawn"`
	Name            string `json:"name"`
	Goal            string `json:"goal"`
}

type UpdateTaskRequest struct {
	TeamLaunchToken string  `json:"teamLaunchToken,omitempty"`
	Orchestrator    *string `json:"orchestrator"`
	Swarm           *bool   `json:"swarm"`
	MaxNewAgents    *int    `json:"maxNewAgents"`
	AllowAgentSpawn *bool   `json:"allowAgentSpawn"`
	Name            *string `json:"name"`
	Goal            *string `json:"goal"`
	Status          *string `json:"status"`
}

type AddAgentRequest struct {
	WorkItem                    *AgentWorkItemRequest `json:"workItem,omitempty"`
	ExpectedRunID               string                `json:"expectedRunId,omitempty"`
	ExpectedLifecycleGeneration int64                 `json:"expectedLifecycleGeneration,omitempty"`
	ResumeReceiptID             string                `json:"resumeReceiptId,omitempty"`
	Role                        string                `json:"role,omitempty"`
	AgentID                     string                `json:"agentId"`
	Name                        string                `json:"name"`
	Host                        string                `json:"host"`
	Session                     string                `json:"session"`
	Runtime                     string                `json:"runtime"`
	Cwd                         string                `json:"cwd"`
	ParentAgentID               string                `json:"parentAgentId"`

	// TemplateDigest records a database handler run's prompt template.
	TemplateDigest string `json:"templateDigest,omitempty"`
	// HandlerModel and HandlerReasoning record the model and reasoning a
	// database handler run was spawned with, for handler arms
	// (docs/handler-ab.md). They are refused on any other role.
	HandlerModel     string `json:"handlerModel,omitempty"`
	HandlerReasoning string `json:"handlerReasoning,omitempty"`
}

type UpdateAgentRequest struct {
	Status *string `json:"status"`
	Title  *string `json:"title"`
}

type PostMessageRequest struct {
	Envelope         *Envelope         `json:"envelope,omitempty"`
	RunID            string            `json:"runId,omitempty"` // sender's run; a stale run cannot settle obligations
	WorkItems        []MessageWorkItem `json:"workItems,omitempty"`
	WorkOrderMessage *MessageReference `json:"workOrderMessage,omitempty"`
	AuditKind        string            `json:"auditKind,omitempty"`
	RequestID        string            `json:"requestId,omitempty"`
	ReplyTo          int64             `json:"replyTo,omitempty"`
	Text             string            `json:"text"`
	To               string            `json:"to"`
	AgentID          string            `json:"agentId"`
	// Source records where a bridged human message came from. Only the
	// Discord bridge credential may set it (broker phase 2b).
	Source *MessageSource `json:"source,omitempty"`
}

type MarkReadRequest struct {
	AgentID string `json:"agentId"`
	UpTo    int64  `json:"upTo"`
}

type PostEventRequest struct {
	RunID   string         `json:"runId,omitempty"`
	Kind    string         `json:"kind"`
	AgentID string         `json:"agentId"`
	Text    string         `json:"text"`
	Data    map[string]any `json:"data"`
}

type TaskDetail struct {
	Task      Task    `json:"task"`
	Agents    []Agent `json:"agents"`
	LatestSeq int64   `json:"latestSeq"`
}

type TaskList struct {
	Tasks []Task `json:"tasks"`
}

type AgentList struct {
	Agents []Agent `json:"agents"`
}

type MessageList struct {
	Messages []Message `json:"messages"`
}

// MessagePageQuery selects one page of a task's messages. To limits the page
// to what that agent's inbox shows; DirectedOnly further keeps only messages
// addressed to it. Newest returns the newest matching page instead of the
// oldest; pages are always returned oldest first.
type MessagePageQuery struct {
	After        int64
	Before       int64
	To           string
	DirectedOnly bool
	Newest       bool
	Limit        int
}

type EventList struct {
	Events []Event `json:"events"`
	Next   int64   `json:"next"`
}

type ErrorResponse struct {
	Error    string    `json:"error"`
	Code     string    `json:"code,omitempty"`
	Problems []Problem `json:"problems,omitempty"`
}

// Sentinel errors shared by store and server.
var (
	ErrNotFound                = errors.New("not found")
	ErrInvalid                 = errors.New("invalid")
	ErrConflict                = errors.New("conflict")
	ErrAgentSpawnLimit         = errors.New("maximum additional agents reached for this task")
	ErrAgentSpawnDisabled      = errors.New("agents cannot add agents to this task")
	ErrContextLimit            = errors.New("work-item context exceeds the launch limit")
	ErrLimit                   = errors.New("limit reached")
	ErrClosed                  = errors.New("closed")
	ErrExpired                 = errors.New("expired")
	ErrNarrativeReportRequired = errors.New("a complete narrative report is required before marking a feature done")
	ErrNarrativeReportStale    = errors.New("the selected narrative report does not match the current feature scope")
)

type CleanupRequest struct {
	RunID string `json:"runId"`
	Error string `json:"error"`
}
