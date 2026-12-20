package store

import (
	"context"
	"encoding/json"
	"path"
	"slices"
	"strconv"
	"strings"
)

func (s *Store) derived(ctx context.Context, rev int64, hash string, all []record, req QueryRequest) (*derivedIndex, error) {
	key := searchKey(hash, req)
	c := s.cache
	if c == nil {
		return s.buildDerived(ctx, rev, all, req)
	}
	for {
		c.mu.Lock()
		if index := c.derived[key]; index != nil {
			c.mu.Unlock()
			return index, nil
		}
		if pending := c.derivedLoading; pending != nil {
			c.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		pending := make(chan struct{})
		c.derivedLoading = pending
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.derivedLoading = nil
			close(pending)
			c.mu.Unlock()
		}()
		break
	}
	index, err := s.buildDerived(ctx, rev, all, req)
	if err != nil || len(index.docs) > 200000 {
		return index, err
	}
	req.derived = index.generation
	key = searchKey(hash, req)
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.derived[key]; existing != nil {
		return existing, nil
	}
	if c.derived == nil {
		c.derived = map[string]*derivedIndex{}
	}
	for len(c.derivedOrder) >= 4 || c.derivedDocs+len(index.docs) > 200000 {
		old := c.derivedOrder[0]
		c.derivedOrder = c.derivedOrder[1:]
		c.derivedDocs -= len(c.derived[old].docs)
		delete(c.derived, old)
	}
	c.derived[key] = index
	c.derivedOrder = append(c.derivedOrder, key)
	c.derivedDocs += len(index.docs)
	return index, nil
}

func (s *Store) buildDerived(ctx context.Context, rev int64, all []record, req QueryRequest) (*derivedIndex, error) {
	input := req
	input.Input = copyInput(req.Input)
	if req.Index.Temporal {
		delete(input.Input, "since")
		delete(input.Input, "until")
	}
	docs := candidates(all, input, "", true)
	index := &derivedIndex{
		docs:         make([]record, 0, len(docs)),
		meta:         make(map[string]indexDocument, len(docs)),
		entities:     make(map[string][]string, min(4096, len(docs)*2+8)),
		known:        make(map[string]bool, min(4096, len(docs)*2+8)),
		words:        make(map[string][]string, min(8192, len(docs)*8+8)),
		links:        make(map[string][]Link, len(docs)),
		replacements: map[string][]Link{},
	}
	if req.Index.Traversal {
		index.named = make(map[string][]string, len(docs))
	}
	metadata, generation, err := s.indexMetadata(ctx, rev, docs, req.derived)
	if err != nil {
		return nil, err
	}
	index.generation = generation
	since, until, err := timeBounds(input.Input)
	if req.Index.Temporal {
		since, until, err = timeBounds(req.Input)
	}
	if err != nil && req.Index.Temporal {
		return nil, err
	}
	needEntities := req.Index.Entities || req.Index.Traversal
	needWords := req.Index.Lexical || req.Index.Traversal
	var tokSet map[string]bool
	if needWords {
		tokSet = make(map[string]bool, 64)
	}
	for i, r := range docs {
		if i%512 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		meta := metadata[r.ID]
		at := indexTime(r, meta)
		if req.Index.Temporal && (!since.IsZero() && at.Before(since) || !until.IsZero() && at.After(until)) {
			continue
		}
		index.docs = append(index.docs, r)
		index.meta[r.ID] = indexDocument{meta: meta, at: at}
		if needEntities {
			var entities []string
			if len(meta.Entities) == 0 && len(meta.Aliases) == 0 {
				entities = ExtractEntities(r.SearchText)
			} else {
				entities = ResolveEntities(r.SearchText, MergeEntities(meta.Entities, meta.Aliases), EntityModeMerge)
			}
			if len(meta.derivedEntities) > 0 || len(meta.derivedAliases) > 0 {
				entities = MergeEntities(entities, append(slices.Clone(meta.derivedEntities), meta.derivedAliases...))
			}
			for _, entity := range entities[:min(64, len(entities))] {
				if len(entity) <= 200 {
					index.entities[entity] = append(index.entities[entity], r.ID)
					index.known[entity] = true
					if req.Index.Traversal {
						index.named[r.ID] = append(index.named[r.ID], entity)
					}
				}
			}
		}
		if needWords {
			clear(tokSet)
			AddTokens(tokSet, r.SearchText)
			for word := range tokSet {
				index.words[word] = append(index.words[word], r.ID)
			}
		}
	}
	if req.Index.Relations || req.Index.Supersedes || req.Index.Traversal {
		index.buildLinks()
	}
	if req.Index.Recency {
		index.recent = index.newest(recallAnchors)
	}
	return index, nil
}

func decodeIndexMetadataFromRecordJSON(raw string) (indexMetadata, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &top) != nil {
		return indexMetadata{}, false
	}
	var meta indexMetadata
	if v, ok := top["version"]; ok {
		trimmed := trimRawJSONSpace(v)
		if len(trimmed) > 0 && string(trimmed) != "null" {
			if n, err := strconv.ParseInt(string(trimmed), 10, 64); err == nil {
				meta.Version = n
			} else if json.Unmarshal(trimmed, &meta.Version) != nil {
				return indexMetadata{}, false
			}
		}
	}
	if v, ok := top["title"]; ok {
		if unmarshalFastJSONString(v, &meta.Title) != nil {
			return indexMetadata{}, false
		}
	}
	if dRaw, ok := top["data"]; ok {
		trimmed := trimRawJSONSpace(dRaw)
		if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
			var df map[string]json.RawMessage
			if json.Unmarshal(trimmed, &df) != nil {
				return indexMetadata{}, false
			}
			if v, ok := df["sourceId"]; ok {
				if unmarshalFastJSONString(v, &meta.SourceID) != nil {
					return indexMetadata{}, false
				}
			}
			if v, ok := df["sourceDocumentId"]; ok {
				if unmarshalFastJSONString(v, &meta.SourceDocumentID) != nil {
					return indexMetadata{}, false
				}
			}
			if v, ok := df["eventAt"]; ok {
				if unmarshalFastJSONString(v, &meta.EventAt) != nil {
					return indexMetadata{}, false
				}
			}
			if v, ok := df["entities"]; ok {
				tv := trimRawJSONSpace(v)
				if len(tv) > 0 && string(tv) != "null" && string(tv) != "[]" {
					if json.Unmarshal(tv, &meta.Entities) != nil {
						return indexMetadata{}, false
					}
				}
			}
			if v, ok := df["aliases"]; ok {
				tv := trimRawJSONSpace(v)
				if len(tv) > 0 && string(tv) != "null" && string(tv) != "[]" {
					if json.Unmarshal(tv, &meta.Aliases) != nil {
						return indexMetadata{}, false
					}
				}
			}
			if v, ok := df["links"]; ok {
				tv := trimRawJSONSpace(v)
				if len(tv) > 0 && string(tv) != "null" && string(tv) != "[]" {
					if json.Unmarshal(tv, &meta.Links) != nil {
						return indexMetadata{}, false
					}
				}
			}
			if v, ok := df["supersedesDocs"]; ok {
				tv := trimRawJSONSpace(v)
				if len(tv) > 0 && string(tv) != "null" && string(tv) != "[]" {
					if json.Unmarshal(tv, &meta.SupersedesDocs) != nil {
						return indexMetadata{}, false
					}
				}
			}
			if v, ok := df["wikiRefs"]; ok {
				tv := trimRawJSONSpace(v)
				if len(tv) > 0 && string(tv) != "null" && string(tv) != "[]" {
					if json.Unmarshal(tv, &meta.WikiRefs) != nil {
						return indexMetadata{}, false
					}
				}
			}
			if v, ok := df["mnemonSupersedes"]; ok {
				tv := trimRawJSONSpace(v)
				if len(tv) > 0 && string(tv) != "null" {
					if json.Unmarshal(tv, &meta.Supersedes) != nil {
						return indexMetadata{}, false
					}
				}
			}
		}
	}
	return meta, true
}

func (s *Store) indexMetadata(ctx context.Context, rev int64, docs []record, generation string) (map[string]indexMetadata, string, error) {
	wanted := make(map[string]bool, len(docs))
	wantArchived := false
	for _, r := range docs {
		wanted[r.ID] = true
		if r.State != "active" {
			wantArchived = true
		}
	}
	out := make(map[string]indexMetadata, len(docs))
	if len(docs) > 0 {
		q := `SELECT id, record_json FROM record_versions WHERE rev_from<=? AND (rev_to IS NULL OR rev_to>?)`
		if !wantArchived {
			q += ` AND state='active'`
		}
		q += ` ORDER BY seq`
		rows, err := s.readDB().QueryContext(ctx, q, rev, rev)
		if err != nil {
			return nil, "", err
		}
		type docChunkRef struct {
			id      string
			version int64
		}
		type docKey struct{ sourceID, docID string }
		chunksByDoc := map[docKey][]docChunkRef{}
		titleByDoc := map[docKey]string{}
		hasDocLinks := false
		for rows.Next() {
			var id, raw string
			if err = rows.Scan(&id, &raw); err != nil {
				rows.Close()
				return nil, "", err
			}
			if wanted[id] {
				if meta, ok := decodeIndexMetadataFromRecordJSON(raw); ok {
					out[id] = meta
					if len(meta.SupersedesDocs) > 0 || len(meta.WikiRefs) > 0 {
						hasDocLinks = true
					}
					if meta.SourceID != "" && meta.SourceDocumentID != "" {
						dk := docKey{sourceID: meta.SourceID, docID: meta.SourceDocumentID}
						chunksByDoc[dk] = append(chunksByDoc[dk], docChunkRef{id: id, version: meta.Version})
						if meta.Title != "" && titleByDoc[dk] == "" {
							titleByDoc[dk] = meta.Title
						}
					}
				}
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, "", err
		}

		if hasDocLinks {
			type sourceLookup struct {
				lowerID     map[string]string
				noExtID     map[string]string
				baseCounts  map[string]int
				baseTarget  map[string]string
				titleCounts map[string]int
				titleTarget map[string]string
			}
			lookups := map[string]*sourceLookup{}
			getLookup := func(srcID string) *sourceLookup {
				lk := lookups[srcID]
				if lk == nil {
					lk = &sourceLookup{
						lowerID:     map[string]string{},
						noExtID:     map[string]string{},
						baseCounts:  map[string]int{},
						baseTarget:  map[string]string{},
						titleCounts: map[string]int{},
						titleTarget: map[string]string{},
					}
					lookups[srcID] = lk
				}
				return lk
			}
			for dk := range chunksByDoc {
				lk := getLookup(dk.sourceID)
				lower := strings.ToLower(dk.docID)
				lk.lowerID[lower] = dk.docID
				noExt := strings.TrimSuffix(lower, path.Ext(lower))
				lk.noExtID[noExt] = dk.docID
				baseNoExt := strings.TrimSuffix(path.Base(lower), path.Ext(lower))
				if baseNoExt != "" {
					lk.baseCounts[baseNoExt]++
					lk.baseTarget[baseNoExt] = dk.docID
				}
				if t := strings.ToLower(strings.TrimSpace(titleByDoc[dk])); t != "" {
					lk.titleCounts[t]++
					lk.titleTarget[t] = dk.docID
				}
			}

			resolveDocTargets := func(srcID, fromDocID, rawRef string) []docChunkRef {
				clean := strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(rawRef, "\\", "/")), "./")
				if clean == "" {
					return nil
				}
				if strings.Contains(clean, "../") || strings.HasPrefix(clean, "/") {
					fromDir := path.Dir(fromDocID)
					if fromDir == "." {
						fromDir = ""
					}
					joined := path.Clean(path.Join(fromDir, strings.TrimPrefix(clean, "/")))
					if !strings.HasPrefix(joined, "..") {
						clean = joined
					}
				}
				if exact := chunksByDoc[docKey{sourceID: srcID, docID: clean}]; len(exact) > 0 && clean != fromDocID {
					return exact
				}
				if lk := lookups[srcID]; lk != nil {
					lower := strings.ToLower(clean)
					lowerNoExt := strings.TrimSuffix(lower, path.Ext(lower))
					for _, cand := range []string{
						lk.lowerID[lower],
						lk.noExtID[lowerNoExt],
					} {
						if cand != "" && cand != fromDocID {
							return chunksByDoc[docKey{sourceID: srcID, docID: cand}]
						}
					}
					if lk.baseCounts[lowerNoExt] == 1 {
						if cand := lk.baseTarget[lowerNoExt]; cand != "" && cand != fromDocID {
							return chunksByDoc[docKey{sourceID: srcID, docID: cand}]
						}
					}
					if lk.titleCounts[lower] == 1 {
						if cand := lk.titleTarget[lower]; cand != "" && cand != fromDocID {
							return chunksByDoc[docKey{sourceID: srcID, docID: cand}]
						}
					}
				}
				return nil
			}

			for id, meta := range out {
				if len(meta.SupersedesDocs) == 0 && len(meta.WikiRefs) == 0 {
					continue
				}
				for _, supRef := range meta.SupersedesDocs {
					targets := resolveDocTargets(meta.SourceID, meta.SourceDocumentID, supRef)
					if len(targets) == 0 {
						if rawTarget, ok := out[supRef]; ok && supRef != id {
							targets = []docChunkRef{{id: supRef, version: rawTarget.Version}}
						}
					}
					for _, tc := range targets {
						meta.Links = append(meta.Links, Link{
							ID:            tc.id,
							Version:       tc.version,
							Type:          "supersedes",
							Weight:        1.0,
							authoritative: true,
						})
					}
				}
				for _, wikiRef := range meta.WikiRefs {
					targets := resolveDocTargets(meta.SourceID, meta.SourceDocumentID, wikiRef)
					if len(targets) > 0 {
						tc := targets[0]
						meta.Links = append(meta.Links, Link{
							ID:      tc.id,
							Version: tc.version,
							Type:    "entity",
							Weight:  1.0,
						})
					}
				}
				out[id] = meta
			}
		}
	}
	if generation == "" {
		return out, "", nil
	}
	generation, overlay, err := s.derivedRows(ctx, wanted)
	if err != nil {
		return nil, "", err
	}
	for id, list := range overlay {
		meta, ok := out[id]
		if !ok {
			continue
		}
		for _, row := range list {
			if row.Version >= 1 && row.Version == meta.Version {
				meta.merge(row)
			}
		}
		out[id] = meta
	}
	return out, generation, nil
}

func (index *derivedIndex) buildLinks() {
	docs := make(map[string]record, len(index.docs))
	for _, r := range index.docs {
		docs[r.ID] = r
	}
	var linkStack [51]Link
	for _, source := range index.docs {
		meta := index.meta[source.ID].meta
		if len(meta.Links) == 0 && meta.Supersedes == nil {
			continue
		}
		var links []Link
		if meta.Supersedes != nil {
			need := 1 + min(50, len(meta.Links))
			links = linkStack[:0]
			links = append(links, Link{ID: meta.Supersedes.ID, Version: meta.Supersedes.Version, Type: "supersedes", Weight: 1, authoritative: true})
			links = append(links, meta.Links[:need-1]...)
		} else {
			links = meta.Links[:min(50, len(meta.Links))]
		}
		for _, link := range links {
			target, ok := docs[link.ID]
			if !ok || link.ID == source.ID || link.Version < 1 || link.Version != index.meta[link.ID].meta.Version || link.Weight <= 0 || link.Weight > 1 {
				continue
			}
			if source.Scope != target.Scope || !same(source.WorkspaceID, target.WorkspaceID) || !same(source.SessionID, target.SessionID) {
				continue
			}
			if validLinkType(link.Type) {
				index.links[source.ID] = append(index.links[source.ID], link)
				reverse := Link{ID: source.ID, Version: index.meta[source.ID].meta.Version, Type: link.Type, Weight: link.Weight}
				if link.Type == "supersedes" {
					index.replacements[link.ID] = append(index.replacements[link.ID], reverse)
				}
				if link.Type == "entity" || link.Type == "semantic" {
					index.links[link.ID] = append(index.links[link.ID], reverse)
				}
			}
		}
	}
}

func validLinkType(kind string) bool {
	switch kind {
	case "entity", "semantic", "temporal", "causal", "supersedes":
		return true
	default:
		return false
	}
}
