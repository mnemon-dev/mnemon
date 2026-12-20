package workspace

import (
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
)

type v1SourceSpecWire struct {
	ID            string                 `json:"id"`
	Name          string                 `json:"name,omitempty"`
	Writes        string                 `json:"writes,omitempty"`
	Consolidation string                 `json:"consolidation,omitempty"`
	Parents       []hzstore.SourceParent `json:"parents,omitempty"`
	Meta          map[string]any         `json:"meta,omitempty"`
}

func (w v1SourceSpecWire) toStoreSpec() hzstore.SourceSpec {
	return hzstore.SourceSpec{
		ID:            w.ID,
		Name:          w.Name,
		Writes:        w.Writes,
		Consolidation: w.Consolidation,
		Parents:       w.Parents,
		Meta:          w.Meta,
	}
}

type v1SourceResponse struct {
	ID            string                 `json:"id"`
	Name          string                 `json:"name"`
	Writes        string                 `json:"writes"`
	Consolidation string                 `json:"consolidation"`
	Parents       []hzstore.SourceParent `json:"parents,omitempty"`
	Meta          map[string]any         `json:"meta,omitempty"`
	Version       string                 `json:"version"`
	ReadyThrough  int64                  `json:"readyThrough"`
	Records       int                    `json:"records"`
	Chunks        int                    `json:"chunks"`
	Pending       int                    `json:"pending"`
	Failed        int                    `json:"failed"`
	Ready         int                    `json:"ready"`
	UpdatedAt     string                 `json:"updatedAt"`
}

func toV1Source(src hzstore.Source) v1SourceResponse {
	return v1SourceResponse{
		ID:            src.ID,
		Name:          src.Name,
		Writes:        src.Writes,
		Consolidation: src.Consolidation,
		Parents:       src.Parents,
		Meta:          src.Meta,
		Version:       src.Version,
		ReadyThrough:  src.ReadyThrough,
		Records:       src.Documents,
		Chunks:        src.Records,
		Pending:       src.Pending,
		Failed:        src.Failed,
		Ready:         src.Ready,
		UpdatedAt:     src.UpdatedAt,
	}
}

func toV1SourceList(list hzstore.SourceList) map[string]any {
	out := make([]v1SourceResponse, len(list.Sources))
	for i, s := range list.Sources {
		out[i] = toV1Source(s)
	}
	return map[string]any{
		"sources":  out,
		"revision": list.Revision,
	}
}

type v1PutRecordWire struct {
	SourceID   string   `json:"sourceId,omitempty"`
	ID         string   `json:"id"`
	Role       string   `json:"role,omitempty"`
	Title      string   `json:"title,omitempty"`
	Content    string   `json:"content"`
	Locator    string   `json:"locator,omitempty"`
	EventAt    string   `json:"eventAt,omitempty"`
	Supersedes []string `json:"supersedes,omitempty"`
	IfVersion  string   `json:"ifVersion,omitempty"`
}

func (w v1PutRecordWire) toStorePut(fallbackSourceID string) hzstore.PutSourceDocumentRequest {
	sid := w.SourceID
	if sid == "" {
		sid = fallbackSourceID
	}
	return hzstore.PutSourceDocumentRequest{
		SourceID:   sid,
		ID:         w.ID,
		Role:       w.Role,
		Title:      w.Title,
		Content:    w.Content,
		Locator:    w.Locator,
		EventAt:    w.EventAt,
		Supersedes: w.Supersedes,
		IfVersion:  w.IfVersion,
	}
}

type v1SourceRecordResponse struct {
	SourceID   string              `json:"sourceId"`
	ID         string              `json:"id"`
	Role       string              `json:"role,omitempty"`
	Title      string              `json:"title,omitempty"`
	Content    string              `json:"content,omitempty"`
	Locator    string              `json:"locator,omitempty"`
	EventAt    string              `json:"eventAt,omitempty"`
	Supersedes []string            `json:"supersedes,omitempty"`
	Version    string              `json:"version"`
	Generation int                 `json:"generation"`
	UpdatedAt  string              `json:"updatedAt"`
	Chunks     []hzstore.Reference `json:"chunks,omitempty"`
	ChunkCount int                 `json:"chunkCount"`
}

func toV1SourceRecord(doc hzstore.SourceDocument) v1SourceRecordResponse {
	return v1SourceRecordResponse{
		SourceID:   doc.SourceID,
		ID:         doc.ID,
		Role:       doc.Role,
		Title:      doc.Title,
		Content:    doc.Content,
		Locator:    doc.Locator,
		EventAt:    doc.EventAt,
		Supersedes: doc.Supersedes,
		Version:    doc.Version,
		Generation: doc.Generation,
		UpdatedAt:  doc.UpdatedAt,
		Chunks:     doc.Records,
		ChunkCount: doc.RecordCount,
	}
}

func toV1SourceRecords(docs []hzstore.SourceDocument) []v1SourceRecordResponse {
	out := make([]v1SourceRecordResponse, len(docs))
	for i, d := range docs {
		out[i] = toV1SourceRecord(d)
	}
	return out
}

func toV1RecordList(list hzstore.SourceDocumentList) map[string]any {
	resp := map[string]any{
		"records":  toV1SourceRecords(list.Documents),
		"revision": list.Revision,
	}
	if list.Next != "" {
		resp["next"] = list.Next
	}
	return resp
}

func toV1Manifest(m hzstore.SourceManifest) map[string]any {
	return map[string]any{
		"source":   toV1Source(m.Source),
		"revision": m.Revision,
		"records":  toV1SourceRecords(m.Documents),
	}
}

func toV1SyncResult(res hzstore.SyncSourceResult) map[string]any {
	return map[string]any{
		"source":   toV1Source(res.Source),
		"upserted": toV1SourceRecords(res.Upserted),
		"deleted":  res.Deleted,
	}
}

type v1SourceRequest struct {
	After string `json:"after,omitempty"`
	Limit int    `json:"limit,omitempty"`
	viewOwner
	Source             *v1SourceSpecWire            `json:"source,omitempty"`
	Record             *v1PutRecordWire             `json:"record,omitempty"`
	Upserts            []v1PutRecordWire            `json:"upserts,omitempty"`
	Deletes            []hzstore.SyncDocumentDelete `json:"deletes,omitempty"`
	SourceID           string                       `json:"sourceId,omitempty"`
	RecordID           string                       `json:"recordId,omitempty"`
	IfVersion          string                       `json:"ifVersion,omitempty"`
	ThroughRevision    string                       `json:"throughRevision,omitempty"`
	TargetSourceID     string                       `json:"targetSourceId,omitempty"`
	OriginSourceID     string                       `json:"originSourceId,omitempty"`
	ChunkIDs           []string                     `json:"chunkIds,omitempty"`
	RecordIDs          []string                     `json:"recordIds,omitempty"`
	AttachmentID       string                       `json:"attachmentId,omitempty"`
	Mandatory          *bool                        `json:"mandatory,omitempty"`
	SupersedesID       string                       `json:"supersedesId,omitempty"`
	RevokeAttachmentID string                       `json:"revokeAttachmentId,omitempty"`
	OpID               string                       `json:"opId,omitempty"`
	RequestDigest      string                       `json:"requestDigest,omitempty"`
}

func (r v1SourceRequest) toInternalRequest() sourceRequest {
	mergedChunkIDs := r.RecordIDs
	if len(r.ChunkIDs) > 0 {
		mergedChunkIDs = make([]string, 0, len(r.ChunkIDs)+len(r.RecordIDs))
		mergedChunkIDs = append(mergedChunkIDs, r.ChunkIDs...)
		mergedChunkIDs = append(mergedChunkIDs, r.RecordIDs...)
	}
	out := sourceRequest{
		After:              r.After,
		Limit:              r.Limit,
		viewOwner:          r.viewOwner,
		Deletes:            r.Deletes,
		SourceID:           r.SourceID,
		DocumentID:         r.RecordID,
		IfVersion:          r.IfVersion,
		ThroughRevision:    r.ThroughRevision,
		TargetSourceID:     r.TargetSourceID,
		OriginSourceID:     r.OriginSourceID,
		RecordIDs:          mergedChunkIDs,
		AttachmentID:       r.AttachmentID,
		Mandatory:          r.Mandatory,
		SupersedesID:       r.SupersedesID,
		RevokeAttachmentID: r.RevokeAttachmentID,
		OpID:               r.OpID,
		RequestDigest:      r.RequestDigest,
	}
	if r.Source != nil {
		spec := r.Source.toStoreSpec()
		out.Source = &spec
	}
	if r.Record != nil {
		put := r.Record.toStorePut(r.SourceID)
		out.Document = &put
		if out.SourceID == "" {
			out.SourceID = put.SourceID
		}
	}
	if len(r.Upserts) > 0 {
		out.Upserts = make([]hzstore.PutSourceDocumentRequest, len(r.Upserts))
		for i, u := range r.Upserts {
			out.Upserts[i] = u.toStorePut(r.SourceID)
		}
	}
	return out
}
