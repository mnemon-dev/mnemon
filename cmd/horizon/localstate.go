package horizon

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	opsJournalFileName  = "ops-journal.jsonl"
	syncAnchorsFileName = "sync-anchors.json"
)

// localJournalEntry records the non-secret pre-flight identity and digest of a
// mutating or paid client operation before sending the HTTP request.
type localJournalEntry struct {
	OpID          string `json:"opId"`
	ServerURL     string `json:"serverUrl"`
	UserID        string `json:"userId,omitempty"`
	Action        string `json:"action"`
	Target        string `json:"target,omitempty"`
	RequestDigest string `json:"requestDigest"`
	CreatedAt     string `json:"createdAt"`
}

// localSyncAnchor caches remote source manifest checkpoints on the CLI side.
// It can be rebuilt at any time from /v1/sources/manifest.
type localSyncAnchor struct {
	ServerURL     string            `json:"serverUrl"`
	UserID        string            `json:"userId,omitempty"`
	SourceID      string            `json:"sourceId"`
	SourceVersion string            `json:"sourceVersion,omitempty"`
	Revision      string            `json:"revision,omitempty"`
	Records       map[string]string `json:"records,omitempty"`
	UpdatedAt     string            `json:"updatedAt"`
}

func resolveStateDir(explicit string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		return filepath.Clean(s), nil
	}
	if env := strings.TrimSpace(os.Getenv("MNEMON_HORIZON_STATE_DIR")); env != "" {
		return filepath.Clean(env), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for horizon state: %w", err)
	}
	return filepath.Join(home, ".local", "state", "mnemon", "horizon"), nil
}

func newClientOpID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	if prefix == "" {
		prefix = "cli"
	}
	return "op_" + prefix + "_" + hex.EncodeToString(b[:])
}

func routeOperationMeta(route string, payload map[string]any) (action, target string, supportsOpID bool) {
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := payload[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	sliceTarget := func(keys ...string) string {
		for _, k := range keys {
			switch vv := payload[k].(type) {
			case []string:
				if len(vv) > 0 {
					return strings.Join(vv, ",")
				}
			case []any:
				var parts []string
				for _, x := range vv {
					if s, ok := x.(string); ok && s != "" {
						parts = append(parts, s)
					}
				}
				if len(parts) > 0 {
					return strings.Join(parts, ",")
				}
			}
		}
		return ""
	}

	switch route {
	case "/v1/write":
		t := str("sourceId")
		if t == "" {
			t = "lite-default"
		}
		return "write", t, true
	case "/v1/consolidate":
		return "consolidate", str("sourceId"), true
	case "/v1/search":
		t := sliceTarget("sourceIds")
		if t == "" {
			t = "lite-default"
		}
		return "search", t, true
	default:
		return "", "", false
	}
}

func computePayloadDigest(payload map[string]any) string {
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func appendJournalEntry(stateDir string, entry localJournalEntry) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	path := filepath.Join(stateDir, opsJournalFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func readJournalEntries(stateDir string) ([]localJournalEntry, error) {
	path := filepath.Join(stateDir, opsJournalFileName)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var entries []localJournalEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e localJournalEntry
		if json.Unmarshal([]byte(line), &e) == nil && e.OpID != "" {
			entries = append(entries, e)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func findLastJournalEntry(stateDir, serverURL, userID, action, target string) (localJournalEntry, bool, error) {
	entries, err := readJournalEntries(stateDir)
	if err != nil {
		return localJournalEntry{}, false, err
	}
	normURL := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if normURL != "" && strings.TrimRight(e.ServerURL, "/") != normURL {
			continue
		}
		if userID != "" && e.UserID != "" && e.UserID != userID {
			continue
		}
		if action != "" && e.Action != action {
			continue
		}
		if target != "" && e.Target != target {
			continue
		}
		return e, true, nil
	}
	return localJournalEntry{}, false, nil
}

func syncAnchorKey(serverURL, userID, sourceID string) string {
	return strings.TrimRight(strings.TrimSpace(serverURL), "/") + "\x00" + strings.TrimSpace(userID) + "\x00" + strings.TrimSpace(sourceID)
}

func loadSyncAnchors(stateDir string) (map[string]localSyncAnchor, error) {
	path := filepath.Join(stateDir, syncAnchorsFileName)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]localSyncAnchor{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out map[string]localSyncAnchor
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]localSyncAnchor{}
	}
	return out, nil
}

func saveSyncAnchors(stateDir string, anchors map[string]localSyncAnchor) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(anchors, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	path := filepath.Join(stateDir, syncAnchorsFileName)
	tmp, err := os.CreateTemp(stateDir, syncAnchorsFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func updateSyncAnchorFromManifestJSON(stateDir, serverURL, userID string, manifestBody []byte) (localSyncAnchor, error) {
	var parsed struct {
		Revision string `json:"revision"`
		Source   struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		} `json:"source"`
		Records []struct {
			ID      string `json:"id"`
			Version string `json:"version"`
		} `json:"records"`
	}
	if err := json.Unmarshal(manifestBody, &parsed); err != nil {
		return localSyncAnchor{}, err
	}
	if parsed.Source.ID == "" {
		return localSyncAnchor{}, errors.New("manifest missing source.id")
	}
	recs := make(map[string]string, len(parsed.Records))
	for _, r := range parsed.Records {
		recs[r.ID] = r.Version
	}
	anchor := localSyncAnchor{
		ServerURL:     strings.TrimRight(strings.TrimSpace(serverURL), "/"),
		UserID:        strings.TrimSpace(userID),
		SourceID:      parsed.Source.ID,
		SourceVersion: parsed.Source.Version,
		Revision:      parsed.Revision,
		Records:       recs,
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339Nano),
	}
	anchors, err := loadSyncAnchors(stateDir)
	if err != nil {
		return localSyncAnchor{}, err
	}
	anchors[syncAnchorKey(serverURL, userID, parsed.Source.ID)] = anchor
	if err := saveSyncAnchors(stateDir, anchors); err != nil {
		return localSyncAnchor{}, err
	}
	return anchor, nil
}
