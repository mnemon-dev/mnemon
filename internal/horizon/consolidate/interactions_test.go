package consolidate

import (
	"context"
	"strings"
	"testing"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

func positioned(id, turn, role, text string, ordinal int) store.PendingRecord {
	return store.PendingRecord{ID: id, Version: int64(ordinal + 1), Text: role + ": " + text, SourceID: "one",
		Span: &store.MessageSpan{SessionPosition: store.SessionPosition{Session: "x", Turn: turn, Ordinal: ordinal}, Role: role, Message: id, Part: 1, Parts: 1, End: len(text)}}
}

func TestSessionPackingAndFragmentOrder(t *testing.T) {
	u := positioned("u", "t", "user", strings.Repeat("q", 36000), 1)
	a := positioned("a", "t", "assistant", strings.Repeat("r", 7000), 2)
	b := positioned("b", "other", "user", "another", 3)
	rows := []store.PendingRecord{a, b, u}
	groupTurns(rows)
	batches := layeredBatches(rows, 10000, 16, true)
	if len(batches) != 2 || len(batches[0]) != 2 || batches[0][0].ID != "u" || batches[1][0].ID != "b" {
		t.Fatal("split or scrambled interaction")
	}
	if s := batchSection("head", batches[0]); strings.Count(s, " · Turn ") != 1 || strings.Count(s, " · Message ") != 2 || !strings.Contains(s, "[r1] rrr") {
		t.Fatal("lost message boundaries")
	}
	p := positioned("u2", "t", "user", strings.Repeat("z", 25000), 1)
	p.Span.Message = "u"
	p.Span.Part = 2
	p.Span.Parts = 2
	p.Span.Start = 36000
	p.Span.End = 61000
	u.Span.Parts = 2
	batches = layeredBatches([]store.PendingRecord{u, p, a, b}, 10000, 16, true)
	if len(batches) != 3 || turnGroupEnd(batches, 0) != 2 || !strings.Contains(batchSection("h", batches[1]), "continued (2/2)") {
		t.Fatalf("bad continuation boundaries %d", len(batches))
	}
	seen := map[string]bool{}
	for _, batch := range batches {
		for _, r := range batch {
			if seen[r.ID] {
				t.Fatal("duplicate")
			}
			seen[r.ID] = true
		}
	}
	if len(seen) != 4 {
		t.Fatal("missing evidence")
	}
	if got := nextBatch([]store.PendingRecord{b, u, a}, 10000, true); len(got) != 1 {
		t.Fatal("turn used to fill previous batch")
	}
}

func TestSessionExplicitPolicyAndAttribution(t *testing.T) {
	e := &Engine{Config: &Config{}}
	v := store.RecordValue{Data: map[string]any{"position": map[string]any{}}}
	if e.messageReading(e.roleReading(), v).modeOf("assistant") != ReadFull || e.roleReading().modeOf("assistant") != ReadExcerpt {
		t.Fatal("session default")
	}
	for _, mode := range []string{ReadExcerpt, ReadIgnore} {
		e.Config.Read = &RoleReading{Default: ReadFull, Roles: map[string]string{"assistant": mode}}
		if e.messageReading(e.roleReading(), v).modeOf("assistant") != mode {
			t.Fatal("overrode explicit policy")
		}
	}
	rows := []store.PendingRecord{positioned("u", "t", "user", "from now on", 1), positioned("a", "t", "assistant", "answer", 2)}
	m := store.EmptyTimelineState().Memory
	if err := applyReplyWith(&m, rows, `{"events":[],"facts":[{"key":"policy","value":"suggested","records":["r0"]}],"directives":[{"text":"wrong","records":["r1"]},{"text":"bad","records":["r0","r9"]},{"text":"no scope","records":["r0"]},{"text":"unfounded","standingQuote":"from next month","records":["r0"]},{"text":"wrong role","standingQuote":"answer","records":["r1"]},{"text":"keep","standingQuote":"from now on","records":["r0"]}]}`, true, "none"); err != nil {
		t.Fatal(err)
	}
	if len(m.Events) != 0 || len(m.Threads) != 0 || len(m.Facts) != 1 || len(m.Directives) != 1 || m.Directives[0].Text != "keep" {
		t.Fatal(m)
	}
	rec := map[string]store.PendingRecord{"u": rows[0], "a": rows[1]}
	ev := []store.Event{{Thread: "t", Records: []string{"u"}}}
	targets := map[string]string{"t": "T1", "other": "T2"}
	if turnSupport(ev, rec, targets)([]string{"a"}) != "T1" {
		t.Fatal("lost fact support")
	}
	ev = append(ev, store.Event{Thread: "other", Records: []string{"a"}})
	if turnSupport(ev, rec, targets)([]string{"a"}) != "" {
		t.Fatal("ambiguous turn was assigned")
	}
}

type sessionExtractor struct{ calls int }

func (s *sessionExtractor) Complete(context.Context, string, string) (string, safety.Usage, error) {
	s.calls++
	return `{"events":[{"thread":"new: limits","goal":"budget","records":["r0"],"text":"request"}],"facts":[],"directives":[]}`, safety.Usage{}, nil
}

func TestSpanReceiptRestoresAfterRestartAndLateInsert(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	db, err := store.OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	model := &sessionExtractor{}
	e := &Engine{Config: &Config{}, Store: db}
	a, b, c := positioned("a", "1", "user", "early", 1), positioned("b", "2", "user", "late", 2), positioned("c", "3", "user", "last", 3)
	state := store.EmptyTimelineState()
	run, _ := e.extractBatches(ctx, model, state, [][]store.PendingRecord{{a, c}}, 1)
	if x := run.wait(0); x.err != nil || x.reused {
		t.Fatal(x.err)
	}
	run.stop()
	db.Close()
	db, err = store.OpenUnified(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e = &Engine{Config: &Config{}, Store: db}
	a.Checkpoint++
	batches, err := e.planExtractions(ctx, model, []store.PendingRecord{a, b, c}, 10000, 4, true)
	if err != nil || len(batches) != 2 || len(batches[0]) != 2 || batches[1][0].ID != "b" {
		t.Fatal("lost original batch", err)
	}
	run, _ = e.extractBatches(ctx, model, state, batches, 1)
	if !run.wait(0).reused || run.wait(1).reused || model.calls != 2 {
		t.Fatal("repeated raw read")
	}
	run.stop()
	c.Version++
	batches, err = e.planExtractions(ctx, model, []store.PendingRecord{a, c}, 10000, 4, true)
	if err != nil || len(batches) != 1 {
		t.Fatal(err)
	}
	run, _ = e.extractBatches(ctx, model, state, batches, 1)
	if run.wait(0).reused || model.calls != 3 {
		t.Fatal("old result reused across mutation")
	}
	run.stop()
}

func TestFragmentLinkUsesOneHistoryAndKeepsFocus(t *testing.T) {
	rows := []store.PendingRecord{positioned("u", "t", "user", "budget", 1), positioned("a", "t", "assistant", "budget", 2)}
	xs := make([]extraction, 2)
	for i, r := range rows {
		xs[i].state = store.EmptyTimelineState()
		xs[i].state.Memory.Threads = []store.Thread{{ID: "T1", Title: "amount"}}
		xs[i].state.Memory.Events = []store.Event{{Thread: "T1", Text: "amount", Records: []string{r.ID}}}
	}
	joined, _, parts := joinTurn(xs, [][]store.PendingRecord{rows[:1], rows[1:]})
	if xs[1].state.Memory.Events[0].Thread != "T1" || len(parts) != 2 {
		t.Fatal("changed cached candidate")
	}
	judge := &stubLinkDecider{}
	e := &Engine{Models: llm.Models{Judge: judge}, Config: &Config{LinkCandidates: 8}}
	l := e.newLinker()
	st := store.EmptyTimelineState()
	st.Pending = rows
	m, _, err := l.linkParts(context.Background(), &st, joined.state.Memory, &ConsolidateResult{}, parts)
	if err != nil || len(m.Threads) != 1 || len(m.Events) != 2 || m.Events[0].Thread != m.Events[1].Thread || judge.calls != 1 {
		t.Fatalf("joined candidates %+v %v", m, err)
	}
	th := m.Threads[0]
	m.Events = append([]store.Event{{Text: "earlier", Records: []string{"z"}}}, m.Events...)
	m.Events[1].Text = "founding"
	m.Events[2].Text = "recent"
	text := l.linkContext(th, m, []int{0, 1, 2}, "")
	if !strings.Contains(text, "founding") || !strings.Contains(text, "recent") || strings.Contains(text, "earlier") {
		t.Fatal(text)
	}
	st.Memory = m
	st.Memory.Threads = append(st.Memory.Threads, store.Thread{ID: "T2", Title: "amount"})
	st.Memory.ThreadSequence = 2
	st.Memory.Events = append(st.Memory.Events, store.Event{Text: "amount", Thread: "T2", Records: []string{"v"}})
	out, _, err := l.link(context.Background(), &st, xs[0].state.Memory, &ConsolidateResult{})
	if err != nil || len(out.Threads) != 3 {
		t.Fatalf("tied continuations must leave distinct threads: %+v %v", out.Threads, err)
	}
}

func TestStandingQuoteMustBeInOneUserMessage(t *testing.T) {
	first := positioned("u", "t", "user", "以后都", 1)
	last := positioned("v", "t", "user", "用中文", 1)
	last.Span.Message = first.Span.Message
	last.Span.Start = first.Span.End
	last.Span.End += last.Span.Start
	if !standingEvidence([]store.PendingRecord{last, first}, "以后都用中文") {
		t.Fatal("contiguous user evidence lost")
	}
	last.Span.Start++
	if standingEvidence([]store.PendingRecord{first, last}, "以后都用中文") {
		t.Fatal("gap bridged")
	}
	last.Span.Start--
	last.Span.Message = "v"
	if standingEvidence([]store.PendingRecord{first, last}, "以后都用中文") {
		t.Fatal("messages concatenated")
	}
	last.Span.Role = "assistant"
	if standingEvidence([]store.PendingRecord{last}, "用中文") {
		t.Fatal("assistant suggestion promoted")
	}
}

func TestPositionedFragmentsRespectSourceAndReadLimit(t *testing.T) {
	a := positioned("u", "t", "user", "hello", 1)
	b := positioned("a", "t", "assistant", "response", 2)
	b.SourceID = "other"
	if sameTurn(a, b) {
		t.Fatal("source scope crossed")
	}
	b.SourceID = a.SourceID
	rule := RoleReading{Default: ReadFull, Roles: map[string]string{"assistant": ReadExcerpt}, Excerpt: 40}
	text := strings.Repeat("汉", 100)
	data := map[string]any{"role": "assistant", "format": "text-v1", "documentID": "doc", "start": float64(0), "end": float64(len(text)), "part": float64(1), "parts": float64(2), "position": map[string]any{"session": "s", "turn": "t"}}
	_, body, ok := readable(rule, "", text, data, nil)
	span := messageSpan(store.RecordValue{Content: text, Data: data}, body)
	if !ok || span == nil || span.End != 120 {
		t.Fatalf("read interval overclaims omitted suffix: %+v", span)
	}
	if t1 := turnGroupEnd([][]store.PendingRecord{{a}, {b}}, 0); t1 != 2 {
		t.Fatalf("group ended at %d", t1)
	}
}
