package store

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const conversationFormat = "conversation-v1"

// conversationOriginal is the accepted conversation, before its lossy reading
// projection. Scope, source and identity already belong to the parent record.
type conversationOriginal struct {
	SessionID     string            `json:"sessionId"`
	Messages      []archivedMessage `json:"messages"`
	RequestDigest string            `json:"requestDigest,omitempty"`
}

type archivedMessage struct {
	Role    string  `json:"role"`
	Content string  `json:"content"`
	At      *string `json:"at,omitempty"`
}

// ConversationArchive encodes the original accepted messages once. Packing is
// a reading projection; it must not be used as an idempotency identity.
func ConversationArchive(req ConversationRequest) (string, error) {
	if err := validateConversation(req); err != nil {
		return "", err
	}
	original := conversationOriginal{SessionID: req.SessionID, RequestDigest: req.RequestDigest, Messages: make([]archivedMessage, len(req.Messages))}
	for i, m := range req.Messages {
		original.Messages[i] = archivedMessage{Role: m.Role, Content: m.Content}
		if m.At != nil {
			stamp := m.At.UTC().Format(time.RFC3339Nano)
			original.Messages[i].At = &stamp
		}
	}
	return stringifyJSON(original)
}

// DecodeConversationArchive restores accepted message text and instants. The
// parent record supplies its identity, scope and source separately.
func DecodeConversationArchive(content string) (ConversationRequest, error) {
	var original conversationOriginal
	if err := json.Unmarshal([]byte(content), &original); err != nil {
		return ConversationRequest{}, err
	}
	req := ConversationRequest{SessionID: original.SessionID, RequestDigest: original.RequestDigest, Messages: make([]ConversationMessage, len(original.Messages))}
	for i, m := range original.Messages {
		req.Messages[i] = ConversationMessage{Role: m.Role, Content: m.Content}
		if m.At != nil {
			at, err := archiveTime(*m.At)
			if err != nil {
				return ConversationRequest{}, err
			}
			req.Messages[i].At = &at
		}
	}
	return req, validateConversation(req)
}

// AML accepts millisecond timestamps outside JSON time.Time's year range.
// Retain those instants too, without changing its lenient Add contract.
func archiveTime(stamp string) (time.Time, error) {
	if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
		return at, nil
	}
	date, clock, ok := strings.Cut(stamp, "T")
	if !ok || len(date) < 10 {
		return time.Time{}, fmt.Errorf("invalid archived timestamp")
	}
	year, err := strconv.Atoi(date[:len(date)-6])
	if err != nil {
		return time.Time{}, err
	}
	template, err := time.Parse(time.RFC3339Nano, "2000"+date[len(date)-6:]+"T"+clock)
	if err != nil {
		return time.Time{}, err
	}
	at := time.Date(year, template.Month(), template.Day(), template.Hour(), template.Minute(), template.Second(), template.Nanosecond(), template.Location())
	if at.Format(time.RFC3339Nano) != stamp {
		return time.Time{}, fmt.Errorf("invalid archived timestamp")
	}
	return at, nil
}

// documentProjection recovers the bytes a document's chunk offsets refer to.
// conversation-v1 pins the current PackConversation format; a future packing
// change needs a new format rather than changing existing proofs in place.
// Older conversation documents and ordinary text already hold these bytes.
func documentProjection(parent recordValue) (string, error) {
	format, _ := parent.Data["conversationFormat"].(string)
	if format == "" {
		return parent.Content, nil
	}
	if format != conversationFormat {
		return "", fmt.Errorf("unsupported conversation format %q", format)
	}
	original, err := DecodeConversationArchive(parent.Content)
	if err != nil {
		return "", fmt.Errorf("invalid original conversation: %w", err)
	}
	projection, _, err := PackConversation(original)
	return projection, err
}
