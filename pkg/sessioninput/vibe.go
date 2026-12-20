package sessioninput

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
)

var vibeJournalName = regexp.MustCompile(`^journal/[0-9]{16}\.jsonl$`)

func sha256Text(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// CURRENT pins a generation, whose manifest pins the public projection. Only
// that generation and its chained journal can describe the active dialogue.
func (s *scan) vibeUnified() error {
	base := filepath.Dir(s.path)
	read := func(rel string) ([]byte, error) {
		p := filepath.Join(base, filepath.FromSlash(rel))
		canonical, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, err
		}
		if canonical != p {
			return nil, fmt.Errorf("symlink in Vibe generation")
		}
		f, err := os.Open(canonical)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return bounded(f, maxSnapshotBytes)
	}
	current, err := jsonFile(s.path)
	if err != nil {
		return err
	}
	gen := str(current, "generation")
	sid := filepath.Base(base)
	if !safeBase(gen) || str(current, "store_format") != "mistral.vibe.unified-session-store/v1" || str(current, "session_id") != "" && str(current, "session_id") != sid {
		return fmt.Errorf("invalid Vibe CURRENT")
	}
	prefix := "generations/" + gen + "/"
	raw, err := read(prefix + "manifest.json")
	if err != nil {
		return err
	}
	if sha256Text(bytes.TrimSuffix(raw, []byte{'\n'})) != str(current, "manifest_sha256") {
		return fmt.Errorf("Vibe manifest digest mismatch")
	}
	manifest, err := decode(raw)
	if err != nil {
		return err
	}
	if ver := str(manifest, "manifest_version"); ver != "" && ver != "1" {
		return fmt.Errorf("unsupported Vibe manifest version %s", ver)
	}
	if id := str(manifest, "session_id"); id != "" && id != sid {
		return fmt.Errorf("Vibe generation session mismatch")
	}
	raw, err = read(prefix + "projection-state.json")
	if err != nil {
		return err
	}
	projected, err := decode(raw)
	if err != nil {
		return err
	}
	if ver := str(projected, "projection_state_version"); ver != "" && ver != "1" {
		return fmt.Errorf("unsupported Vibe projection version %s", ver)
	}
	if parent := str(projected, "snapshot.session.parentSessionId"); parent != "" {
		s.stream(sid).link(parent, "subagent")
	}
	runtime, err := readSibling(s.path, filepath.Join(prefix, "runtime-state.json"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if str(runtime, "identity.parent_session_id") != "" || str(runtime, "identity.kind") == "subagent" {
		return nil
	}
	t := s.stream(sid)
	entries := list(field(projected, "snapshot.history.entries"))
	if chunks := list(field(manifest, "projection_state.chunks")); chunks != nil {
		entries = nil
		for _, chunk := range chunks {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			hash := stringValue(chunk)
			if len(hash) != 64 {
				return fmt.Errorf("invalid Vibe chunk name")
			}
			if _, err := hex.DecodeString(hash); err != nil {
				return fmt.Errorf("invalid Vibe chunk name")
			}
			raw, err := read("chunks/" + hash + ".json")
			if err != nil {
				return err
			}
			if sha256Text(bytes.TrimSuffix(raw, []byte{'\n'})) != hash {
				return fmt.Errorf("Vibe chunk digest mismatch")
			}
			x, err := decode(raw)
			if err != nil {
				return err
			}
			if list(x) == nil {
				return fmt.Errorf("invalid Vibe chunk")
			}
			entries = append(entries, list(x)...)
		}
	}
	journal := str(manifest, "recovery_journal_segment.path")
	if journal != "" {
		if !vibeJournalName.MatchString(journal) {
			return fmt.Errorf("invalid Vibe journal path")
		}
		raw, err := read(journal)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		seq, err := strconv.Atoi(str(manifest, "recovery_journal_segment.first_sequence"))
		if err != nil {
			return fmt.Errorf("invalid Vibe journal start")
		}
		previous := ""
		for len(raw) > 0 {
			if err := s.ctx.Err(); err != nil {
				return err
			}
			line, tail, complete := bytes.Cut(raw, []byte{'\n'})
			if !complete {
				s.diagnostics = append(s.diagnostics, Diagnostic{filepath.Join(base, journal), seq, "incomplete Vibe journal record"})
				break
			}
			entry, err := decode(line)
			if err != nil {
				return err
			}
			hash := str(entry, "record_sha256")
			own := []byte(`,"record_sha256":"` + hash + `"`)
			if len(hash) != 64 || bytes.Count(line, own) != 1 || sha256Text(bytes.Replace(line, own, nil, 1)) != hash || str(entry, "previous_record_sha256") != previous || str(entry, "sequence") != strconv.Itoa(seq) || str(entry, "recovery_journal_record_version") != "1" {
				return fmt.Errorf("invalid Vibe journal chain at %d", seq)
			}
			entries, err = applyVibeEntry(t, entries, entry)
			if err != nil {
				return err
			}
			previous = hash
			seq++
			raw = tail
		}
	}
	for _, e := range entries {
		if str(e, "type") != "message" {
			continue
		}
		content := field(e, "content")
		if str(e, "role") == "user" {
			display := field(e, "userDisplayContent")
			if display == nil {
				for _, p := range list(content) {
					if m := object(field(p, "_meta"))["vibe.userDisplayContent"]; m != nil {
						display = m
						break
					}
				}
			}
			if v := list(field(display, "content")); v != nil {
				content = v
			}
		}
		emit(t, object(e), object(e), str(e, "role"), str(e, "id"), content)
	}
	// A concurrent compaction can switch CURRENT while its immutable siblings
	// are being read. An import can be retried against the new generation.
	atEnd, err := jsonFile(s.path)
	if err != nil {
		return err
	}
	if str(atEnd, "manifest_sha256") != str(current, "manifest_sha256") {
		return fmt.Errorf("Vibe CURRENT changed during import")
	}
	return nil
}

func applyVibeEntry(t *transcript, entries []any, record any) ([]any, error) {
	retire := func(e any) {
		if str(e, "type") == "message" {
			t.retract(message{id: str(e, "id"), role: roleOf(str(e, "role"))})
		}
	}
	replaceAll := func(next []any) {
		for _, old := range entries {
			retire(old)
		}
		entries = next
	}
	switch str(record, "type") {
	case "projection_advanced":
		replaceAll(list(field(record, "payload.snapshot.history.entries")))
	case "projection_delta", "session_relocated":
		for _, op := range list(field(record, "payload.delta")) {
			switch str(op, "op") {
			case "append_entry":
				entries = append(entries, field(op, "entry"))
			case "remove_entry", "replace_entry":
				id := str(op, "id")
				i := slices.IndexFunc(entries, func(e any) bool { return str(e, "id") == id })
				if i < 0 {
					return nil, fmt.Errorf("missing Vibe projection entry %s", id)
				}
				retire(entries[i])
				if str(op, "op") == "remove_entry" {
					entries = slices.Delete(entries, i, i+1)
				} else {
					entries[i] = field(op, "entry")
				}
			case "set_history_entries":
				replaceAll(list(field(op, "entries")))
			case "set_envelope":
			default:
				return nil, fmt.Errorf("unsupported Vibe delta operation %q", str(op, "op"))
			}
		}
	}
	return entries, nil
}
