package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// SyncDocumentDelete specifies a version-checked document deletion within a sync batch.
type SyncDocumentDelete struct {
	ID        string `json:"id"`
	IfVersion string `json:"ifVersion,omitempty"`
}

// SyncSourceRequest atomically applies document upserts and versioned deletes
// against a single Source in one CAS revision commit (0 model calls).
type SyncSourceRequest struct {
	SourceID         string                                                  `json:"sourceId"`
	Upserts          []PutSourceDocumentRequest                              `json:"upserts,omitempty"`
	Deletes          []SyncDocumentDelete                                    `json:"deletes,omitempty"`
	AutoCreateSource *SourceSpec                                             `json:"-"`
	Receipt          *WriteReceiptSpec                                       `json:"-"`
	BuildResponse    func(res SyncSourceResult, rev, receiptID string) string `json:"-"`
}

// SyncSourceResult reports the resulting Source status and mutated document versions.
type SyncSourceResult struct {
	Source     Source           `json:"source"`
	Upserted   []SourceDocument `json:"upserted"`
	Deleted    []string         `json:"deleted"`
	Revision   string           `json:"-"`
	TotalBytes int64            `json:"-"`
}

// SyncSourceDocuments atomically applies upserts and deletes to req.SourceID.
func (s *Store) SyncSourceDocuments(ctx context.Context, overlay *Overlay, req SyncSourceRequest) (SyncSourceResult, error) {
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
		prev, found, err := s.CheckWriteReceiptReplay(ctx, *req.Receipt)
		if err != nil {
			return SyncSourceResult{}, err
		}
		if found {
			req.Receipt.Committed = prev
			req.Receipt.Replayed = true
			return SyncSourceResult{}, nil
		}
	}
	for range 3 {
		out, err := s.syncSourceDocuments(ctx, overlay, req)
		if errors.Is(err, errReceiptAlreadyCommitted) {
			return SyncSourceResult{}, nil
		}
		if !errors.Is(err, ErrConflict) {
			return out, err
		}
	}
	return SyncSourceResult{}, ErrSourceConflict
}

func (s *Store) syncSourceDocuments(ctx context.Context, overlay *Overlay, req SyncSourceRequest) (SyncSourceResult, error) {
	if !validSourceID(req.SourceID) || len(req.Upserts)+len(req.Deletes) > 2000 {
		return SyncSourceResult{}, ErrSourceInvalid
	}
	source, sourceVal, revisionHash, err := s.SourceAt(ctx, "", req.SourceID)
	var autoSourceUpsert *Upsert
	if errors.Is(err, ErrSourceNotFound) && req.AutoCreateSource != nil {
		autoSpec := *req.AutoCreateSource
		if autoSpec.ID == "" {
			autoSpec.ID = req.SourceID
		}
		if autoSpec.ID != req.SourceID {
			return SyncSourceResult{}, ErrSourceInvalid
		}
		if nErr := normalizeSource(&autoSpec); nErr != nil {
			return SyncSourceResult{}, nErr
		}
		source = sourceState{Spec: autoSpec}
		sourceVal = sourceValue(source)
		encoded := encodeRecord(sourceVal, "")
		autoSourceUpsert = &encoded
	} else if err != nil {
		return SyncSourceResult{}, err
	}

	seen := make(map[string]bool, len(req.Upserts)+len(req.Deletes))
	normalizedUpserts := make([]PutSourceDocumentRequest, len(req.Upserts))
	var totalBytes int64
	for i := range req.Upserts {
		u := req.Upserts[i]
		if u.SourceID == "" {
			u.SourceID = req.SourceID
		}
		if u.SourceID != req.SourceID {
			return SyncSourceResult{}, ErrSourceInvalid
		}
		if err := normalizeSourceDocument(&u); err != nil {
			return SyncSourceResult{}, err
		}
		if u.SyntheticOrigin == "" && source.Spec.SyntheticOrigin != "" {
			u.SyntheticOrigin = source.Spec.SyntheticOrigin
		}
		if seen[u.ID] {
			return SyncSourceResult{}, ErrSourceInvalid
		}
		seen[u.ID] = true
		normalizedUpserts[i] = u
		totalBytes += int64(len(u.Content))
	}
	for _, d := range req.Deletes {
		if d.ID == "" || len(d.ID) > 512 || seen[d.ID] {
			return SyncSourceResult{}, ErrSourceInvalid
		}
		seen[d.ID] = true
	}

	out := SyncSourceResult{
		Upserted:   []SourceDocument{},
		Deleted:    []string{},
		Revision:   revisionHash,
		TotalBytes: totalBytes,
	}
	if len(normalizedUpserts) == 0 && len(req.Deletes) == 0 && autoSourceUpsert == nil {
		src, err := s.GetSource(ctx, overlay, req.SourceID)
		if err != nil {
			return SyncSourceResult{}, err
		}
		out.Source = src
		if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
			spec := *req.Receipt
			spec.SourceID = req.SourceID
			if req.BuildResponse != nil {
				spec.BuildResponse = func(rev, rid string) string {
					return req.BuildResponse(out, rev, rid)
				}
			}
			rec, replayed, cErr := s.CommitUnchangedWriteReceipt(ctx, spec, revisionHash)
			if cErr != nil {
				return SyncSourceResult{}, cErr
			}
			req.Receipt.Committed = rec
			req.Receipt.Replayed = replayed
		}
		return out, nil
	}

	allUpserts := []Upsert{}
	if autoSourceUpsert != nil {
		allUpserts = append(allUpserts, *autoSourceUpsert)
	}
	allDeletes := []string{}

	for _, u := range normalizedUpserts {
		old, _, err := s.SourceDocumentAt(ctx, revisionHash, req.SourceID, u.ID)
		if err != nil && !errors.Is(err, ErrSourceNotFound) {
			return SyncSourceResult{}, err
		}
		existsActive := err == nil && old.Data["deleted"] != true
		if existsActive {
			oldDoc := documentOf(old)
			if sameSourceDocument(oldDoc, u) {
				out.Upserted = append(out.Upserted, oldDoc)
				continue
			}
			if u.ForceReplace {
				if u.IfVersion != "" && u.IfVersion != oldDoc.Version {
					return SyncSourceResult{}, ErrSourceConflict
				}
			} else if source.Spec.Writes != "replace" || u.IfVersion != oldDoc.Version {
				return SyncSourceResult{}, ErrSourceConflict
			}
		} else if u.IfVersion != "" {
			return SyncSourceResult{}, ErrSourceConflict
		}

		value, upserts := sourceDocumentRecords(u, old.Version+1)
		if old.CreatedAt != "" {
			value.CreatedAt = old.CreatedAt
		}
		upserts[0] = encodeRecord(value, "")
		for _, ref := range documentOf(old).Records {
			allDeletes = append(allDeletes, ref.ID)
		}
		allUpserts = append(allUpserts, upserts...)
		out.Upserted = append(out.Upserted, documentOf(value))
	}

	for _, d := range req.Deletes {
		value, _, err := s.SourceDocumentAt(ctx, revisionHash, req.SourceID, d.ID)
		if err != nil {
			return SyncSourceResult{}, err
		}
		if value.Data["deleted"] == true {
			if d.IfVersion != "" && value.Data["deletedVersion"] == d.IfVersion {
				out.Deleted = append(out.Deleted, d.ID)
				continue
			}
			return SyncSourceResult{}, ErrSourceConflict
		}
		if d.IfVersion == "" || d.IfVersion != documentOf(value).Version {
			return SyncSourceResult{}, ErrSourceConflict
		}
		for _, ref := range documentOf(value).Records {
			allDeletes = append(allDeletes, ref.ID)
		}
		value.Content = ""
		value.Data["deleted"], value.Data["deletedVersion"], value.Data["records"] = true, d.IfVersion, []Reference{}
		value.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		value.Version++
		allUpserts = append(allUpserts, encodeRecord(value, ""))
		out.Deleted = append(out.Deleted, d.ID)
	}

	if len(allUpserts) > 0 || len(allDeletes) > 0 {
		slices.Sort(allDeletes)
		allDeletes = slices.Compact(allDeletes)
		completed := map[string]SourceProgress{}
		if overlay != nil {
			organizer, _, tErr := overlay.LoadTimelines(ctx, Scope{})
			if tErr != nil {
				return SyncSourceResult{}, tErr
			}
			completed = organizer.SourceProcessed
		}
		resolved, rErr := s.ResolveEffectiveScope(ctx, revisionHash, Scope{SourceIDs: []string{req.SourceID}})
		if rErr != nil {
			return SyncSourceResult{}, rErr
		}
		onCommit := func(txCtx context.Context, tx *sql.Tx, newRev string) error {
			computedSrc, sErr := s.sourceStatusInTx(txCtx, tx, source, sourceVal, completed, resolved, newRev)
			if sErr != nil {
				return sErr
			}
			out.Source = computedSrc
			out.Revision = newRev
			if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
				spec := *req.Receipt
				spec.SourceID = req.SourceID
				if req.BuildResponse != nil {
					spec.BuildResponse = func(rev, rid string) string {
						return req.BuildResponse(out, rev, rid)
					}
				}
				rec, replayed, iErr := InsertWriteReceiptTx(txCtx, tx, spec, newRev)
				if iErr != nil {
					return iErr
				}
				req.Receipt.Committed = rec
				if replayed {
					req.Receipt.Replayed = true
					return errReceiptAlreadyCommitted
				}
			}
			return nil
		}
		if _, err := s.Put(ctx, PutRequest{
			ExpectedRevision: &revisionHash,
			Upsert:           allUpserts,
			Delete:           allDeletes,
			OnTxCommit:       onCommit,
		}); err != nil {
			return SyncSourceResult{}, err
		}
		return out, nil
	}

	src, err := s.GetSource(ctx, overlay, req.SourceID)
	if err != nil {
		return SyncSourceResult{}, err
	}
	out.Source = src
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
		spec := *req.Receipt
		spec.SourceID = req.SourceID
		if req.BuildResponse != nil {
			spec.BuildResponse = func(rev, rid string) string {
				return req.BuildResponse(out, rev, rid)
			}
		}
		rec, replayed, cErr := s.CommitUnchangedWriteReceipt(ctx, spec, revisionHash)
		if cErr != nil {
			return SyncSourceResult{}, cErr
		}
		req.Receipt.Committed = rec
		req.Receipt.Replayed = replayed
	}
	return out, nil
}

// DeleteSource deletes a Source and all of its documents and active chunks in one CAS commit.
func (s *Store) DeleteSource(ctx context.Context, id, ifVersion string) error {
	for range 3 {
		err := s.deleteSource(ctx, id, ifVersion)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrSourceConflict
}

func (s *Store) deleteSource(ctx context.Context, id, ifVersion string) error {
	_, old, revisionHash, err := s.SourceAt(ctx, "", id)
	if err != nil {
		return err
	}
	currentVersion := reference(old.ID, recordJSON(old)).Hash
	if ifVersion != "" && ifVersion != currentVersion {
		return ErrSourceConflict
	}
	remove := []string{old.ID}
	docQuery, err := s.Query(ctx, QueryRequest{
		Revision: revisionHash,
		Scope:    Scope{SourceIDs: []string{id}},
		Input: map[string]json.RawMessage{
			"kind":     json.RawMessage(`"memory-document"`),
			"archived": json.RawMessage(`true`),
			"recent":   json.RawMessage(`false`),
		},
	})
	if err != nil {
		return err
	}
	remove = append(remove, docQuery.IDs...)
	_, heads, err := s.Heads(ctx, revisionHash, Scope{SourceIDs: []string{id}})
	if err != nil {
		return err
	}
	for _, h := range heads {
		remove = append(remove, h.ID)
	}
	slices.Sort(remove)
	remove = slices.Compact(remove)
	_, err = s.Put(ctx, PutRequest{
		ExpectedRevision: &revisionHash,
		Delete:           remove,
	})
	return err
}
