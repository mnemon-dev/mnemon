package sessioninput

import (
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// Antigravity stores StepMetadata.created_at as a protobuf Timestamp in
// steps.metadata and in step_payload field 5. Later fields are completion
// times. Never search the transcript body or substitute a file timestamp.
func antigravityCreatedAt(metadata, payload []byte) string {
	embedded := protoBytes(payload, 5)
	if len(metadata) == 0 {
		metadata = embedded
	}
	at := antigravityTimestamp(protoBytes(metadata, 1))
	if len(embedded) != 0 && at != antigravityTimestamp(protoBytes(embedded, 1)) {
		return ""
	}
	return at
}

func antigravityTimestamp(b []byte) string {
	var sec, nanos uint64
	var seen [3]bool
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || typ != protowire.VarintType || num < 1 || num > 2 || seen[num] {
			return ""
		}
		seen[num] = true
		value, m := protowire.ConsumeVarint(b[n:])
		if m < 0 {
			return ""
		}
		if num == 1 {
			sec = value
		} else {
			nanos = value
		}
		b = b[n+m:]
	}
	// Reject absent/zero, negative, out-of-range or wrong-unit seconds.
	if sec == 0 || sec > 253402300799 || nanos >= 1e9 {
		return ""
	}
	return time.Unix(int64(sec), int64(nanos)).UTC().Format(time.RFC3339Nano)
}
