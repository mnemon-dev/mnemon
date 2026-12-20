package consolidate

import (
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mnemon-dev/mnemon/internal/horizon/llm"
	"github.com/mnemon-dev/mnemon/internal/horizon/safety"
)

type RoleReading struct {
	sessionFull bool
	Default     string            `json:"default"`
	Excerpt     int               `json:"excerpt,omitempty"`
	Roles       map[string]string `json:"roles,omitempty"`
}

const (
	ReadFull    = "full"
	ReadExcerpt = "excerpt"
	ReadIgnore  = "ignore"
)

const (
	defaultExcerpt = 240
	minExcerpt     = 40
	maxExcerpt     = 2000
	maxRoleBytes   = 64
)

func DefaultRoleReading() RoleReading {
	return RoleReading{Default: ReadFull, Excerpt: defaultExcerpt, Roles: map[string]string{"user": ReadFull, "assistant": ReadExcerpt}}
}

type RoleReadingError struct{ Field string }

func (e *RoleReadingError) Error() string { return "invalid role reading: " + e.Field }

func (p RoleReading) Normalized() (RoleReading, error) {
	if !readMode(p.Default) {
		return RoleReading{}, &RoleReadingError{Field: "default"}
	}
	if p.Excerpt == 0 {
		p.Excerpt = defaultExcerpt
	}
	if p.Excerpt < minExcerpt || p.Excerpt > maxExcerpt {
		return RoleReading{}, &RoleReadingError{Field: "excerpt"}
	}
	roles := make(map[string]string, len(p.Roles))
	for _, name := range slices.Sorted(maps.Keys(p.Roles)) {
		trimmed := strings.TrimFunc(name, safety.IsJSSpace)
		if trimmed == "" || len(trimmed) > maxRoleBytes || !utf8.ValidString(trimmed) || strings.ContainsAny(trimmed, "\r\n") {
			return RoleReading{}, &RoleReadingError{Field: "roles"}
		}
		key := strings.ToLower(trimmed)
		if _, twice := roles[key]; twice || !readMode(p.Roles[name]) {
			return RoleReading{}, &RoleReadingError{Field: "roles." + key}
		}
		roles[key] = p.Roles[name]
	}
	p.Roles = roles
	return p, nil
}

func readMode(mode string) bool {
	return mode == ReadFull || mode == ReadExcerpt || mode == ReadIgnore
}

func (p RoleReading) Bucket(role string) string {
	key := strings.ToLower(strings.TrimFunc(role, safety.IsJSSpace))
	switch key {
	case "user", "assistant", "system", "tool":
		return key
	}
	if _, named := p.Roles[key]; named {
		return key
	}
	return "other"
}

func (p RoleReading) modeOf(role string) string {
	if mode, ok := p.Roles[strings.ToLower(strings.TrimFunc(role, safety.IsJSSpace))]; ok {
		return mode
	}
	return p.Default
}

func (p RoleReading) CutShort(texts *llm.PromptSet) string {
	var cut, whole []string
	for _, role := range slices.Sorted(maps.Keys(p.Roles)) {
		switch p.Roles[role] {
		case ReadExcerpt:
			cut = append(cut, role)
		case ReadFull:
			whole = append(whole, role)
		}
	}
	switch {
	case p.Default == ReadExcerpt && len(whole) == 0:
		return " " + texts.Text("consolidation.cut.all")
	case p.Default == ReadExcerpt:
		return " " + texts.Text("consolidation.cut.except", "roles", strings.Join(whole, ", "))
	case len(cut) > 0:
		return " " + texts.Text("consolidation.cut.roles", "roles", strings.Join(cut, ", "))
	}
	return ""
}
