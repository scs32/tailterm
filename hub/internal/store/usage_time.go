package store

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/scs32/tailterm/hub/internal/api"
)

// Time accounting (docs/usage-accounting.md, Time). The relay uploads each
// completed turn as immutable chunks; the hub attributes every segment piece
// with the token ledger's own rule at ingest and assembles the report, with
// each request's phase and what each wait was for, at read time.
const usageSpansSchema = `CREATE TABLE IF NOT EXISTS usage_spans(
 task_id TEXT NOT NULL,agent_id TEXT NOT NULL,run_id TEXT NOT NULL,span_id TEXT NOT NULL,
 start_at TEXT NOT NULL,end_at TEXT NOT NULL,payload TEXT NOT NULL,projection TEXT NOT NULL,
 PRIMARY KEY(task_id,agent_id,run_id,span_id));
 CREATE INDEX IF NOT EXISTS usage_spans_time ON usage_spans(task_id,start_at);`

// usageSpanInstantsSchema stores each span's start and end, and the request
// instant of each of its polls, as Unix nanoseconds, so a windowed report
// finds the spans that can touch its window through an index instead of
// reading every span's text (usageWindowSpans). They live in side tables
// keyed by the span's natural key, not in new usage_spans columns: an older
// binary inserts spans by position, and a VACUUM may renumber their rowids.
// An instant that does not parse, is zero or lies outside the int64
// nanosecond range is NULL, and a NULL span or poll is always read.
//
// usage_span_instant_checks lists the spans whose rows may be missing, as
// usage_turn_total_checks does for turn totals. Its triggers add a span when it
// is inserted or changed, whichever binary makes the change, so a span an
// older binary writes after a rollback is listed too; ingest clears the span
// it has just written. Changing or deleting a span drops the rows of its old
// key. Names start with usage_span_, never usage_spans.
const usageSpanInstantsSchema = `CREATE TABLE IF NOT EXISTS usage_span_instants(
 task_id TEXT NOT NULL,agent_id TEXT NOT NULL,run_id TEXT NOT NULL,span_id TEXT NOT NULL,
 start_ns INTEGER,end_ns INTEGER,PRIMARY KEY(task_id,agent_id,run_id,span_id));
CREATE INDEX IF NOT EXISTS usage_span_instants_window ON usage_span_instants(task_id,end_ns,start_ns);
CREATE TABLE IF NOT EXISTS usage_span_polls(
 task_id TEXT NOT NULL,agent_id TEXT NOT NULL,run_id TEXT NOT NULL,span_id TEXT NOT NULL,
 segment INTEGER NOT NULL,at_ns INTEGER,PRIMARY KEY(task_id,agent_id,run_id,span_id,segment));
CREATE INDEX IF NOT EXISTS usage_span_polls_at ON usage_span_polls(task_id,at_ns);
CREATE TABLE IF NOT EXISTS usage_span_instant_checks(span_rowid INTEGER PRIMARY KEY);
CREATE TRIGGER IF NOT EXISTS usage_span_instant_checks_span_insert AFTER INSERT ON usage_spans
 BEGIN INSERT INTO usage_span_instant_checks SELECT NEW.rowid WHERE NOT EXISTS (SELECT 1 FROM usage_span_instant_checks WHERE span_rowid=NEW.rowid); END;
CREATE TRIGGER IF NOT EXISTS usage_span_instant_checks_span_update AFTER UPDATE OF task_id,agent_id,run_id,span_id,start_at,end_at,payload ON usage_spans
 BEGIN DELETE FROM usage_span_instants WHERE task_id=OLD.task_id AND agent_id=OLD.agent_id AND run_id=OLD.run_id AND span_id=OLD.span_id;
 DELETE FROM usage_span_polls WHERE task_id=OLD.task_id AND agent_id=OLD.agent_id AND run_id=OLD.run_id AND span_id=OLD.span_id;
 INSERT INTO usage_span_instant_checks SELECT NEW.rowid WHERE NOT EXISTS (SELECT 1 FROM usage_span_instant_checks WHERE span_rowid=NEW.rowid); END;
CREATE TRIGGER IF NOT EXISTS usage_span_instant_checks_span_delete AFTER DELETE ON usage_spans
 BEGIN DELETE FROM usage_span_instants WHERE task_id=OLD.task_id AND agent_id=OLD.agent_id AND run_id=OLD.run_id AND span_id=OLD.span_id;
 DELETE FROM usage_span_polls WHERE task_id=OLD.task_id AND agent_id=OLD.agent_id AND run_id=OLD.run_id AND span_id=OLD.span_id; END;`

// usageSpanNs is an instant as stored in the span side tables: Unix
// nanoseconds, or NULL (nil) when the text does not parse, is zero or lies
// outside the range strictly between the int64 extremes, which the window
// bounds use for an open end.
func usageSpanNs(text string) any {
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || t.IsZero() || !t.After(usageNsMin) || !t.Before(usageNsMax) {
		return nil
	}
	return t.UnixNano()
}

var usageNsMin, usageNsMax = time.Unix(0, math.MinInt64), time.Unix(0, math.MaxInt64)

// usageNsBound is a window bound as Unix nanoseconds; a zero bound is open.
func usageNsBound(t time.Time, open int64) int64 {
	switch {
	case t.IsZero():
		return open
	case !t.After(usageNsMin):
		return math.MinInt64
	case !t.Before(usageNsMax):
		return math.MaxInt64
	}
	return t.UnixNano()
}

// writeUsageSpanInstants replaces one span's instants row and poll rows from
// its stored text and payload. The polls are the payload's segments with
// "poll" true, each at its request instant, the set the windowed read counts
// (usageTimeReports). Both start and end are NULL when either is.
func writeUsageSpanInstants(exec func(query string, args ...any) error, task, agent, run, span, start, end string, payload []byte) error {
	for _, table := range []string{"usage_span_instants", "usage_span_polls"} {
		if err := exec(`DELETE FROM `+table+` WHERE task_id=? AND agent_id=? AND run_id=? AND span_id=?`, task, agent, run, span); err != nil {
			return err
		}
	}
	startNs, endNs := usageSpanNs(start), usageSpanNs(end)
	if startNs == nil || endNs == nil {
		startNs, endNs = nil, nil
	}
	if err := exec(`INSERT INTO usage_span_instants(task_id,agent_id,run_id,span_id,start_ns,end_ns) VALUES(?,?,?,?,?,?)`, task, agent, run, span, startNs, endNs); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	var p struct {
		Segments []struct {
			At   json.RawMessage `json:"at"`
			Poll bool            `json:"poll"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		// The report cannot decode it either; one NULL poll keeps it read.
		return exec(`INSERT INTO usage_span_polls(task_id,agent_id,run_id,span_id,segment,at_ns) VALUES(?,?,?,?,-1,NULL)`, task, agent, run, span)
	}
	for i, segment := range p.Segments {
		if !segment.Poll {
			continue
		}
		var at string
		var ns any
		if json.Unmarshal(segment.At, &at) == nil {
			ns = usageSpanNs(at)
		}
		if err := exec(`INSERT INTO usage_span_polls(task_id,agent_id,run_id,span_id,segment,at_ns) VALUES(?,?,?,?,?,?)`, task, agent, run, span, i, ns); err != nil {
			return err
		}
	}
	return nil
}

// usageSpanInstantChecked is nil in production. Tests set it to count the
// spans each backfill batch examined, or to return an error that stops the
// backfill after a committed batch.
var usageSpanInstantChecked func(examined int) error

// backfillUsageSpanInstants gives instants and poll rows to every span
// usage_span_instant_checks lists: spans stored before the side tables
// existed, and spans an older binary wrote after a rollback. When any of the
// list's triggers is missing it creates the schema and lists every span once.
// Like backfillUsageTurnTotals it reads only the listed spans, is idempotent
// and works in bounded transactions that clear the spans they checked, so an
// interrupted open resumes. Only a span with a poll has its payload copied.
func backfillUsageSpanInstants(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// A first fill writes every span's rows: a page cache of at least 64 MiB on
	// this one connection keeps the side tables' pages in memory while it runs, and the
	// connection's own size is restored before it returns to the pool.
	var cacheSize int64
	if err = conn.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		return err
	}
	if cacheSize > -65536 {
		if _, err = conn.ExecContext(ctx, `PRAGMA cache_size=-65536`); err != nil {
			return err
		}
		defer conn.ExecContext(ctx, `PRAGMA cache_size=`+strconv.FormatInt(cacheSize, 10))
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var triggers int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name IN ('usage_span_instant_checks_span_insert','usage_span_instant_checks_span_update','usage_span_instant_checks_span_delete')`).Scan(&triggers); err != nil {
		tx.Rollback()
		return err
	}
	if triggers < 3 {
		if _, err = tx.ExecContext(ctx, usageSpanInstantsSchema); err != nil {
			tx.Rollback()
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO usage_span_instant_checks SELECT rowid FROM usage_spans`); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	type span struct {
		task, agent, run, id, start, end string
		payload                          sql.NullString
	}
	for {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		var examined int
		var last sql.NullInt64
		if err = tx.QueryRowContext(ctx, `SELECT count(*),max(span_rowid) FROM (SELECT span_rowid FROM usage_span_instant_checks ORDER BY span_rowid LIMIT 5000)`).Scan(&examined, &last); err != nil {
			tx.Rollback()
			return err
		}
		if examined == 0 {
			return tx.Rollback()
		}
		rows, err := tx.QueryContext(ctx, `SELECT s.task_id,s.agent_id,s.run_id,s.span_id,s.start_at,s.end_at,CASE WHEN instr(s.payload,'"poll":true')>0 THEN s.payload END
 FROM usage_span_instant_checks c JOIN usage_spans s ON s.rowid=c.span_rowid WHERE c.span_rowid<=? ORDER BY c.span_rowid`, last.Int64)
		if err != nil {
			tx.Rollback()
			return err
		}
		batch := []span{}
		for rows.Next() {
			var x span
			if err = rows.Scan(&x.task, &x.agent, &x.run, &x.id, &x.start, &x.end, &x.payload); err != nil {
				rows.Close()
				tx.Rollback()
				return err
			}
			batch = append(batch, x)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			tx.Rollback()
			return err
		}
		// The batch reuses one prepared statement per query.
		prepared := map[string]*sql.Stmt{}
		exec := func(query string, args ...any) error {
			statement := prepared[query]
			if statement == nil {
				var err error
				if statement, err = tx.PrepareContext(ctx, query); err != nil {
					return err
				}
				prepared[query] = statement
			}
			_, err := statement.ExecContext(ctx, args...)
			return err
		}
		for _, x := range batch {
			if err = writeUsageSpanInstants(exec, x.task, x.agent, x.run, x.id, x.start, x.end, []byte(x.payload.String)); err != nil {
				break
			}
		}
		for _, statement := range prepared {
			statement.Close()
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM usage_span_instant_checks WHERE span_rowid<=?`, last.Int64); err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if usageSpanInstantChecked != nil {
			if err = usageSpanInstantChecked(examined); err != nil {
				return err
			}
		}
	}
}

const usageSpanMaxEntries = 32

// usageSpanPiece is a stretch of one chunk with a single attribution.
type usageSpanPiece struct {
	From        time.Time              `json:"from"`
	To          time.Time              `json:"to"`
	Shares      []api.UsageAttribution `json:"shares"`
	Phase       string                 `json:"phase"`
	ReviewRound int                    `json:"reviewRound,omitempty"`
	ReviewStage int                    `json:"reviewStage,omitempty"`
	Role        string                 `json:"role"`
}
type usageSpanProjection struct {
	AgentID string           `json:"agentId"`
	RunID   string           `json:"runId"`
	Pieces  []usageSpanPiece `json:"pieces"`
	// Evidence is what the chunk's handled messages resolved to, which the
	// phase rule reads. It is never null from ingest; a span stored before
	// it was kept has none.
	Evidence []api.MessageReference `json:"evidence"`
}

func validUsageSpan(s api.UsageSpan) bool {
	if s.Turn == "" || len(s.Turn) > 160 || s.Chunk < 0 || s.Chunk > 64 || s.ID != fmt.Sprintf("%s#%d", s.Turn, s.Chunk) {
		return false
	}
	for _, r := range s.Turn {
		if r <= ' ' || r == 0x7f {
			return false
		}
	}
	if s.Start.IsZero() || s.End.Before(s.Start) || len(s.Gap) > 240 || len(s.SourceDigest) != 64 || len(s.Handled) > 64 {
		return false
	}
	if _, err := hex.DecodeString(s.SourceDigest); err != nil {
		return false
	}
	if len(s.Segments) == 0 || len(s.Tool)+len(s.Wait)+len(s.Mixed)+len(s.Segments) > usageSpanMaxEntries {
		return false
	}
	if s.Unavailable && len(s.Tool)+len(s.Wait)+len(s.Mixed) > 0 {
		return false
	}
	// Segments cover the chunk exactly.
	at := s.Start
	for _, piece := range s.Segments {
		if piece.At.IsZero() || !piece.From.Equal(at) || piece.To.Before(piece.From) {
			return false
		}
		at = piece.To
	}
	if !at.Equal(s.End) {
		return false
	}
	// Tool, wait and mixed intervals lie inside the chunk and never overlap.
	var all [][2]time.Time
	for _, list := range [][][2]time.Time{s.Tool, s.Wait, s.Mixed} {
		for _, x := range list {
			if x[0].Before(s.Start) || x[1].After(s.End) || !x[1].After(x[0]) {
				return false
			}
			all = append(all, x)
		}
	}
	if spanLength(spanUnion(all)) != spanLength(all) {
		return false
	}
	for _, e := range s.Handled {
		if !api.ValidID(e.TaskID, "tsk") || e.Seq < 1 || e.At.IsZero() || (e.Operation != "ack" && e.Operation != "progress" && e.Operation != "reply" && e.Operation != "post") {
			return false
		}
	}
	return true
}

// storeUsageSpans keeps each new chunk with its projection. A chunk is
// immutable: an identical replay is a no-op and a different payload under
// the same id is a conflict.
func storeUsageSpans(ctx context.Context, tx *sql.Tx, task, agent, run string, spans []api.UsageSpan, provenance usageRunProvenance) error {
	for _, span := range spans {
		payload, _ := json.Marshal(span)
		var old string
		err := tx.QueryRowContext(ctx, `SELECT payload FROM usage_spans WHERE task_id=? AND agent_id=? AND run_id=? AND span_id=?`, task, agent, run, span.ID).Scan(&old)
		if err == nil {
			if old != string(payload) {
				return api.ErrConflict
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		projection, err := projectUsageSpan(ctx, tx, task, agent, run, span, provenance)
		if err != nil {
			return err
		}
		encoded, _ := json.Marshal(projection)
		r, err := tx.ExecContext(ctx, `INSERT INTO usage_spans VALUES(?,?,?,?,?,?,?,?)`, task, agent, run, span.ID, ts(span.Start), ts(span.End), string(payload), string(encoded))
		if err != nil {
			return err
		}
		// Its instants go in with it, so only an older binary's spans stay listed.
		rowid, err := r.LastInsertId()
		if err != nil {
			return err
		}
		exec := func(query string, args ...any) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		}
		if err = writeUsageSpanInstants(exec, task, agent, run, span.ID, ts(span.Start), ts(span.End), payload); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM usage_span_instant_checks WHERE span_rowid=?`, rowid); err != nil {
			return err
		}
	}
	return nil
}

// projectUsageSpan resolves every segment piece at the timestamp of the
// request that owns it, exactly as that request's tokens are resolved, so a
// request and the time in its segment always get the same item and role. Each
// piece names its own request, so the result does not depend on where the turn
// was cut into chunks. The stored phase is the ingest-time snapshot; reports
// classify each request again (spanPhases).
func projectUsageSpan(ctx context.Context, tx *sql.Tx, task, agent, run string, span api.UsageSpan, provenance usageRunProvenance) (usageSpanProjection, error) {
	out := usageSpanProjection{AgentID: agent, RunID: run, Pieces: []usageSpanPiece{}, Evidence: []api.MessageReference{}}
	resolved := map[time.Time]api.UsageProjection{}
	for _, segment := range span.Segments {
		key := segment.At.UTC()
		p, ok := resolved[key]
		if !ok {
			var err error
			p, err = resolveUsage(ctx, tx, task, agent, run, api.UsageTurn{At: segment.At, Handled: span.Handled}, provenance)
			if err != nil {
				return out, err
			}
			resolved[key] = p
			// Evidence comes from the chunk's handled messages alone, so every
			// request in it resolves the same.
			out.Evidence = append(out.Evidence[:0], p.Evidence...)
		}
		piece := usageSpanPiece{From: segment.From, To: segment.To, Shares: p.Shares, Phase: p.Phase, ReviewRound: p.ReviewRound, ReviewStage: p.ReviewStage, Role: p.Role}
		if n := len(out.Pieces); n > 0 {
			last := &out.Pieces[n-1]
			if last.To.Equal(piece.From) && last.Phase == piece.Phase && last.ReviewRound == piece.ReviewRound && last.ReviewStage == piece.ReviewStage && last.Role == piece.Role && reflect.DeepEqual(last.Shares, piece.Shares) {
				last.To = piece.To
				continue
			}
		}
		out.Pieces = append(out.Pieces, piece)
	}
	return out, nil
}

// spanPhases splits a span's stored pieces at its requests and names each
// stretch's phase and review round with classifyUsagePhase, the rule the token
// report applies on read to the same requests, so a request's time and tokens
// fall in the same phase whatever rule applied at ingest. Adjacent requests of
// one piece that classify alike stay one stretch.
func spanPhases(ctx context.Context, q queryRower, agent, run string, span api.UsageSpan, projection usageSpanProjection, evidence []api.MessageReference, cache *usagePhaseCache) ([]usageSpanPiece, error) {
	type phase struct {
		name         string
		round, stage int
	}
	classified := map[time.Time]phase{}
	out := []usageSpanPiece{}
	for _, p := range projection.Pieces {
		first := len(out)
		for _, segment := range span.Segments {
			if segment.From.Before(p.From) || segment.To.After(p.To) {
				continue
			}
			key := segment.At.UTC()
			c, ok := classified[key]
			if !ok {
				name, _, round, stage, err := classifyUsagePhase(ctx, q, api.UsageProjection{Turn: api.UsageTurn{At: segment.At}, AgentID: agent, RunID: run, Role: p.Role, Shares: p.Shares, Evidence: evidence}, cache)
				if err != nil {
					return nil, err
				}
				c = phase{name, round, stage}
				classified[key] = c
			}
			if n := len(out); n > first && out[n-1].To.Equal(segment.From) && out[n-1].Phase == c.name && out[n-1].ReviewRound == c.round && out[n-1].ReviewStage == c.stage {
				out[n-1].To = segment.To
				continue
			}
			piece := p
			piece.From, piece.To, piece.Phase, piece.ReviewRound, piece.ReviewStage = segment.From, segment.To, c.name, c.round, c.stage
			out = append(out, piece)
		}
	}
	return out, nil
}

// legacySpanEvidence recovers the evidence of a span stored before projections
// kept it, by resolving its handled messages with the run's frozen provenance
// as ingest did. Reads only; one resolution per run and handled list.
func legacySpanEvidence(ctx context.Context, tx *sql.Tx, task, agent, run string, span api.UsageSpan, memo map[string][]api.MessageReference) ([]api.MessageReference, error) {
	handled, _ := json.Marshal(span.Handled)
	key := agent + "/" + run + "/" + string(handled)
	if evidence, ok := memo[key]; ok {
		return evidence, nil
	}
	var frozen string
	var provenance usageRunProvenance
	err := tx.QueryRowContext(ctx, `SELECT provenance FROM usage_runs WHERE task_id=? AND agent_id=? AND run_id=?`, task, agent, run).Scan(&frozen)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var evidence []api.MessageReference
	if err == nil && json.Unmarshal([]byte(frozen), &provenance) == nil {
		p, err := resolveUsage(ctx, tx, task, agent, run, api.UsageTurn{At: span.Start, Handled: span.Handled}, provenance)
		if err != nil {
			return nil, err
		}
		evidence = p.Evidence
	}
	memo[key] = evidence
	return evidence, nil
}

// Interval arithmetic over half-open [from,to) stretches.

// spanUnion returns the exact union, sorted and disjoint: overlapping or
// touching stretches merge and a gap is never bridged.
func spanUnion(in [][2]time.Time) [][2]time.Time {
	sorted := append([][2]time.Time(nil), in...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i][0].Before(sorted[j][0]) })
	out := [][2]time.Time{}
	for _, x := range sorted {
		if !x[1].After(x[0]) {
			continue
		}
		if n := len(out); n > 0 && !x[0].After(out[n-1][1]) {
			if x[1].After(out[n-1][1]) {
				out[n-1][1] = x[1]
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

// spanSubtract removes cut from in. Both are sorted and disjoint.
func spanSubtract(in, cut [][2]time.Time) [][2]time.Time {
	out := [][2]time.Time{}
	for _, x := range in {
		from := x[0]
		for _, c := range cut {
			if !c[1].After(from) {
				continue
			}
			if !c[0].Before(x[1]) {
				break
			}
			if c[0].After(from) {
				out = append(out, [2]time.Time{from, c[0]})
			}
			from = c[1]
		}
		if from.Before(x[1]) {
			out = append(out, [2]time.Time{from, x[1]})
		}
	}
	return out
}

// spanClip keeps the parts of in inside [from,to).
func spanClip(in [][2]time.Time, from, to time.Time) [][2]time.Time {
	out := [][2]time.Time{}
	for _, x := range in {
		if x[0].Before(from) {
			x[0] = from
		}
		if x[1].After(to) {
			x[1] = to
		}
		if x[1].After(x[0]) {
			out = append(out, x)
		}
	}
	return out
}
func spanLength(in [][2]time.Time) (total time.Duration) {
	for _, x := range in {
		total += x[1].Sub(x[0])
	}
	return total
}

// usagePhaseKey is the phase label the token ledger groups by. Rounds restart
// at 1 in each review stage, so an item with two or more stages (stage > 0)
// keys review by stage and round.
func usagePhaseKey(phase string, stage, round int) string {
	if phase != "review" {
		return phase
	}
	if round > 0 && stage > 0 {
		return phase + " stage " + strconv.Itoa(stage) + " round " + strconv.Itoa(round)
	}
	if round > 0 {
		return phase + " round " + strconv.Itoa(round)
	}
	return phase + " round unavailable"
}

// timePiece is one attributed stretch of an agent's turn on one item.
type timePiece struct {
	from, to               time.Time
	den                    int64
	phase, role            string
	tool, wait, unmeasured [][2]time.Time
}
type timeAgent struct {
	pieces []timePiece
	polls  map[string]bool
	pollNs *big.Rat
}

// waitStretch is waiting with a weight: 1 outside the agent's item work and
// inside a blocking wait, (d-1)/d over model and tool time shared by d items.
type waitStretch struct {
	from, to    time.Time
	num, den    int64
	phase, role string
}

// waitCandidate is something the Board shows an agent could be waiting for.
// It is open over its recorded interval, whatever its state is now.
type waitCandidate struct {
	seq      int64
	subject  string
	author   string
	owner    bool // an owner obligation or an owner decision request
	handler  bool // the recipient is a database handler
	from, to time.Time
	items    map[string]bool
}

func loadWaitCandidates(ctx context.Context, tx *sql.Tx, task string) ([]waitCandidate, error) {
	links := map[int64]map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT message_seq,item_id FROM message_work_item_links WHERE message_task_id=? AND item_task_id=?`, task, task)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var seq int64
		var item string
		if err = rows.Scan(&seq, &item); err != nil {
			rows.Close()
			return nil, err
		}
		if links[seq] == nil {
			links[seq] = map[string]bool{}
		}
		links[seq][item] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	var out []waitCandidate
	rows, err = tx.QueryContext(ctx, `SELECT o.message_seq,o.subject,m.from_agent,o.recipient_kind,COALESCE(a.role,''),o.created_at,o.closed_at
FROM obligations o JOIN messages m ON m.seq=o.message_seq LEFT JOIN agents a ON a.id=o.agent_id WHERE o.task_id=?`, task)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c waitCandidate
		var kind, role, created, closed string
		if err = rows.Scan(&c.seq, &c.subject, &c.author, &kind, &role, &created, &closed); err != nil {
			rows.Close()
			return nil, err
		}
		c.owner, c.handler = kind == api.ObligationRecipientOwner, role == api.AgentRoleDatabaseHandler
		c.from, c.to, c.items = parseTS(created), parseTS(closed), links[c.seq]
		out = append(out, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT r.message_seq,r.question,m.from_agent,m.created_at,COALESCE(am.created_at,'')
FROM decision_requests r JOIN messages m ON m.seq=r.message_seq
LEFT JOIN decision_answers a ON a.task_id=r.task_id AND a.request_seq=r.message_seq LEFT JOIN messages am ON am.seq=a.message_seq WHERE r.task_id=?`, task)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		c := waitCandidate{owner: true}
		var created, answered string
		if err = rows.Scan(&c.seq, &c.subject, &c.author, &created, &answered); err != nil {
			rows.Close()
			return nil, err
		}
		if len(c.subject) > 120 {
			c.subject = strings.ToValidUTF8(c.subject[:120], "")
		}
		c.from, c.to, c.items = parseTS(created), parseTS(answered), links[c.seq]
		out = append(out, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].from.Equal(out[j].from) {
			return out[i].from.Before(out[j].from)
		}
		return out[i].seq < out[j].seq
	})
	return out, nil
}

// waitRules, in order: the first rule with something open names the cause.
var waitRules = [4]string{"owner", "handler", "teammate", "owner"}

func waitRuleMatches(c *waitCandidate, agent, item string) [4]bool {
	mine := c.author == agent
	return [4]bool{c.owner && mine, !c.owner && c.handler && mine, !c.owner && mine, c.owner && c.items[item]}
}

type waitHeap []int

func (h waitHeap) Len() int           { return len(h) }
func (h waitHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h waitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *waitHeap) Push(x any)        { *h = append(*h, x.(int)) }
func (h *waitHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// waitSweep labels the pieces of one waiting stretch in time order. Its
// candidates are in creation order, and the pieces were cut at every open
// and close, so whatever is open at a piece's start is open over all of it.
// Per rule it keeps what is open, earliest created first; each candidate
// enters and leaves once.
type waitSweep struct {
	candidates  []waitCandidate
	agent, item string
	next        int
	open        [4]waitHeap
}

func (s *waitSweep) cause(from time.Time) (string, *waitCandidate) {
	for s.next < len(s.candidates) && !s.candidates[s.next].from.After(from) {
		for rule, ok := range waitRuleMatches(&s.candidates[s.next], s.agent, s.item) {
			if ok {
				heap.Push(&s.open[rule], s.next)
			}
		}
		s.next++
	}
	for rule := range s.open {
		h := &s.open[rule]
		for h.Len() > 0 {
			c := &s.candidates[(*h)[0]]
			if !c.to.IsZero() && !c.to.After(from) {
				heap.Pop(h) // closed before this piece
				continue
			}
			return waitRules[rule], c
		}
	}
	return "unknown", nil
}

// usageWindowSpansQuery lists, in report order (start_at text, then rowid,
// as the usage_spans_time index orders them), the spans a windowed report must
// read, by the side tables' indexes and without reading usage_spans beyond the
// listed rows: spans whose time meets [?2,?3) by usage_span_instants_window,
// spans with a poll whose request instant is in it by usage_span_polls_at (a
// poll counts even when its chunk lies outside), spans or polls whose instants
// are NULL, and listed spans that have no instants row yet, so a span an older
// binary wrote is never missed.
const usageWindowSpansQuery = `SELECT s.rowid,s.start_at FROM usage_span_instants i CROSS JOIN usage_spans s ON s.task_id=i.task_id AND s.agent_id=i.agent_id AND s.run_id=i.run_id AND s.span_id=i.span_id
 WHERE i.task_id=?1 AND i.end_ns>?2 AND i.start_ns<?3
UNION SELECT s.rowid,s.start_at FROM usage_span_polls p CROSS JOIN usage_spans s ON s.task_id=p.task_id AND s.agent_id=p.agent_id AND s.run_id=p.run_id AND s.span_id=p.span_id
 WHERE p.task_id=?1 AND p.at_ns>=?2 AND p.at_ns<?3
UNION SELECT s.rowid,s.start_at FROM usage_span_instants i CROSS JOIN usage_spans s ON s.task_id=i.task_id AND s.agent_id=i.agent_id AND s.run_id=i.run_id AND s.span_id=i.span_id
 WHERE i.task_id=?1 AND i.end_ns IS NULL
UNION SELECT s.rowid,s.start_at FROM usage_span_polls p CROSS JOIN usage_spans s ON s.task_id=p.task_id AND s.agent_id=p.agent_id AND s.run_id=p.run_id AND s.span_id=p.span_id
 WHERE p.task_id=?1 AND p.at_ns IS NULL
UNION SELECT s.rowid,s.start_at FROM usage_span_instant_checks c CROSS JOIN usage_spans s ON s.rowid=c.span_rowid
 WHERE s.task_id=?1 AND NOT EXISTS (SELECT 1 FROM usage_span_instants i WHERE i.task_id=s.task_id AND i.agent_id=s.agent_id AND i.run_id=s.run_id AND i.span_id=s.span_id)
ORDER BY 2,1`

// usageWindowSpans lists, in report order, the spans a windowed report must
// read: those whose time meets [from,to) and those with a poll whose request
// instant is in it, which counts even when the chunk lies outside
// (usageTimeReports). Every other span adds nothing to the window, so it is
// neither read nor classified. Instants are compared as Unix nanoseconds from
// the side tables (usageSpanInstantsSchema), never as stored text, which drops
// trailing zeros and does not sort. A span whose instants are NULL is read,
// and the report's own clip decides, as before. With an end index a trailing
// window, such as the hub's last hour, touches only its own spans; a window
// deep in history also reads the index entries of every later span.
func usageWindowSpans(ctx context.Context, tx *sql.Tx, task string, from, to time.Time, stats *usageReadStats) ([]int64, error) {
	stats.queries[usageStageSpans] += 2
	rows, err := tx.QueryContext(ctx, usageWindowSpansQuery, task, usageNsBound(from, math.MinInt64), usageNsBound(to, math.MaxInt64))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keep []int64
	for rows.Next() {
		var rowid int64
		var start string
		if err := rows.Scan(&rowid, &start); err != nil {
			return nil, err
		}
		stats.scanned[usageStageSpans]++
		keep = append(keep, rowid)
	}
	return keep, rows.Err()
}

// usageSpansByRowid reads the listed spans in the listed order.
func usageSpansByRowid(ctx context.Context, tx *sql.Tx, keep []int64) (*sql.Rows, error) {
	list, _ := json.Marshal(keep)
	return tx.QueryContext(ctx, `SELECT s.agent_id,s.run_id,s.payload,s.projection FROM json_each(?) k JOIN usage_spans s ON s.rowid=k.value ORDER BY k.key`, string(list))
}

// usageTimeReports assembles, per item id ("" is project overhead), where
// its wall time went. Everything is read from durable tables, so the report
// is the same after close and restart and costs no agent turn.
func usageTimeReports(ctx context.Context, tx *sql.Tx, task string, q api.UsageQuery, stats *usageReadStats) (map[string]*api.UsageTime, error) {
	clip := func(from, to time.Time) (time.Time, time.Time, bool) {
		if !q.From.IsZero() && from.Before(q.From) {
			from = q.From
		}
		if !q.To.IsZero() && to.After(q.To) {
			to = q.To
		}
		return from, to, to.After(from)
	}
	items := map[string]map[string]*timeAgent{}
	agentOf := func(item, agent string) *timeAgent {
		if items[item] == nil {
			items[item] = map[string]*timeAgent{}
		}
		if items[item][agent] == nil {
			items[item][agent] = &timeAgent{polls: map[string]bool{}, pollNs: new(big.Rat)}
		}
		return items[item][agent]
	}
	cache, legacy := newUsagePhaseCache(), map[string][]api.MessageReference{}
	done := stats.stage(usageStageSpans)
	var rows *sql.Rows
	var err error
	if q.From.IsZero() && q.To.IsZero() {
		stats.queries[usageStageSpans]++
		// Only this project's spans, by the (task_id,start_at) index.
		rows, err = tx.QueryContext(ctx, `SELECT agent_id,run_id,payload,projection FROM usage_spans WHERE task_id=? ORDER BY start_at`, task)
	} else {
		var keep []int64
		if keep, err = usageWindowSpans(ctx, tx, task, q.From, q.To, stats); err != nil {
			return nil, err
		}
		rows, err = usageSpansByRowid(ctx, tx, keep)
	}
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var agent, run, payload, encoded string
		if err = rows.Scan(&agent, &run, &payload, &encoded); err != nil {
			break
		}
		stats.rows[usageStageSpans]++
		var span api.UsageSpan
		var projection usageSpanProjection
		if err = json.Unmarshal([]byte(payload), &span); err != nil {
			break
		}
		if err = json.Unmarshal([]byte(encoded), &projection); err != nil {
			break
		}
		evidence := projection.Evidence
		if evidence == nil {
			if evidence, err = legacySpanEvidence(ctx, tx, task, agent, run, span, legacy); err != nil {
				break
			}
		}
		var pieces []usageSpanPiece
		if pieces, err = spanPhases(ctx, tx, agent, run, span, projection, evidence, cache); err != nil {
			break
		}
		stats.kept[usageStageSpans]++
		busy := spanUnion(append(append(append([][2]time.Time(nil), span.Tool...), span.Wait...), span.Mixed...))
		for _, p := range pieces {
			from, to, ok := clip(p.From, p.To)
			for _, share := range p.Shares {
				if share.TaskID != task || (q.Item != "" && share.ItemID != q.Item) || share.Denominator < 1 {
					continue
				}
				a := agentOf(share.ItemID, agent)
				if ok {
					piece := timePiece{from: from, to: to, den: share.Denominator, phase: usagePhaseKey(p.Phase, p.ReviewStage, p.ReviewRound), role: p.Role}
					if span.Unavailable {
						piece.unmeasured = [][2]time.Time{{from, to}}
					} else {
						piece.tool, piece.wait, piece.unmeasured = spanClip(span.Tool, from, to), spanClip(span.Wait, from, to), spanClip(span.Mixed, from, to)
					}
					a.pieces = append(a.pieces, piece)
				}
				// A poll is counted once per request, at the request's time.
				for _, segment := range span.Segments {
					if !segment.Poll || segment.From.Before(p.From) || segment.To.After(p.To) {
						continue
					}
					if (!q.From.IsZero() && segment.At.Before(q.From)) || (!q.To.IsZero() && !segment.At.Before(q.To)) {
						continue
					}
					a.polls[run+"/"+span.Turn+"/"+ts(segment.At)] = true
					if sf, st, some := clip(segment.From, segment.To); some {
						model := spanSubtract([][2]time.Time{{sf, st}}, busy)
						a.pollNs.Add(a.pollNs, big.NewRat(int64(spanLength(model)), share.Denominator))
					}
				}
			}
		}
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	stats.queries[usageStageSpans] += cache.orderQueries + cache.messageLoads
	done()
	if err != nil {
		return nil, err
	}
	out := map[string]*api.UsageTime{}
	if len(items) == 0 {
		return out, nil
	}
	done = stats.stage(usageStageWaits)
	candidates, err := loadWaitCandidates(ctx, tx, task)
	done()
	if err != nil {
		return nil, err
	}
	stats.queries[usageStageWaits] += 3
	stats.rows[usageStageWaits] += len(candidates)
	done = stats.stage(usageStageAgents)
	names := map[string]string{}
	stats.queries[usageStageAgents]++
	rows, err = tx.QueryContext(ctx, `SELECT id,name FROM agents`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, name string
		if err = rows.Scan(&id, &name); err != nil {
			break
		}
		names[id] = name
		stats.rows[usageStageAgents]++
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	done()
	if err != nil {
		return nil, err
	}
	// Index the Board once per report: what each agent authored, and the
	// owner requests linked to each item. A wait is then compared only with
	// the few candidates that could explain it.
	byAuthor, ownerByItem := map[string][]int{}, map[string][]int{}
	for i, c := range candidates {
		if c.author != "" {
			byAuthor[c.author] = append(byAuthor[c.author], i)
		}
		if c.owner {
			for item := range c.items {
				ownerByItem[item] = append(ownerByItem[item], i)
			}
		}
	}
	relevant := func(agent, item string) []waitCandidate {
		a, b := byAuthor[agent], ownerByItem[item]
		merged := make([]waitCandidate, 0, len(a)+len(b))
		// Both lists are in creation order; merge them without duplicates.
		for i, j := 0, 0; i < len(a) || j < len(b); {
			switch {
			case j == len(b) || (i < len(a) && a[i] < b[j]):
				merged = append(merged, candidates[a[i]])
				i++
			case i == len(a) || b[j] < a[i]:
				merged = append(merged, candidates[b[j]])
				j++
			default:
				merged = append(merged, candidates[a[i]])
				i, j = i+1, j+1
			}
		}
		return merged
	}
	for item, agents := range items {
		if report := assembleUsageTime(item, agents, relevant, names); report != nil {
			out[item] = report
		}
	}
	return out, nil
}

type timeSplit struct{ model, tool, waiting *big.Rat }

func newTimeSplit() *timeSplit { return &timeSplit{new(big.Rat), new(big.Rat), new(big.Rat)} }

// usageMs renders exact nanoseconds as milliseconds.
func usageMs(ns *big.Rat) string {
	return new(big.Rat).Quo(ns, big.NewRat(int64(time.Millisecond), 1)).RatString()
}
func durationRat(d time.Duration, den int64) *big.Rat { return big.NewRat(int64(d), den) }

func assembleUsageTime(item string, agents map[string]*timeAgent, relevant func(agent, item string) []waitCandidate, names map[string]string) *api.UsageTime {
	var from, to time.Time
	ids := make([]string, 0, len(agents))
	for id, a := range agents {
		// An agent has one turn at a time; keep its stretches ordered and disjoint.
		sort.SliceStable(a.pieces, func(i, j int) bool { return a.pieces[i].from.Before(a.pieces[j].from) })
		kept := a.pieces[:0]
		var end time.Time
		for _, p := range a.pieces {
			if p.from.Before(end) {
				p.from = end
			}
			if !p.to.After(p.from) {
				continue
			}
			p.tool, p.wait, p.unmeasured = spanClip(p.tool, p.from, p.to), spanClip(p.wait, p.from, p.to), spanClip(p.unmeasured, p.from, p.to)
			kept = append(kept, p)
			end = p.to
		}
		a.pieces = kept
		if len(kept) == 0 {
			continue
		}
		ids = append(ids, id)
		if from.IsZero() || kept[0].from.Before(from) {
			from = kept[0].from
		}
		if kept[len(kept)-1].to.After(to) {
			to = kept[len(kept)-1].to
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool {
		if names[ids[i]] != names[ids[j]] {
			return names[ids[i]] < names[ids[j]]
		}
		return ids[i] < ids[j]
	})
	wall := to.Sub(from)
	report := &api.UsageTime{WallMs: usageMs(durationRat(wall, 1)), From: from, To: to, Agents: []api.UsageTimeAgent{}, Waits: []api.UsageTimeWait{}}
	total, unmeasuredTotal, pollTotal := newTimeSplit(), new(big.Rat), new(big.Rat)
	phases, roles, phaseRoles := map[string]*timeSplit{}, map[string]*timeSplit{}, map[string]*timeSplit{}
	split := func(m map[string]*timeSplit, key string) *timeSplit {
		if m[key] == nil {
			m[key] = newTimeSplit()
		}
		return m[key]
	}
	type waitKey struct {
		cause string
		seq   int64
	}
	type waitTotal struct {
		ns      *big.Rat
		subject string
		agents  map[string]bool
	}
	waits := map[waitKey]*waitTotal{}
	causes := map[string]*big.Rat{"owner": new(big.Rat), "handler": new(big.Rat), "teammate": new(big.Rat), "unknown": new(big.Rat)}
	var modelAll, toolAll, unmeasuredAll [][2]time.Time
	for _, id := range ids {
		a := agents[id]
		mine, unmeasured := newTimeSplit(), new(big.Rat)
		var stretches []waitStretch
		// Model and tool time go to the phase and role of the segment they
		// fall in; so does a blocking wait inside it. Waiting outside the
		// agent's item work takes the phase and role of its latest item
		// segment that ended before it, or of its first one.
		add := func(kind int, phase, role string, d time.Duration, num, den int64) {
			if d <= 0 || num == 0 {
				return
			}
			amount := big.NewRat(int64(d)*num, den)
			for _, s := range []*timeSplit{mine, total, split(phases, phase), split(roles, role), split(phaseRoles, phase+" / "+role)} {
				switch kind {
				case 0:
					s.model.Add(s.model, amount)
				case 1:
					s.tool.Add(s.tool, amount)
				default:
					s.waiting.Add(s.waiting, amount)
				}
			}
		}
		waiting := func(from, to time.Time, num, den int64, phase, role string) {
			if to.After(from) && num > 0 {
				stretches = append(stretches, waitStretch{from, to, num, den, phase, role})
				add(2, phase, role, to.Sub(from), num, den)
			}
		}
		at := from
		for i, p := range a.pieces {
			reference := p
			if i > 0 {
				reference = a.pieces[i-1]
			}
			waiting(at, p.from, 1, 1, reference.phase, reference.role)
			tool := spanSubtract(spanSubtract(spanUnion(p.tool), spanUnion(p.wait)), spanUnion(p.unmeasured))
			wait := spanSubtract(spanUnion(p.wait), spanUnion(p.unmeasured))
			busy := spanUnion(append(append(append([][2]time.Time(nil), tool...), wait...), p.unmeasured...))
			model := spanSubtract([][2]time.Time{{p.from, p.to}}, busy)
			add(0, p.phase, p.role, spanLength(model), 1, p.den)
			add(1, p.phase, p.role, spanLength(tool), 1, p.den)
			unmeasured.Add(unmeasured, durationRat(spanLength(p.unmeasured), 1))
			for _, x := range wait {
				waiting(x[0], x[1], 1, 1, p.phase, p.role)
			}
			// The rest of a request shared by several items is waiting here.
			for _, x := range spanUnion(append(append([][2]time.Time(nil), model...), tool...)) {
				waiting(x[0], x[1], p.den-1, p.den, p.phase, p.role)
			}
			modelAll, toolAll, unmeasuredAll = append(modelAll, model...), append(toolAll, tool...), append(unmeasuredAll, p.unmeasured...)
			at = p.to
		}
		last := a.pieces[len(a.pieces)-1]
		waiting(at, to, 1, 1, last.phase, last.role)

		// What each wait was for: split at every open and close, then label.
		awaited := relevant(id, item)
		for _, w := range stretches {
			cuts := []time.Time{w.from, w.to}
			// Only what was open at some point of this stretch can explain it.
			var candidates []waitCandidate
			for _, c := range awaited {
				if !c.from.Before(w.to) {
					break // in creation order: nothing later was open yet
				}
				if !c.to.IsZero() && !c.to.After(w.from) {
					continue
				}
				candidates = append(candidates, c)
				for _, edge := range []time.Time{c.from, c.to} {
					if edge.After(w.from) && edge.Before(w.to) {
						cuts = append(cuts, edge)
					}
				}
			}
			sort.Slice(cuts, func(i, j int) bool { return cuts[i].Before(cuts[j]) })
			sweep := waitSweep{candidates: candidates, agent: id, item: item}
			for i := 1; i < len(cuts); i++ {
				if !cuts[i].After(cuts[i-1]) {
					continue
				}
				cause, c := sweep.cause(cuts[i-1])
				amount := big.NewRat(int64(cuts[i].Sub(cuts[i-1]))*w.num, w.den)
				causes[cause].Add(causes[cause], amount)
				key := waitKey{cause: cause}
				subject := ""
				if c != nil {
					key.seq, subject = c.seq, c.subject
				}
				if waits[key] == nil {
					waits[key] = &waitTotal{ns: new(big.Rat), subject: subject, agents: map[string]bool{}}
				}
				waits[key].ns.Add(waits[key].ns, amount)
				waits[key].agents[id] = true
			}
		}
		unmeasuredTotal.Add(unmeasuredTotal, unmeasured)
		pollTotal.Add(pollTotal, a.pollNs)
		report.Polls += len(a.polls)
		name := names[id]
		if name == "" {
			name = id
		}
		report.Agents = append(report.Agents, api.UsageTimeAgent{AgentID: id, Name: name, Role: last.role, ModelMs: usageMs(mine.model), ToolMs: usageMs(mine.tool), WaitingMs: usageMs(mine.waiting), UnmeasuredMs: usageMs(unmeasured), Polls: len(a.polls), PollMs: usageMs(a.pollNs)})
	}
	report.ModelMs, report.ToolMs, report.WaitingMs = usageMs(total.model), usageMs(total.tool), usageMs(total.waiting)
	report.UnmeasuredMs, report.PollMs = usageMs(unmeasuredTotal), usageMs(pollTotal)
	rowsOf := func(m map[string]*timeSplit) []api.UsageTimeSplit {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := []api.UsageTimeSplit{}
		for _, k := range keys {
			out = append(out, api.UsageTimeSplit{Key: k, ModelMs: usageMs(m[k].model), ToolMs: usageMs(m[k].tool), WaitingMs: usageMs(m[k].waiting)})
		}
		return out
	}
	report.Phases, report.Roles, report.PhaseRoles = rowsOf(phases), rowsOf(roles), rowsOf(phaseRoles)

	// Team timeline over the window, from unsplit intervals: some model
	// working, then only tools running, then nobody active. A stretch any
	// agent could not split is left out of all three.
	unmeasured := spanUnion(unmeasuredAll)
	model := spanSubtract(spanUnion(modelAll), unmeasured)
	toolsOnly := spanSubtract(spanSubtract(spanUnion(toolAll), model), unmeasured)
	idle := wall - spanLength(unmeasured) - spanLength(model) - spanLength(toolsOnly)
	report.Timeline = api.UsageTimeline{ModelMs: usageMs(durationRat(spanLength(model), 1)), ToolsOnlyMs: usageMs(durationRat(spanLength(toolsOnly), 1)), IdleMs: usageMs(durationRat(idle, 1)), UnmeasuredMs: usageMs(durationRat(spanLength(unmeasured), 1))}

	report.Causes = api.UsageTimeCauses{Owner: usageMs(causes["owner"]), Handler: usageMs(causes["handler"]), Teammate: usageMs(causes["teammate"]), Unknown: usageMs(causes["unknown"])}
	keys := make([]waitKey, 0, len(waits))
	for k := range waits {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if c := waits[keys[i]].ns.Cmp(waits[keys[j]].ns); c != 0 {
			return c > 0
		}
		if keys[i].seq != keys[j].seq {
			return keys[i].seq < keys[j].seq
		}
		return keys[i].cause < keys[j].cause
	})
	for _, k := range keys {
		if len(report.Waits) == 5 {
			break
		}
		w := waits[k]
		waiters := make([]string, 0, len(w.agents))
		for id := range w.agents {
			if names[id] != "" {
				id = names[id]
			}
			waiters = append(waiters, id)
		}
		sort.Strings(waiters)
		report.Waits = append(report.Waits, api.UsageTimeWait{Cause: k.cause, MessageSeq: k.seq, Subject: w.subject, AwaitedBy: strings.Join(waiters, ", "), Ms: usageMs(w.ns)})
	}
	return report
}
