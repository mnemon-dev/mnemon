package consolidate

import (
	"errors"
	"fmt"
	"reflect"
)

const ModeLayered = "layered"

// Config configures Horizon's paid layered E consolidation organ.
// Field names and JSON tags match memoryagent.ConsolidationConfig byte-for-byte
// so View.Policy digests remain 100% identical.
type Config struct {
	Mode            string       `json:"mode,omitempty"`
	BatchCharacters int          `json:"batchCharacters,omitempty"`
	MaxBatches      int          `json:"maxBatches,omitempty"`
	LinkCandidates  int          `json:"linkCandidates,omitempty"`
	Parallel        int          `json:"parallel,omitempty"`
	Read            *RoleReading `json:"read,omitempty"`
}

// RoleReading returns the normalized role-reading policy, defaulting to DefaultRoleReading.
func (c *Config) RoleReading() RoleReading {
	if c == nil || c.Read == nil {
		p := DefaultRoleReading()
		p.sessionFull = true
		return p
	}
	return *c.Read
}

// Layered reports whether layered E consolidation is enabled.
func (c *Config) Layered() bool {
	return c != nil && c.Mode == ModeLayered
}

// Timelines reports whether consolidation maintains a timeline state ("layered").
func (c *Config) Timelines() bool {
	return c.Layered()
}

// Normalize fills layered consolidation defaults and validates bounds.
// Retired flat "timelines" mode and non-empty settings with mode "" are rejected.
func (c *Config) Normalize() error {
	switch c.Mode {
	case "":
		if !reflect.ValueOf(*c).IsZero() {
			return errors.New("consolidation settings require mode \"layered\"")
		}
		return nil
	case ModeLayered:
		if c.LinkCandidates == 0 {
			c.LinkCandidates = 8
		}
		if c.Parallel == 0 {
			c.Parallel = 4
		}
		if c.LinkCandidates < 1 || c.LinkCandidates > 32 || c.Parallel < 1 || c.Parallel > 16 {
			return errors.New("layered consolidation requires linkCandidates 1–32 and parallel 1–16")
		}
	default:
		return fmt.Errorf("unknown consolidation mode %q", c.Mode)
	}
	if c.BatchCharacters == 0 {
		c.BatchCharacters = 10000
	}
	if c.MaxBatches == 0 {
		c.MaxBatches = 16
	}
	if c.BatchCharacters < 100 || c.BatchCharacters > 50000 || c.MaxBatches < 1 || c.MaxBatches > 64 {
		return errors.New("timelines consolidation requires batchCharacters 100–50000 and maxBatches 1–64")
	}
	if c.Read != nil {
		read, err := c.Read.Normalized()
		if err != nil {
			return fmt.Errorf("consolidation.read: %w", err)
		}
		c.Read = &read
	}
	return nil
}
