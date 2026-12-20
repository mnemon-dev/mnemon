package workspace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	hzretrieve "github.com/mnemon-dev/mnemon/internal/horizon/retrieve"
	hzstore "github.com/mnemon-dev/mnemon/internal/horizon/store"
	hzview "github.com/mnemon-dev/mnemon/internal/horizon/view"
)

// SearchItem is one piece of stored evidence in delivered order.
type SearchItem = hzview.ViewSearchItem

type errorResponse struct {
	Error string `json:"error"`
}

// FormatQuestion formats query + optional multiple-choice options identically to AML /search.
func FormatQuestion(query string, options []string) string {
	if len(options) == 0 {
		return query
	}
	return query + "\nOptions: " + strings.Join(options, " | ")
}

// ScalarText is a JSON string's value or a JSON number's decimal text; "" for anything else.
func ScalarText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	switch c := raw[0]; {
	case c == '"':
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text
		}
	case c == '-' || c >= '0' && c <= '9':
		return string(raw)
	}
	return ""
}

func scalarText(raw json.RawMessage) string { return ScalarText(raw) }

// SearchItems lists the View items: layer blocks first, then records in the View's order, at most topK.
func SearchItems(v hzretrieve.View, topK int, compact bool) []SearchItem {
	items := []SearchItem{}
	blocks := v.Index
	if compact {
		blocks = blocks[:min(len(blocks), max(0, topK-len(v.Records)))]
	}
	for _, block := range blocks {
		if len(items) == topK {
			return items
		}
		items = append(items, SearchItem{ID: BlockID(block), Content: block.Text})
	}
	records := v.Records
	if room := topK - len(items); len(records) > room && v.RankOrder != nil {
		kept := map[string]bool{}
		for _, id := range v.RankOrder[:room] {
			kept[id] = true
		}
		records = slices.DeleteFunc(slices.Clone(records), func(record hzstore.Evidence) bool { return !kept[record.ID] })
	}
	for _, record := range records {
		if len(items) == topK {
			break
		}
		items = append(items, SearchItem{ID: record.ID, Content: record.Text, Score: record.Score, CreatedAt: record.Date})
	}
	return items
}

func searchItems(v hzretrieve.View, topK int, compact bool) []SearchItem {
	return SearchItems(v, topK, compact)
}

// LimitSearchEvidence enforces the final character limit on compact Views.
func LimitSearchEvidence(items []SearchItem, config *hzretrieve.ViewConfig) []SearchItem {
	out, _ := LimitSearchEvidenceForMaxChars(items, config, 0)
	return out
}

// LimitSearchEvidenceForMaxChars enforces a per-View Unicode rune limit when
// overrideMaxChars > 0, or falls back to LimitSearchEvidence behavior otherwise.
// If overrideMaxChars > 0 and no single item fits completely within the limit,
// the highest-priority non-index item (or first item) is retained and cut=true
// so root /v1/views/read can deliver a capacity-bounded truncated prefix + cursor.
func LimitSearchEvidenceForMaxChars(items []SearchItem, config *hzretrieve.ViewConfig, overrideMaxChars int) ([]SearchItem, bool) {
	if len(items) == 0 {
		return items, false
	}
	if overrideMaxChars <= 0 {
		if config == nil || !config.Compact {
			return items, false
		}
		limit, used := config.CharacterLimit(), 0
		kept := make([]bool, len(items))
		cut := false
		for _, index := range []bool{false, true} {
			for i, item := range items {
				if strings.HasPrefix(item.ID, "index:") != index {
					continue
				}
				units := hzretrieve.EvidenceTextUnits(item.Content, used > 0)
				if used+units <= limit {
					kept[i], used = true, used+units
				} else {
					cut = true
				}
			}
		}
		out := items[:0]
		for i, item := range items {
			if kept[i] {
				out = append(out, item)
			}
		}
		return out, cut
	}
	limit, used := overrideMaxChars, 0
	kept := make([]bool, len(items))
	keptCount := 0
	cut := false
	for _, index := range []bool{false, true} {
		for i, item := range items {
			if strings.HasPrefix(item.ID, "index:") != index {
				continue
			}
			units := utf8.RuneCountInString(item.Content)
			if used > 0 {
				units += 2
			}
			if used+units <= limit {
				kept[i], used = true, used+units
				keptCount++
			} else {
				cut = true
			}
		}
	}
	if keptCount == 0 {
		chosen := 0
		for i, item := range items {
			if !strings.HasPrefix(item.ID, "index:") {
				chosen = i
				break
			}
		}
		kept[chosen] = true
		cut = true
	}
	out := make([]SearchItem, 0, len(items))
	for i, item := range items {
		if kept[i] {
			out = append(out, item)
		}
	}
	if len(out) == 1 && utf8.RuneCountInString(out[0].Content) > limit {
		cut = true
	}
	return out, cut
}

func limitSearchEvidence(items []SearchItem, config *hzretrieve.ViewConfig) []SearchItem {
	return LimitSearchEvidence(items, config)
}

// BlockID stably identifies a consolidation block by kind and content digest.
func BlockID(block hzstore.IndexItem) string {
	sum := sha256.Sum256([]byte(block.Text))
	return "index:" + block.ID + ":" + hex.EncodeToString(sum[:8])
}

func blockID(block hzstore.IndexItem) string { return BlockID(block) }

// ReadMemoryConfig reads and validates a 1 MiB strict JSON Horizon/memory configuration file.
func ReadMemoryConfig(path string) (hzretrieve.Config, error) {
	config := hzretrieve.Config{}
	if !filepath.IsAbs(path) {
		return config, errors.New("memory configuration requires an absolute file path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return config, err
	}
	if info.Size() > 1<<20 {
		return config, errors.New("memory configuration exceeds 1 MiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return config, err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&config); err != nil {
		return config, err
	}
	var trailing any
	if d.Decode(&trailing) != io.EOF {
		return config, errors.New("memory configuration must contain one JSON value")
	}
	return config, nil
}
