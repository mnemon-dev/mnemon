package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The timeline is authoritative. Identities move with an entry, never with
// its display order. Allocate only at the persistence boundary: extraction
// and JEV never see (or choose) the identifiers.
func shortIdentity(parts ...string) string {
	b, _ := json.Marshal(parts)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16])
}

type entryAllocator struct {
	scope, parent string
	seen          map[string]bool
	slots         map[string]int
}

func (a *entryAllocator) assign(id *string, kind string, refs []string) error {
	prefix := a.scope + ":" + kind + ":"
	if *id == "" {
		// A birth address is local to the CAS parent and the founding witness.
		// A single passage can support several distinct claims.
		origin := ""
		if len(refs) > 0 {
			origin = refs[0]
		}
		n := a.slots[origin]
		for {
			*id = prefix + "u" + shortIdentity(a.parent, origin) + "." + strconv.Itoa(n)
			n++
			if !a.seen[*id] {
				break
			}
		}
		a.slots[origin] = n
	}
	if !strings.HasPrefix(*id, prefix) || len(*id) == len(prefix) || a.seen[*id] {
		return errors.New("duplicate or out-of-scope timeline identity")
	}
	a.seen[*id] = true
	return nil
}

func marshalTimeline(scope Scope, parent string, state *TimelineState) ([]byte, error) {
	if err := state.BindIdentities(scope, parent); err != nil {
		return nil, err
	}
	return json.Marshal(state)
}

// BindIdentities prepares an owned candidate before committing an incremental
// fold. The next batch continues with exactly the IDs persisted by this CAS.
func (state *TimelineState) BindIdentities(scope Scope, parent string) error {
	scope.SourceIDs = nil
	ws := hzWorkspaceIDForScope(scope)
	a := entryAllocator{ws, parent, map[string]bool{}, map[string]int{}}
	m := &state.Memory
	// Stage new IDs on private slices, never mutate the caller on CAS loss.
	if slices.ContainsFunc(m.Events, func(ev Event) bool { return ev.EventID == "" }) {
		m.Events = slices.Clone(m.Events)
	}
	keys := orderedFactKeys(*m)
	next := make(map[string][]FactValue, len(m.Facts))
	if len(m.Facts) != len(keys) {
		return errors.New("invalid timeline fact order")
	}
	for i := range m.Events {
		ev := &m.Events[i]
		if err := a.assign(&ev.EventID, "ev", ev.Records); err != nil {
			return err
		}
	}
	for _, key := range keys {
		if _, ok := next[key]; ok {
			return errors.New("duplicate timeline fact key")
		}
		vs, exists := m.Facts[key]
		if !exists {
			return errors.New("unknown timeline fact key")
		}
		if slices.ContainsFunc(vs, func(f FactValue) bool { return f.FactID == "" }) {
			vs = slices.Clone(vs)
		}
		for i := range vs {
			if err := a.assign(&vs[i].FactID, "fact", vs[i].Records); err != nil {
				return err
			}
		}
		next[key] = vs
	}
	m.Facts = next
	return nil
}

// Upgrade a v1 payload on read, before Normalize can reorder or prune it.
// Read-only until the next successful normal CAS. Never reconstruct a fact
// ordinal from the newly sorted chain: use its existing evidence join.
func (o *Overlay) adoptProjectionIDs(ctx context.Context, scope Scope, token string, m *TimelineMemory) error {
	ws := hzWorkspaceIDForScope(scope)
	for i := range m.Events {
		if m.Events[i].EventID == "" {
			m.Events[i].EventID = ws + ":ev:" + strconv.Itoa(i)
		}
	}
	missing := false
	for _, vs := range m.Facts {
		if slices.ContainsFunc(vs, func(v FactValue) bool { return v.FactID == "" }) {
			missing = true
			break
		}
	}
	if !missing {
		return nil
	}
	rows, err := o.readDB().QueryContext(ctx, `SELECT f.fact_id,f.key,f.value,coalesce(e.chunk_id,'')
 FROM hz_facts f LEFT JOIN hz_evidence e ON e.target_kind='fact' AND e.target_id=f.fact_id
 WHERE f.workspace_id=? AND EXISTS(SELECT 1 FROM timelines WHERE scope=? AND token=?)
 ORDER BY f.fact_id`, ws, scopeKey(scope), token)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil
		}
		return fmt.Errorf("read legacy claim bindings: %w", err)
	}
	defer rows.Close()
	type entry struct {
		key, value string
		refs       []string
	}
	old := map[string]entry{}
	var order []string
	for rows.Next() {
		var id, k, v, r string
		if err := rows.Scan(&id, &k, &v, &r); err != nil {
			return err
		}
		x, ok := old[id]
		if !ok {
			order = append(order, id)
		}
		x.key = k
		x.value = v
		if r != "" {
			x.refs = append(x.refs, r)
		}
		old[id] = x
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range order {
		x := old[id]
		vs := m.Facts[x.key]
		for j, v := range vs {
			if v.FactID == "" && v.Value == x.value && sameWitnesses(v.Records, x.refs) {
				vs[j].FactID = id
				break
			}
		}
	}
	return nil
}

func sameWitnesses(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if slices.Equal(a, b) {
		return true
	}
	a = slices.Clone(a)
	b = slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// Check the previous projection before it is replaced in the same transaction.
// Link backfills may move a statement to another key or thread and evidence
// may grow or shrink. A different statement must get its own ID.
func validateBindings(ctx context.Context, tx *sql.Tx, ws string, m TimelineMemory) error {
	type binding struct {
		text string
		refs []string
	}
	next := make(map[string]binding, len(m.Events)+len(m.Facts))
	for _, ev := range m.Events {
		next[ev.EventID] = binding{ev.Text, ev.Records}
	}
	for _, vs := range m.Facts {
		for _, v := range vs {
			next[v.FactID] = binding{v.Value, v.Records}
		}
	}
	if len(next) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT v.event_id,v.summary,e.chunk_id
 FROM hz_events v JOIN hz_threads t ON t.thread_id=v.thread_id
 LEFT JOIN hz_evidence e ON e.target_kind='event' AND e.target_id=v.event_id WHERE t.workspace_id=?
 UNION ALL SELECT f.fact_id,f.value,e.chunk_id
 FROM hz_facts f
 LEFT JOIN hz_evidence e ON e.target_kind='fact' AND e.target_id=f.fact_id WHERE f.workspace_id=?`, ws, ws)
	if err != nil {
		return fmt.Errorf("read existing identity bindings: %w", err)
	}
	defer rows.Close()
	shared := make(map[string]bool)
	for rows.Next() {
		var id, text string
		var chunk sql.NullString
		if err := rows.Scan(&id, &text, &chunk); err != nil {
			return err
		}
		b, ok := next[id]
		if !ok {
			continue
		}
		if text != b.text {
			return errors.New("timeline identity cannot be reassigned")
		}
		if chunk.Valid && !shared[id] {
			shared[id] = slices.Contains(b.refs, chunk.String)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ok := range shared {
		if !ok {
			return errors.New("timeline identity lost its original witnesses")
		}
	}
	return nil
}
