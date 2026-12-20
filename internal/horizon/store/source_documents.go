package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

type SourceDocument struct {
	Position        *SessionPosition `json:"position,omitempty"`
	SourceID        string           `json:"sourceId"`
	ID              string           `json:"id"`
	Role            string           `json:"role,omitempty"`
	Title           string           `json:"title"`
	Content         string           `json:"content"`
	Locator         string           `json:"locator,omitempty"`
	EventAt         string           `json:"eventAt,omitempty"`
	Supersedes      []string         `json:"supersedes,omitempty"`
	SyntheticOrigin string           `json:"syntheticOrigin,omitempty"`
	Version         string           `json:"version"`
	Generation      int              `json:"generation"`
	UpdatedAt       string           `json:"updatedAt"`
	Records         []Reference      `json:"records"`
	RecordCount     int              `json:"recordCount"`
}

// SessionPosition is supplied by the source. It carries no free-form
// transcript or prompt text. Turn may be unknown in a partial read.
type SessionPosition struct {
	Session string `json:"session"`
	Turn    string `json:"turn,omitempty"`
	Ordinal int    `json:"ordinal"`
}

type PutSourceDocumentRequest struct {
	Position        *SessionPosition                                       `json:"position,omitempty"`
	SourceID        string                                                 `json:"sourceId"`
	ID              string                                                 `json:"id"`
	Role            string                                                 `json:"role,omitempty"`
	Title           string                                                 `json:"title,omitempty"`
	Content         string                                                 `json:"content"`
	Locator         string                                                 `json:"locator,omitempty"`
	EventAt         string                                                 `json:"eventAt,omitempty"`
	Supersedes      []string                                               `json:"supersedes,omitempty"`
	IfVersion       string                                                 `json:"ifVersion,omitempty"`
	SyntheticOrigin string                                                 `json:"syntheticOrigin,omitempty"`
	ForceReplace    bool                                                   `json:"-"`
	Receipt         *WriteReceiptSpec                                      `json:"-"`
	BuildResponse   func(doc SourceDocument, rev, receiptID string) string `json:"-"`
}

type SourceDocumentList struct {
	Documents []SourceDocument `json:"documents"`
	Revision  string           `json:"revision"`
	Next      string           `json:"next,omitempty"`
}

func documentOf(value recordValue) SourceDocument {
	dataString := func(key string) string { s, _ := value.Data[key].(string); return s }
	// JSON decoding turns a position into a map. Restore the original field
	// order before hashing so a receipt version survives a reload.
	position, _ := value.Data["position"].(*SessionPosition)
	if p := value.Data["position"]; p != nil && position == nil {
		raw, _ := json.Marshal(p)
		if json.Unmarshal(raw, &position) == nil {
			value.Data = maps.Clone(value.Data)
			value.Data["position"] = position
		}
	}
	out := SourceDocument{Position: position, SourceID: dataString("sourceId"), ID: dataString("sourceDocumentId"), Role: dataString("role"), Title: value.Title,
		Content: value.Content, Locator: dataString("source"), EventAt: dataString("eventAt"), SyntheticOrigin: dataString("syntheticOrigin"), Generation: value.Version,
		Version: reference(value.ID, recordJSON(value)).Hash, UpdatedAt: value.UpdatedAt, Records: []Reference{}}
	if rawVal, ok := value.Data["supersedes"]; ok && rawVal != nil {
		if b, err := json.Marshal(rawVal); err == nil {
			_ = json.Unmarshal(b, &out.Supersedes)
		}
	}
	raw, _ := json.Marshal(value.Data["records"])
	_ = json.Unmarshal(raw, &out.Records)
	out.RecordCount = len(out.Records)
	return out
}

func (s *Store) ListFullSourceDocuments(ctx context.Context, source string) ([]SourceDocument, error) {
	if !validSourceID(source) {
		return nil, ErrSourceInvalid
	}
	_, values, err := s.SourceValues(ctx, "", "memory-document", source)
	if err != nil {
		return nil, err
	}
	out := make([]SourceDocument, 0, len(values))
	for _, v := range values {
		if v.Data["deleted"] == true {
			continue
		}
		out = append(out, documentOf(v))
	}
	slices.SortFunc(out, func(a, b SourceDocument) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return out, nil
}

func (s *Store) SourceDocumentAt(ctx context.Context, revision, source, id string) (recordValue, string, error) {
	if !validSourceID(source) || !safety.ViewString(id, 512) {
		return recordValue{}, "", ErrSourceInvalid
	}
	snap, err := s.Get(ctx, GetRequest{Revision: revision, IDs: []string{sourceIdentity("document", source, id)}})
	if err != nil {
		return recordValue{}, "", err
	}
	if len(snap.Records) == 0 {
		return recordValue{}, snap.Revision, ErrSourceNotFound
	}
	var value recordValue
	if json.Unmarshal([]byte(snap.Records[0]), &value) != nil || value.Kind != "memory-document" ||
		value.Data["sourceId"] != source || value.Data["sourceDocumentId"] != id {
		return value, snap.Revision, ErrSourceInvalid
	}
	return value, snap.Revision, nil
}

func (s *Store) GetSourceDocument(ctx context.Context, source, id string) (SourceDocument, error) {
	return s.GetSourceDocumentAt(ctx, "", source, id)
}

func (s *Store) GetSourceDocumentAt(ctx context.Context, revision, source, id string) (SourceDocument, error) {
	value, _, err := s.SourceDocumentAt(ctx, revision, source, id)
	if err != nil {
		return SourceDocument{}, err
	}
	if value.Data["deleted"] == true {
		return SourceDocument{}, ErrSourceNotFound
	}
	return documentOf(value), nil
}

func (s *Store) ListSourceDocuments(ctx context.Context, source string) (SourceDocumentList, error) {
	return s.ListSourceDocumentsPage(ctx, source, "", 50)
}

func (s *Store) ListSourceDocumentsPage(ctx context.Context, source, after string, limit int) (SourceDocumentList, error) {
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > 1000 || len(after) > 512 {
		return SourceDocumentList{}, ErrSourceInvalid
	}
	_, _, revision, err := s.SourceAt(ctx, "", source)
	if err != nil {
		return SourceDocumentList{}, err
	}
	query, err := s.Query(ctx, QueryRequest{Revision: revision, Scope: Scope{SourceIDs: []string{source}},
		Input: map[string]json.RawMessage{"kind": json.RawMessage(`"memory-document"`), "archived": json.RawMessage(`true`), "recent": json.RawMessage(`false`)}})
	if err != nil {
		return SourceDocumentList{}, err
	}
	out := SourceDocumentList{Revision: revision, Documents: []SourceDocument{}}
	ids := slices.Clone(query.IDs)
	slices.Sort(ids)
	start := 0
	if after != "" {
		start = slices.Index(ids, after) + 1
		if start == 0 {
			return out, ErrSourceConflict
		}
	}
	for start < len(ids) && len(out.Documents) < limit {
		end := min(len(ids), start+limit-len(out.Documents))
		snapshot, err := s.Get(ctx, GetRequest{Revision: revision, IDs: ids[start:end]})
		if err != nil {
			return out, err
		}
		for _, raw := range snapshot.Records {
			var value recordValue
			if json.Unmarshal([]byte(raw), &value) != nil {
				return out, ErrSourceInvalid
			}
			if value.Data["deleted"] == true {
				continue
			}
			doc := documentOf(value)
			doc.Content, doc.Records = "", []Reference{}
			out.Documents = append(out.Documents, doc)
		}
		start = end
	}
	if start < len(ids) {
		out.Next = ids[start-1]
	}
	return out, nil
}

// ValidatePutDocument validates and normalizes a PutSourceDocumentRequest in memory without touching SQLite.
func ValidatePutDocument(req *PutSourceDocumentRequest) error {
	if req == nil {
		return ErrSourceInvalid
	}
	return normalizeSourceDocument(req)
}

func normalizeSourceDocument(req *PutSourceDocumentRequest) error {
	req.Role = strings.TrimSpace(req.Role)
	if p := req.Position; p != nil {
		if !documentID.MatchString(p.Session) || (p.Turn != "" && !documentID.MatchString(p.Turn)) || p.Ordinal < 0 || (req.Role != "user" && req.Role != "assistant") {
			return ErrSourceInvalid
		}
	}
	if !validSourceID(req.SourceID) || !safety.ViewString(req.ID, 512) || !validSourceText(req.Content, 4000000) ||
		!validSourceText(req.Locator, 4096) || (req.Role != "" && !safety.ViewString(req.Role, 64)) {
		return ErrSourceInvalid
	}
	var ok bool
	if req.Supersedes, ok = normalizeSupersedesList(req.Supersedes, req.ID); !ok {
		return ErrSourceInvalid
	}
	if req.Title != "" && !safety.ViewString(req.Title, 1024) {
		return ErrSourceInvalid
	}
	if req.EventAt != "" {
		at, err := time.Parse(time.RFC3339Nano, req.EventAt)
		if err != nil {
			return ErrSourceInvalid
		}
		req.EventAt = at.UTC().Format(time.RFC3339Nano)
	}
	if req.Role == "" && (req.Title == "" || req.EventAt == "" || len(req.Supersedes) == 0) {
		insp := inspectRecordContent(req.Content, req.Role)
		if req.Title == "" && insp.fmTitle != "" && safety.ViewString(insp.fmTitle, 1024) {
			req.Title = insp.fmTitle
		}
		if req.EventAt == "" && insp.fmEventAt != "" {
			req.EventAt = insp.fmEventAt
		}
		if len(req.Supersedes) == 0 {
			for _, sup := range insp.fmSupersedes {
				if len(req.Supersedes) >= 50 {
					break
				}
				if sup != "" && sup != req.ID && safety.ViewString(sup, 512) && !slices.Contains(req.Supersedes, sup) {
					req.Supersedes = append(req.Supersedes, sup)
				}
			}
		}
	}
	if req.Title == "" && req.Role == "" {
		req.Title = req.ID
	}
	return nil
}

func sameDocMeta(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	var ma, mb map[string]any
	_ = json.Unmarshal(ja, &ma)
	_ = json.Unmarshal(jb, &mb)
	return reflect.DeepEqual(ma, mb)
}

func sameSourceDocument(old SourceDocument, req PutSourceDocumentRequest) bool {
	return old.Content == req.Content && old.Role == req.Role && old.Title == req.Title &&
		old.Locator == req.Locator && old.EventAt == req.EventAt &&
		slices.Equal(old.Supersedes, req.Supersedes)
}

// PutSourceDocument replaces a document and its children in one raw-store CAS.
// Chunk identities include a monotone document generation: old derived ID-only
// references cannot silently acquire replacement text, even after delete/recreate.
func (s *Store) PutSourceDocument(ctx context.Context, req PutSourceDocumentRequest) (SourceDocument, error) {
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
		prev, found, err := s.CheckWriteReceiptReplay(ctx, *req.Receipt)
		if err != nil {
			return SourceDocument{}, err
		}
		if found {
			req.Receipt.Committed = prev
			req.Receipt.Replayed = true
			return SourceDocument{}, nil
		}
	}
	for range 3 {
		out, err := s.putSourceDocument(ctx, req)
		if errors.Is(err, errReceiptAlreadyCommitted) {
			return SourceDocument{}, nil
		}
		if !errors.Is(err, ErrConflict) {
			return out, err
		}
	}
	return SourceDocument{}, ErrSourceConflict
}

// Retry only the store-wide CAS: another document's write must not masquerade
// as a lost update. The document/source preconditions are checked again each time.
func (s *Store) putSourceDocument(ctx context.Context, req PutSourceDocumentRequest) (SourceDocument, error) {
	if err := normalizeSourceDocument(&req); err != nil {
		return SourceDocument{}, err
	}
	source, _, revision, err := s.SourceAt(ctx, "", req.SourceID)
	if err != nil {
		return SourceDocument{}, err
	}
	plan, err := s.planSourceDocument(ctx, source, revision, req)
	if err != nil {
		return SourceDocument{}, err
	}
	docOut := plan.doc
	if len(plan.upserts) == 0 {
		if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
			spec := *req.Receipt
			spec.SourceID = req.SourceID
			if req.BuildResponse != nil {
				spec.BuildResponse = func(rev, rid string) string {
					return req.BuildResponse(docOut, rev, rid)
				}
			}
			rec, replayed, cErr := s.CommitUnchangedWriteReceipt(ctx, spec, revision)
			if cErr != nil {
				return SourceDocument{}, cErr
			}
			req.Receipt.Committed = rec
			req.Receipt.Replayed = replayed
		}
		return docOut, nil
	}
	var onCommit func(context.Context, *sql.Tx, string) error
	if req.Receipt != nil && strings.TrimSpace(req.Receipt.OpID) != "" {
		onCommit = func(txCtx context.Context, tx *sql.Tx, newRev string) error {
			spec := *req.Receipt
			spec.SourceID = req.SourceID
			if req.BuildResponse != nil {
				spec.BuildResponse = func(rev, rid string) string {
					return req.BuildResponse(docOut, rev, rid)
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
			return nil
		}
	}
	_, err = s.Put(ctx, PutRequest{
		ExpectedRevision: &revision,
		Upsert:           plan.upserts,
		Delete:           plan.remove,
		pendingDocuments: plan.pending,
		OnTxCommit:       onCommit,
	})
	if err != nil {
		return SourceDocument{}, err
	}
	return docOut, nil
}

// NeedsPosition distinguishes an omitted position from a conflicting one.
// Supplying a position can fill a gap, but cannot move an existing message.
func (d SourceDocument) NeedsPosition(p *SessionPosition) (bool, error) {
	if p == nil {
		return false, nil
	}
	if d.Position == nil {
		return true, nil
	}
	if *d.Position != *p {
		return false, ErrSourceConflict
	}
	return false, nil
}

type sourceDocumentPlan struct {
	doc     SourceDocument
	upserts []Upsert
	remove  []string
	pending []string
}

// Both single and batch writes use the same revision-pinned decision.
func (s *Store) planSourceDocument(ctx context.Context, source sourceState, rev string, req PutSourceDocumentRequest) (sourceDocumentPlan, error) {
	old, _, err := s.SourceDocumentAt(ctx, rev, req.SourceID, req.ID)
	if err != nil && !errors.Is(err, ErrSourceNotFound) {
		return sourceDocumentPlan{}, err
	}
	doc := documentOf(old)
	if err == nil && old.Data["deleted"] != true {
		fill, err := doc.NeedsPosition(req.Position)
		if err != nil {
			return sourceDocumentPlan{}, err
		}
		same := sameSourceDocument(doc, req)
		if same && !fill {
			return sourceDocumentPlan{doc: doc}, nil
		}
		if req.IfVersion != "" && req.IfVersion != doc.Version {
			return sourceDocumentPlan{}, ErrSourceConflict
		}
		if same {
			return s.fillSessionPosition(ctx, rev, old, doc, req.Position)
		}
		if fill && doc.Content == req.Content {
			return sourceDocumentPlan{}, ErrSourceConflict
		}
		if !req.ForceReplace && (source.Spec.Writes != "replace" || req.IfVersion != doc.Version) {
			return sourceDocumentPlan{}, ErrSourceConflict
		}
	} else if req.IfVersion != "" {
		return sourceDocumentPlan{}, ErrSourceConflict
	}
	if req.SyntheticOrigin == "" {
		req.SyntheticOrigin = source.Spec.SyntheticOrigin
	}
	value, upserts := sourceDocumentRecords(req, old.Version+1)
	if old.CreatedAt != "" {
		value.CreatedAt = old.CreatedAt
	}
	upserts[0] = encodeRecord(value, "")
	plan := sourceDocumentPlan{doc: documentOf(value), upserts: upserts}
	for _, ref := range doc.Records {
		plan.remove = append(plan.remove, ref.ID)
	}
	return plan, nil
}

func sourceDocumentRecords(req PutSourceDocumentRequest, generation int) (recordValue, []Upsert) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	parentData := map[string]any{"sourceId": req.SourceID, "sourceDocumentId": req.ID, "source": req.Locator, "eventAt": req.EventAt, "format": "text-v1"}
	if req.Position != nil {
		parentData["position"] = req.Position
	}
	if req.Role != "" {
		parentData["role"] = req.Role
	}
	if len(req.Supersedes) > 0 {
		parentData["supersedes"] = toCanonicalData(req.Supersedes)
	}
	if req.SyntheticOrigin != "" {
		parentData["syntheticOrigin"] = req.SyntheticOrigin
	}
	parent := recordValue{ID: sourceIdentity("document", req.SourceID, req.ID), Kind: "memory-document", Scope: "global", State: "archived",
		Title: req.Title, Content: req.Content, Version: generation, CreatedAt: now, UpdatedAt: now, History: []any{},
		Data: parentData}
	insp := inspectRecordContent(req.Content, req.Role)
	refs, upserts := []Reference{}, []Upsert{{}}
	var digest string
	if req.Position != nil {
		digest = fmt.Sprintf("%x", sha256.Sum256([]byte(req.Content)))
	}
	for ordinal, span := range insp.spans {
		child := parent
		child.ID = fmt.Sprintf("%s-%d-%05d", parent.ID, generation, ordinal)
		child.Kind, child.State, child.Content = "memory-record", "active", req.Content[span.start:span.end]
		childData := map[string]any{"sourceId": req.SourceID, "sourceDocumentId": req.ID, "source": req.Locator,
			"eventAt": req.EventAt, "format": "text-v1", "documentID": parent.ID, "start": span.start, "end": span.end}
		if p := req.Position; p != nil {
			childData["position"] = p
			childData["messageSHA256"] = digest
			childData["part"], childData["parts"] = ordinal+1, len(insp.spans)
		}
		if span.role != "" {
			childData["role"] = span.role
		}
		if span.heading != "" {
			childData["heading"] = span.heading
		}
		if span.anchor != "" {
			childData["anchor"] = span.anchor
		}
		if len(req.Supersedes) > 0 {
			childData["supersedesDocs"] = req.Supersedes
		}
		if chunkWiki := scanBodyWikiLinks(child.Content, 32); len(chunkWiki) > 0 {
			childData["wikiRefs"] = chunkWiki
		}
		if req.SyntheticOrigin != "" {
			childData["syntheticOrigin"] = req.SyntheticOrigin
		}
		child.Data = childData
		searchText := buildChunkSearchText(req.Title, span.heading, insp.lexicalTerms, child.Content)
		upsert := encodeRecord(child, searchText)
		upserts = append(upserts, upsert)
		refs = append(refs, reference(child.ID, upsert.RecordJSON))
	}
	links := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		links = append(links, map[string]any{"id": ref.ID, "hash": ref.Hash})
	}
	parent.Data["records"] = links
	upserts[0] = encodeRecord(parent, "")
	return parent, upserts
}

func (s *Store) DeleteSourceDocument(ctx context.Context, source, id, version string) error {
	for range 3 {
		err := s.deleteSourceDocument(ctx, source, id, version)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return ErrSourceConflict
}

func (s *Store) deleteSourceDocument(ctx context.Context, source, id, version string) error {
	value, revision, err := s.SourceDocumentAt(ctx, "", source, id)
	if err != nil {
		return err
	}
	if value.Data["deleted"] == true {
		if version != "" && value.Data["deletedVersion"] == version {
			return nil
		}
		return ErrSourceConflict
	}
	if version == "" || version != documentOf(value).Version {
		return ErrSourceConflict
	}
	remove := []string{}
	for _, ref := range documentOf(value).Records {
		remove = append(remove, ref.ID)
	}
	value.Content = ""
	value.Data["deleted"], value.Data["deletedVersion"], value.Data["records"] = true, version, []Reference{}
	value.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	value.Version++
	_, err = s.Put(ctx, PutRequest{ExpectedRevision: &revision, Delete: remove, Upsert: []Upsert{encodeRecord(value, "")}})
	return err
}
