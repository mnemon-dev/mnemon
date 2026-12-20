package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
)

const (
	digestStateKey         = "digest/state"
	digestStateRevisionKey = "digest/state-revision"
)

func nextDigest(ctx context.Context, tx *sql.Tx, rev int64, digest string, appendOnly bool, appended []record) (string, error) {
	if !appendOnly {
		return recomputeDigest(ctx, tx, rev+1)
	}
	h, ok, err := readDigestState(ctx, tx, rev, digest)
	if err != nil {
		return "", err
	}
	if !ok {
		return recomputeDigest(ctx, tx, rev+1)
	}
	first := digest == emptyRevision
	for _, r := range appended {
		if !first {
			h.Write([]byte(","))
		}
		h.Write([]byte(r.Raw))
		first = false
	}
	if err = writeDigestState(ctx, tx, h, rev+1); err != nil {
		return "", err
	}
	return finishDigest(h)
}

func recomputeDigest(ctx context.Context, tx *sql.Tx, rev int64) (string, error) {
	h := sha256.New()
	h.Write([]byte("["))
	first := true
	err := streamCurrent(ctx, tx, rev, func(raw string) error {
		if !first {
			h.Write([]byte(","))
		}
		h.Write([]byte(raw))
		first = false
		return nil
	})
	if err != nil {
		return "", err
	}
	if err = writeDigestState(ctx, tx, h, rev); err != nil {
		return "", err
	}
	return finishDigest(h)
}

func digestPrefix(raws []string) hash.Hash {
	h := sha256.New()
	h.Write([]byte("["))
	for i, raw := range raws {
		if i > 0 {
			h.Write([]byte(","))
		}
		h.Write([]byte(raw))
	}
	return h
}

func finishDigest(h hash.Hash) (string, error) {
	state, err := marshalDigest(h)
	if err != nil {
		return "", fmt.Errorf("digest state: %w", err)
	}
	closed, err := resumeDigest(state)
	if err != nil {
		return "", err
	}
	closed.Write([]byte("]"))
	return hex.EncodeToString(closed.Sum(nil)), nil
}

func readDigestState(ctx context.Context, tx *sql.Tx, rev int64, digest string) (hash.Hash, bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT key, value FROM meta WHERE key IN (?,?)", digestStateRevisionKey, digestStateKey)
	if err != nil {
		return nil, false, fmt.Errorf("read meta digest state: %w", err)
	}
	var label, saved string
	var hasLabel, hasSaved bool
	for rows.Next() {
		var k, v string
		if sErr := rows.Scan(&k, &v); sErr != nil {
			rows.Close()
			return nil, false, fmt.Errorf("read meta digest state: %w", sErr)
		}
		if k == digestStateRevisionKey {
			label, hasLabel = v, true
		} else if k == digestStateKey {
			saved, hasSaved = v, true
		}
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return nil, false, fmt.Errorf("read meta digest state: %w", rErr)
	}
	rows.Close()
	if !hasLabel || !hasSaved || label != strconv.FormatInt(rev, 10) {
		return nil, false, nil
	}
	state, err := base64.StdEncoding.DecodeString(saved)
	if err != nil {
		return nil, false, nil
	}
	h, err := resumeDigest(state)
	if err != nil {
		return nil, false, nil
	}
	if finished, err := finishDigest(h); err != nil || finished != digest {
		return nil, false, nil
	}
	return h, true, nil
}

func writeDigestState(ctx context.Context, tx *sql.Tx, h hash.Hash, rev int64) error {
	state, err := marshalDigest(h)
	if err != nil {
		return fmt.Errorf("save digest state: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		"INSERT INTO meta VALUES(?,?),(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
		digestStateKey, base64.StdEncoding.EncodeToString(state),
		digestStateRevisionKey, strconv.FormatInt(rev, 10),
	); err != nil {
		return fmt.Errorf("save digest state: %w", err)
	}
	return nil
}

func marshalDigest(h hash.Hash) ([]byte, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return nil, errors.New("sha256 hash cannot marshal its state")
	}
	return m.MarshalBinary()
}

func resumeDigest(state []byte) (hash.Hash, error) {
	h := sha256.New()
	u, ok := h.(encoding.BinaryUnmarshaler)
	if !ok {
		return nil, errors.New("digest state: sha256 hash cannot unmarshal a state")
	}
	if err := u.UnmarshalBinary(state); err != nil {
		return nil, fmt.Errorf("digest state: %w", err)
	}
	return h, nil
}

func metaText(ctx context.Context, tx *sql.Tx, key string) (value string, ok bool, err error) {
	err = tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key=?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read meta %s: %w", key, err)
	}
	return value, true, nil
}

const upsertMeta = "INSERT INTO meta VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value"
