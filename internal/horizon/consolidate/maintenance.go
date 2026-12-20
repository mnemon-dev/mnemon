package consolidate

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/store"
)

// Maintenance carries a grounded batch produced outside the standard model
// fold. The engine alone allocates identities, timestamps and evidence edges.
type Maintenance struct {
	Evidence []Witness
	Changes  []Change
}

type Witness struct {
	Source, Document, Hash string
	Start, End             int
}

type Change struct {
	Kind, Thread, Title, Key, Text string
	Evidence                       []int
	Conflict, Withdrawn            bool
}

func resolveWitness(w Witness, pending []store.PendingRecord) ([]store.PendingRecord, error) {
	if w.Document == "" || len(w.Hash) != 64 || w.Start < 0 || w.End <= w.Start {
		return nil, store.ErrSourceInvalid
	}
	parent := store.SourceDocumentIdentity(w.Source, w.Document)
	var rows []store.PendingRecord
	for _, r := range pending {
		p := r.Span
		if p == nil || r.SourceID != w.Source || p.Message != parent || p.SHA256 != w.Hash || p.Start >= w.End || p.End <= w.Start {
			continue
		}
		rows = append(rows, r)
	}
	if len(rows) == 0 {
		return nil, store.ErrSourceConflict
	}
	slices.SortFunc(rows, func(a, b store.PendingRecord) int { return a.Span.Start - b.Span.Start })
	at := w.Start
	for _, r := range rows {
		if r.Span.Start > at {
			return nil, store.ErrSourceInvalid
		}
		at = max(at, r.Span.End)
	}
	if at < w.End {
		return nil, store.ErrSourceInvalid
	}
	return rows, nil
}

type managedBatch struct {
	rows        [][]store.PendingRecord
	used        map[string]bool
	aliases     map[string]string
	titles      map[string]string
	usedWitness []bool
}

func (b *managedBatch) support(refs []int) ([]string, string, error) {
	if len(refs) == 0 || len(refs) > 64 {
		return nil, "", store.ErrSourceInvalid
	}
	var ids []string
	var date string
	for _, i := range refs {
		if i < 0 || i >= len(b.rows) {
			return nil, "", store.ErrSourceInvalid
		}
		b.usedWitness[i] = true
		for _, r := range b.rows[i] {
			if !slices.Contains(ids, r.ID) {
				ids = append(ids, r.ID)
			}
			b.used[r.ID] = true
			if r.ExplicitEventAt && store.CompareEventAt(r.EventAt, date) > 0 {
				date = r.EventAt
			}
		}
	}
	return ids, date, nil
}

func (b *managedBatch) add(m *store.TimelineMemory, c Change) error {
	if len(c.Thread) > 128 || c.Thread == "" || len(c.Title) > 512 || len(c.Key) > 512 || len(c.Text) > 4096 || strings.TrimSpace(c.Text) == "" || !utf8.ValidString(c.Text) {
		return store.ErrSourceInvalid
	}
	ids, date, err := b.support(c.Evidence)
	if err != nil {
		return err
	}
	t := b.aliases[c.Thread]
	if t == "" {
		if strings.HasPrefix(c.Thread, "new:") {
			if strings.TrimSpace(c.Title) == "" || c.Kind != "event" {
				return store.ErrSourceInvalid
			}
			t = m.AllocateThreadID()
			m.Threads = append(m.Threads, store.Thread{ID: t, Title: c.Title, OriginRecord: ids[0]})
		} else {
			if b.titles[c.Thread] == "" || b.titles[c.Thread] != c.Title {
				return store.ErrSourceConflict
			}
			t = c.Thread
		}
		b.aliases[c.Thread] = t
	}
	switch c.Kind {
	case "event":
		m.Events = append(m.Events, store.Event{Text: c.Text, Date: date, Records: ids, Thread: t})
	case "fact":
		if strings.TrimSpace(c.Key) == "" {
			return store.ErrSourceInvalid
		}
		if m.Facts == nil {
			m.Facts = map[string][]store.FactValue{}
		}
		if _, ok := m.Facts[c.Key]; !ok {
			m.FactOrder = append(m.FactOrder, c.Key)
		}
		v := store.FactValue{Value: c.Text, Date: date, Thread: t, Records: ids, Conflict: c.Conflict}
		if c.Withdrawn {
			v.Withdrawn = &c.Withdrawn
		}
		m.Facts[c.Key] = append(m.Facts[c.Key], v)
	case "directive":
		m.Directives = append(m.Directives, store.Directive{Text: c.Text, Date: date, Thread: t, Records: ids})
	default:
		return store.ErrSourceInvalid
	}
	return nil
}

func applyMaintenance(s *store.TimelineState, pending []store.PendingRecord, plan *Maintenance) (map[string]string, error) {
	if len(plan.Evidence) == 0 || len(plan.Evidence) > 128 || len(plan.Changes) == 0 || len(plan.Changes) > 128 {
		return nil, store.ErrSourceInvalid
	}
	b := managedBatch{used: map[string]bool{}, aliases: map[string]string{}, titles: map[string]string{}, usedWitness: make([]bool, len(plan.Evidence))}
	for _, t := range s.Memory.Threads {
		b.titles[t.ID] = t.Title
	}
	for _, ref := range plan.Evidence {
		rows, err := resolveWitness(ref, pending)
		if err != nil {
			return nil, err
		}
		b.rows = append(b.rows, rows)
	}
	mem := cloneMemory(s.Memory)
	for _, c := range plan.Changes {
		if err := b.add(&mem, c); err != nil {
			return nil, err
		}
	}
	if slices.Contains(b.usedWitness, false) {
		return nil, store.ErrSourceInvalid
	}
	// Leave unrelated documents untouched, even when the source checkpoint
	// includes work submitted by a different request.
	var batch []store.PendingRecord
	for _, p := range pending {
		if b.used[p.ID] {
			batch = append(batch, p)
		}
	}
	s.Memory = mem
	s.CompleteSourceBatch(batch, false)
	s.Pending = store.RemovePendingInPlace(s.Pending, batch)
	s.OrderByEvidence()
	s.Batches++
	return b.aliases, nil
}
