package consolidate

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

// A positioned assistant message may contain the actual work product.
// Preserve a configured read/ignore/excerpt policy, including overrides.
func (p RoleReading) forSession() RoleReading {
	if p.sessionFull {
		return RoleReading{Default: ReadFull}
	}
	return p
}

func (e *Engine) messageReading(p RoleReading, v store.RecordValue) RoleReading {
	if v.Data["position"] != nil {
		return p.forSession()
	}
	return p
}

func messageSpan(v store.RecordValue, body string) *store.MessageSpan {
	pos, ok := v.Data["position"].(map[string]any)
	if !ok {
		return nil
	}
	str := func(m map[string]any, key string) string { x, _ := m[key].(string); return x }
	num := func(m map[string]any, key string) int { x, _ := m[key].(float64); return int(x) }
	s := &store.MessageSpan{
		SessionPosition: store.SessionPosition{Session: str(pos, "session"), Turn: str(pos, "turn"), Ordinal: num(pos, "ordinal")},
		Message:         str(v.Data, "documentID"), SHA256: str(v.Data, "messageSHA256"), Role: str(v.Data, "role"),
		Start: num(v.Data, "start"), End: num(v.Data, "end"), Part: num(v.Data, "part"), Parts: num(v.Data, "parts"),
	}
	if s.Session == "" || s.Message == "" || s.Part < 1 || s.End <= s.Start {
		return nil
	}
	if text := strings.TrimPrefix(body, s.Role+": "); text != v.Content {
		s.End = min(s.End, s.Start+len(strings.TrimSuffix(text, " …")))
	}
	return s
}

func sameTurn(a, b store.PendingRecord) bool {
	x, y := a.Span, b.Span
	return x != nil && y != nil && a.SourceID == b.SourceID && x.Session == y.Session &&
		((x.Turn != "" && x.Turn == y.Turn) || x.Message == y.Message)
}

// Prefer complete turns. Only an individually oversized interaction may
// exceed the normal packing target. Explicit smaller budgets stay hard.
func interactionBatch(rows []store.PendingRecord, target int, flush bool) []store.PendingRecord {
	limit := target
	if target == 10000 {
		limit = 50000
	}
	used := 0
	for i := 0; i < len(rows); {
		if rows[i].Span == nil || i > 0 && rows[i].BatchStart {
			return rows[:i:i]
		}
		units, j := 0, i
		for j < len(rows) && sameTurn(rows[i], rows[j]) && (j == i || !rows[j].BatchStart) {
			units += safety.JSLen(rows[j].Text)
			j++
			if units > limit {
				break
			}
		}
		if i > 0 && (used+units > target || rows[0].Span.Part > 1 || rows[0].Span.Role == "assistant" && rows[0].Span.Turn != "") {
			return rows[:i:i]
		}
		if units > limit {
			// Prefer a whole message, then a paragraph, then a physical record.
			end := max(1, j-1)
			msg, para := 0, 0
			for k := 1; k <= end && k < len(rows); k++ {
				if rows[k-1].Span.Message != rows[k].Span.Message {
					msg = k
				}
				if strings.HasSuffix(rows[k-1].Text, "\n") {
					para = k
				}
			}
			if msg > 0 {
				end = msg
			} else if para > 0 {
				end = para
			}
			return rows[:end:end]
		}
		used += units
		if used >= target {
			return rows[:j:j]
		}
		i = j
	}
	if flush {
		return rows[:len(rows):len(rows)]
	}
	return nil
}

func interactionSection(heading string, rows []store.PendingRecord) string {
	var b strings.Builder
	b.WriteString(heading)
	var prev *store.MessageSpan
	for i, r := range rows {
		s := r.Span
		if i == 0 || !sameTurn(rows[i-1], r) {
			turn := s.Turn
			if turn == "" {
				turn = "unknown"
			}
			fmt.Fprintf(&b, "\n\nSession %s · Turn %s", s.Session, turn)
		}
		if prev == nil || prev.Message != s.Message || prev.Part+1 != s.Part {
			fmt.Fprintf(&b, "\n%s · Message %d · %s", s.Role, s.Ordinal, formatPendingRecordHeader(r))
			if s.Part > 1 {
				fmt.Fprintf(&b, " · continued (%d/%d)", s.Part, s.Parts)
			}
		}
		fmt.Fprintf(&b, "\n[r%d] %s", i, strings.TrimPrefix(r.Text, s.Role+": "))
		if s.Part < s.Parts && (i+1 == len(rows) || rows[i+1].Span.Message != s.Message) {
			fmt.Fprintf(&b, "\n(through part %d/%d)", s.Part, s.Parts)
		}
		prev = s
	}
	return b.String()
}

// A turn larger than a single model request is still one association
// decision. Do not turn the first fragment into historical evidence for
// the rest. A later ingestion is linked incrementally as usual.
func turnGroupEnd(batches [][]store.PendingRecord, start int) int {
	end := start + 1
	for end < len(batches) {
		prev, next := batches[end-1], batches[end]
		if !sameTurn(prev[len(prev)-1], next[0]) {
			break
		}
		end++
	}
	return end
}

// Give each extraction its own local thread namespace. Never modify an
// extraction in place: the same value is also held in the retry cache.
func joinTurn(xs []extraction, batches [][]store.PendingRecord) (*extraction, []store.PendingRecord, map[string]int) {
	if len(xs) == 1 {
		return &xs[0], batches[0], nil
	}
	var x extraction
	x.state = store.EmptyTimelineState()
	m := &x.state.Memory
	parts := map[string]int{}
	var records []store.PendingRecord
	for i, a := range xs {
		records = append(records, batches[i]...)
		x.state.Batches += a.state.Batches
		x.state.Failed += a.state.Failed
		x.result.Drops = append(x.result.Drops, a.result.Drops...)
		local := a.state.Memory
		ids := map[string]string{}
		for _, t := range local.Threads {
			key := m.AllocateThreadID()
			ids[t.ID], parts[key] = key, i
			t.ID = key
			m.Threads = append(m.Threads, t)
		}
		for _, ev := range local.Events {
			ev.Thread = ids[ev.Thread]
			m.Events = append(m.Events, ev)
		}
		for _, k := range local.FactOrder {
			if _, ok := m.Facts[k]; !ok {
				m.FactOrder = append(m.FactOrder, k)
			}
			for _, v := range local.Facts[k] {
				v.Thread = ids[v.Thread]
				m.Facts[k] = append(m.Facts[k], v)
			}
		}
		for _, d := range local.Directives {
			d.Thread = ids[d.Thread]
			m.Directives = append(m.Directives, d)
		}
	}
	return &x, records, parts
}

// A source may interleave with another session in wall-clock order.
// Only group known turns, preserving the order of their first occurrence.
// Event ordering at commit continues to use source timestamps.
type turnKey struct{ source, session, turn string }

func keyOf(r store.PendingRecord) turnKey {
	if r.Span == nil {
		return turnKey{}
	}
	return turnKey{r.SourceID, r.Span.Session, r.Span.Turn}
}

func groupTurns(rows []store.PendingRecord) {
	groups := map[turnKey][]store.PendingRecord{}
	for _, r := range rows {
		if k := keyOf(r); k.turn != "" {
			groups[k] = append(groups[k], r)
		}
	}
	if len(groups) == 0 {
		return
	}
	out := make([]store.PendingRecord, 0, len(rows))
	for _, r := range rows {
		k := keyOf(r)
		if k.turn == "" {
			out = append(out, r)
			continue
		}
		if g := groups[k]; len(g) > 0 {
			slices.SortStableFunc(g, func(a, b store.PendingRecord) int {
				if n := cmp.Compare(a.Span.Ordinal, b.Span.Ordinal); n != 0 {
					return n
				}
				if a.Span.Message != b.Span.Message {
					return cmp.Compare(a.Span.Message, b.Span.Message)
				}
				return cmp.Compare(a.Span.Start, b.Span.Start)
			})
			out = append(out, g...)
			delete(groups, k)
		}
	}
	copy(rows, out)
}

// Facts and directives can share a known turn with an event without
// manufacturing an event for each detail. Leave ambiguous evidence unbound.
func turnSupport(events []store.Event, records map[string]store.PendingRecord, threadOf map[string]string) func([]string) string {
	owner := map[turnKey]string{}
	for _, e := range events {
		for _, id := range e.Records {
			k := keyOf(records[id])
			if k.turn == "" {
				continue
			}
			t := threadOf[e.Thread]
			if prev, ok := owner[k]; ok && prev != t {
				owner[k] = ""
			} else {
				owner[k] = t
			}
		}
	}
	return func(ids []string) string {
		t := ""
		for _, id := range ids {
			candidate := owner[keyOf(records[id])]
			if candidate == "" || (t != "" && t != candidate) {
				return ""
			}
			t = candidate
		}
		return t
	}
}

// The model identifies duration. The program checks that the proposed
// evidence was actually supplied by the user, in one contiguous message.
// A cited answer, a guessed quote or a join across messages is insufficient.
func standingEvidence(records []store.PendingRecord, quote string) bool {
	if quote == "" {
		return false
	}
	rows := slices.Clone(records)
	slices.SortFunc(rows, func(a, b store.PendingRecord) int {
		if n := cmp.Compare(a.Span.Message, b.Span.Message); n != 0 {
			return n
		}
		return cmp.Compare(a.Span.Start, b.Span.Start)
	})
	var text strings.Builder
	var prev *store.MessageSpan
	for _, r := range rows {
		s := r.Span
		if s.Role != "user" {
			continue
		}
		if prev != nil && (prev.Message != s.Message || prev.End != s.Start) {
			if strings.Contains(text.String(), quote) {
				return true
			}
			text.Reset()
		}
		raw := strings.TrimPrefix(r.Text, "user: ")
		text.WriteString(raw[:min(len(raw), s.End-s.Start)])
		prev = s
	}
	return strings.Contains(text.String(), quote)
}
