package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// A timeline can settle without changing the raw revision. Check the
// additional fence inside the raw transaction, before rewriting any row.
func checkPendingDocuments(ctx context.Context, tx *sql.Tx, ids []string) error {
	for len(ids) > 0 {
		n := min(len(ids), 400)
		args := make([]any, n)
		for i, id := range ids[:n] {
			args[i] = id
		}
		var count int
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM hz_records WHERE consolidated=0 AND record_id IN ("+sqlPlaceholders(n)+")", args...).Scan(&count)
		if err != nil {
			return err
		}
		if count != n {
			return ErrSourceConflict
		}
		ids = ids[n:]
	}
	return nil
}

// Enrich the original chunks, without re-splitting or retiring their IDs.
// The raw CAS assigns new row versions, so SourceWorkForTargets drops stale
// pending entries and reads the positioned evidence on the next pass.
func (s *Store) fillSessionPosition(ctx context.Context, revision string, parent recordValue, doc SourceDocument, pos *SessionPosition) (sourceDocumentPlan, error) {
	if len(doc.Records) == 0 || parent.ID != SourceDocumentIdentity(doc.SourceID, doc.ID) {
		return sourceDocumentPlan{}, ErrSourceConflict
	}
	ids := make([]string, len(doc.Records))
	for i, ref := range doc.Records {
		ids[i] = ref.ID
	}
	rawByID := make(map[string]string, len(ids))
	for start := 0; start < len(ids); start += 500 {
		batch := ids[start:min(start+500, len(ids))]
		snapshot, err := s.Get(ctx, GetRequest{Revision: revision, IDs: batch})
		if err != nil {
			return sourceDocumentPlan{}, err
		}
		if len(snapshot.Records) != len(batch) {
			return sourceDocumentPlan{}, ErrSourceConflict
		}
		for _, raw := range snapshot.Records {
			var key struct{ ID string }
			if json.Unmarshal([]byte(raw), &key) != nil {
				return sourceDocumentPlan{}, ErrSourceConflict
			}
			rawByID[key.ID] = raw
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	digest := textHash(doc.Content)
	rows := make([]Upsert, len(ids)+1)
	links := make([]Reference, len(ids))
	for i, ref := range doc.Records {
		raw := rawByID[ref.ID]
		var child recordValue
		if reference(ref.ID, raw) != ref || json.Unmarshal([]byte(raw), &child) != nil ||
			!matchingSessionChunk(parent, child) {
			return sourceDocumentPlan{}, ErrSourceConflict
		}
		child.UpdatedAt = now
		child.Data["position"] = pos
		child.Data["messageSHA256"] = digest
		child.Data["part"], child.Data["parts"] = i+1, len(ids)
		heading, _ := child.Data["heading"].(string)
		rows[i+1] = encodeRecord(child, buildChunkSearchText(child.Title, heading, nil, child.Content))
		links[i] = reference(child.ID, rows[i+1].RecordJSON)
	}
	parent.UpdatedAt = now
	parent.Data["position"] = pos
	parent.Data["records"] = toCanonicalData(links)
	rows[0] = encodeRecord(parent, "")
	return sourceDocumentPlan{doc: documentOf(parent), upserts: rows, pending: []string{parent.ID}}, nil
}

func matchingSessionChunk(parent, child recordValue) bool {
	start, okStart := child.Data["start"].(float64)
	end, okEnd := child.Data["end"].(float64)
	return child.Kind == "memory-record" && child.State == "active" &&
		child.Data["documentID"] == parent.ID && child.Data["position"] == nil &&
		child.Data["sourceId"] == parent.Data["sourceId"] && child.Data["sourceDocumentId"] == parent.Data["sourceDocumentId"] &&
		child.Data["role"] == parent.Data["role"] && child.Data["source"] == parent.Data["source"] &&
		okStart && okEnd && start >= 0 && start < end && end <= float64(len(parent.Content)) &&
		start == float64(int(start)) && end == float64(int(end)) && parent.Content[int(start):int(end)] == child.Content
}
