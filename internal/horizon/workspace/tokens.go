package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	userTokenPrefix = "hz_u1_"
	tokensWhat      = "the user tokens file"
	maxTokensFile   = 4 << 20
)

var validTokenScopes = []string{"sources", "views", "operations"}

type boundTokenKey struct{}

type boundUserToken struct {
	TokenID string
	UserID  string
	Scopes  []string
}

func withBoundToken(ctx context.Context, tok *boundUserToken) context.Context {
	return context.WithValue(ctx, boundTokenKey{}, tok)
}

func boundTokenFromContext(ctx context.Context) *boundUserToken {
	tok, _ := ctx.Value(boundTokenKey{}).(*boundUserToken)
	return tok
}

type storedUserToken struct {
	TokenID    string   `json:"tokenId"`
	UserID     string   `json:"userId"`
	Label      string   `json:"label,omitempty"`
	Scopes     []string `json:"scopes"`
	SecretHash string   `json:"secretHash"`
	CreatedAt  string   `json:"createdAt"`
	RevokedAt  string   `json:"revokedAt,omitempty"`

	secretHashBytes [sha256.Size]byte
}

type tokensFile struct {
	Tokens []storedUserToken `json:"tokens"`
}

// IssuedUserToken is returned once by POST /v1/admin/tokens when minting a restricted token.
type IssuedUserToken struct {
	TokenID   string   `json:"tokenId"`
	UserID    string   `json:"userId"`
	Label     string   `json:"label"`
	Scopes    []string `json:"scopes"`
	CreatedAt string   `json:"createdAt"`
	Token     string   `json:"token"`
}

// UserTokenInfo is the secret-redacted token metadata returned by GET /v1/admin/tokens.
type UserTokenInfo struct {
	TokenID   string   `json:"tokenId"`
	UserID    string   `json:"userId"`
	Label     string   `json:"label"`
	Scopes    []string `json:"scopes"`
	CreatedAt string   `json:"createdAt"`
}

func (s *Server) tokensPath() string {
	return filepath.Join(s.config.DataRoot, "tokens.json")
}

func isBase64URLSegment(seg string, minLen, maxLen int) bool {
	if len(seg) < minLen || len(seg) > maxLen {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func parseRestrictedToken(raw string) (tokenID, secret string, ok bool) {
	if !strings.HasPrefix(raw, userTokenPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(raw, userTokenPrefix)
	id, sec, found := strings.Cut(rest, ".")
	if !found {
		return "", "", false
	}
	if !isBase64URLSegment(id, 8, 32) || !isBase64URLSegment(sec, 24, 86) {
		return "", "", false
	}
	return id, sec, true
}

func normalizeTokenScopes(in []string) ([]string, error) {
	if in == nil {
		return slices.Clone(validTokenScopes), nil
	}
	if len(in) == 0 {
		return nil, errors.New("scopes must not be empty")
	}
	seen := map[string]bool{}
	for _, sc := range in {
		sc = strings.TrimSpace(sc)
		if !slices.Contains(validTokenScopes, sc) {
			return nil, fmt.Errorf("unsupported scope %q", sc)
		}
		seen[sc] = true
	}
	out := make([]string, 0, len(seen))
	for _, canonical := range validTokenScopes {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

func (s *Server) loadUserTokens() error {
	s.tokensMu.Lock()
	defer s.tokensMu.Unlock()
	if s.userTokens == nil {
		s.userTokens = map[string]storedUserToken{}
	}
	path := s.tokensPath()
	_ = removeInterrupted(path)
	raw, exists, err := readPrivateFile(tokensWhat, path, maxTokensFile)
	if err != nil || !exists {
		return err
	}
	var file tokensFile
	if err := decodeStrict(raw, &file); err != nil {
		return fmt.Errorf("%s %s is malformed: %w", tokensWhat, path, err)
	}
	loaded := make(map[string]storedUserToken, len(file.Tokens))
	for _, entry := range file.Tokens {
		if !isBase64URLSegment(entry.TokenID, 8, 32) || strings.TrimSpace(entry.UserID) == "" || len(entry.UserID) > 512 {
			return fmt.Errorf("%s %s has an invalid token entry", tokensWhat, path)
		}
		scopes, err := normalizeTokenScopes(entry.Scopes)
		if err != nil {
			return fmt.Errorf("%s %s has invalid scopes: %w", tokensWhat, path, err)
		}
		entry.Scopes = scopes
		decoded, err := hex.DecodeString(entry.SecretHash)
		if err != nil || len(decoded) != sha256.Size {
			return fmt.Errorf("%s %s has an invalid secretHash", tokensWhat, path)
		}
		copy(entry.secretHashBytes[:], decoded)
		loaded[entry.TokenID] = entry
	}
	s.userTokens = loaded
	return nil
}

func (s *Server) saveUserTokensLocked() error {
	ids := slices.Sorted(func(yield func(string) bool) {
		for k := range s.userTokens {
			if !yield(k) {
				return
			}
		}
	})
	file := tokensFile{Tokens: make([]storedUserToken, 0, len(ids))}
	for _, id := range ids {
		file.Tokens = append(file.Tokens, s.userTokens[id])
	}
	raw, err := json.Marshal(file)
	if err != nil {
		return err
	}
	if len(raw) > maxTokensFile {
		return fmt.Errorf("%s exceeds %d MiB", tokensWhat, maxTokensFile>>20)
	}
	return writePrivateFile(s.tokensPath(), raw)
}

func (s *Server) issueUserToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID string   `json:"userId"`
		Label  string   `json:"label"`
		Scopes []string `json:"scopes"`
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&req); err != nil || d.Decode(new(any)) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": "Invalid token issuance request"})
		return
	}
	uid := strings.TrimSpace(req.UserID)
	if uid == "" || len(uid) > 512 || len(req.Label) > 256 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": "userId must be 1..512 characters"})
		return
	}
	scopes, err := normalizeTokenScopes(req.Scopes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": err.Error()})
		return
	}

	var idBytes [12]byte
	var secBytes [32]byte
	var tokenID string
	for tokenID == "" || strings.HasPrefix(tokenID, "-") {
		if _, err := rand.Read(idBytes[:]); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "internal", "error": "Failed to generate token"})
			return
		}
		tokenID = base64.RawURLEncoding.EncodeToString(idBytes[:]) // 16 chars
	}
	if _, err := rand.Read(secBytes[:]); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "internal", "error": "Failed to generate token"})
		return
	}
	secret := base64.RawURLEncoding.EncodeToString(secBytes[:]) // 43 chars
	hash := sha256.Sum256([]byte(secret))
	now := time.Now().UTC().Format(time.RFC3339Nano)

	entry := storedUserToken{
		TokenID:         tokenID,
		UserID:          uid,
		Label:           req.Label,
		Scopes:          scopes,
		SecretHash:      hex.EncodeToString(hash[:]),
		CreatedAt:       now,
		secretHashBytes: hash,
	}

	s.tokensMu.Lock()
	if s.userTokens == nil {
		s.userTokens = map[string]storedUserToken{}
	}
	prev, hadPrev := s.userTokens[tokenID]
	s.userTokens[tokenID] = entry
	if err := s.saveUserTokensLocked(); err != nil {
		if hadPrev {
			s.userTokens[tokenID] = prev
		} else {
			delete(s.userTokens, tokenID)
		}
		s.tokensMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "internal", "error": "Failed to persist token"})
		return
	}
	s.tokensMu.Unlock()

	writeJSON(w, http.StatusOK, IssuedUserToken{
		TokenID:   tokenID,
		UserID:    uid,
		Label:     req.Label,
		Scopes:    scopes,
		CreatedAt: now,
		Token:     userTokenPrefix + tokenID + "." + secret,
	})
}

func (s *Server) listUserTokens(w http.ResponseWriter, _ *http.Request) {
	s.tokensMu.RLock()
	ids := make([]string, 0, len(s.userTokens))
	for id, tok := range s.userTokens {
		if tok.RevokedAt == "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	out := make([]UserTokenInfo, 0, len(ids))
	for _, id := range ids {
		tok := s.userTokens[id]
		out = append(out, UserTokenInfo{
			TokenID:   tok.TokenID,
			UserID:    tok.UserID,
			Label:     tok.Label,
			Scopes:    slices.Clone(tok.Scopes),
			CreatedAt: tok.CreatedAt,
		})
	}
	s.tokensMu.RUnlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"tokens": out})
}

func (s *Server) revokeUserToken(w http.ResponseWriter, r *http.Request) {
	tokenID := strings.TrimSpace(r.URL.Query().Get("tokenId"))
	if r.Body != nil {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": "Invalid revoke body"})
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			var body struct {
				TokenID string `json:"tokenId"`
			}
			d := json.NewDecoder(bytes.NewReader(raw))
			d.DisallowUnknownFields()
			if err := d.Decode(&body); err != nil || d.Decode(new(any)) != io.EOF {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": "Invalid revoke body"})
				return
			}
			bodyID := strings.TrimSpace(body.TokenID)
			if tokenID != "" && bodyID != "" && tokenID != bodyID {
				writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": "Conflicting tokenId"})
				return
			}
			if tokenID == "" {
				tokenID = bodyID
			}
		}
	}
	if tokenID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_token", "error": "tokenId is required"})
		return
	}

	s.tokensMu.Lock()
	tok, ok := s.userTokens[tokenID]
	if !ok || tok.RevokedAt != "" {
		s.tokensMu.Unlock()
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "token_not_found", "error": "Token not found"})
		return
	}
	prev := tok
	tok.RevokedAt = time.Now().UTC().Format(time.RFC3339Nano)
	s.userTokens[tokenID] = tok
	if err := s.saveUserTokensLocked(); err != nil {
		s.userTokens[tokenID] = prev
		s.tokensMu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"code": "internal", "error": "Failed to persist token revocation"})
		return
	}
	s.tokensMu.Unlock()
	s.closeTokenEventStreams(tokenID)

	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "tokenId": tokenID})
}

func extractPresentedTokens(r *http.Request) []string {
	var out []string
	if scheme, key, ok := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " "); ok &&
		(strings.EqualFold(scheme, "Bearer") || strings.EqualFold(scheme, "Token")) {
		out = append(out, strings.TrimSpace(key))
	}
	if key := strings.TrimSpace(r.Header.Get("X-Api-Key")); key != "" {
		out = append(out, key)
	}
	return out
}

// HasRestrictedUserToken reports whether r presents a restricted hz_u1_ token.
func HasRestrictedUserToken(r *http.Request) bool {
	for _, tok := range extractPresentedTokens(r) {
		if strings.HasPrefix(tok, userTokenPrefix) {
			return true
		}
	}
	return false
}

// RejectRestrictedUserToken writes 403 when a restricted user token attempts to call an admin route.
func RejectRestrictedUserToken(w http.ResponseWriter, r *http.Request) bool {
	if !HasRestrictedUserToken(r) {
		return false
	}
	writeJSON(w, http.StatusForbidden, map[string]string{
		"code":  "forbidden",
		"error": "Restricted user token cannot access admin endpoints",
	})
	return true
}

func (s *Server) authenticateRequest(w http.ResponseWriter, r *http.Request, requiredScope string) (*http.Request, bool) {
	presented := extractPresentedTokens(r)
	for _, raw := range presented {
		if !strings.HasPrefix(raw, userTokenPrefix) {
			continue
		}
		if requiredScope == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"code":  "forbidden",
				"error": "Restricted user token is not permitted on this endpoint",
			})
			return nil, false
		}
		tokenID, secret, ok := parseRestrictedToken(raw)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="horizon"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "unauthorized", "error": "missing or invalid API key"})
			return nil, false
		}
		s.tokensMu.RLock()
		stored, exists := s.userTokens[tokenID]
		s.tokensMu.RUnlock()
		gotHash := sha256.Sum256([]byte(secret))
		if !exists || stored.RevokedAt != "" || subtle.ConstantTimeCompare(gotHash[:], stored.secretHashBytes[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="horizon"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"code": "unauthorized", "error": "missing or invalid API key"})
			return nil, false
		}
		if !slices.Contains(stored.Scopes, requiredScope) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"code":  "insufficient_scope",
				"error": "Token lacks required scope: " + requiredScope,
			})
			return nil, false
		}
		bound := &boundUserToken{
			TokenID: stored.TokenID,
			UserID:  stored.UserID,
			Scopes:  slices.Clone(stored.Scopes),
		}
		return r.WithContext(withBoundToken(r.Context(), bound)), true
	}

	validAPIKey := false
	validAdminKey := false
	for _, raw := range presented {
		if raw == "" {
			continue
		}
		digest := sha256.Sum256([]byte(raw))
		if s.config.AuthKey != "" && subtle.ConstantTimeCompare(digest[:], s.key[:]) == 1 {
			validAPIKey = true
		}
		if s.adminKey != nil && subtle.ConstantTimeCompare(digest[:], s.adminKey[:]) == 1 {
			validAdminKey = true
		}
	}
	if validAdminKey && requiredScope != "" {
		return r.WithContext(context.WithValue(r.Context(), viewAdminKey{}, true)), true
	}
	if validAPIKey {
		return r, true
	}
	w.Header().Set("WWW-Authenticate", s.bearerRealmHeader())
	writeError(w, http.StatusUnauthorized, "missing or invalid API key")
	return nil, false
}

func (s *Server) guardedScoped(operation, requiredScope string, g *gate, next http.HandlerFunc) http.Handler {
	return s.metrics.instrument(operation, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rAuth, ok := s.authenticateRequest(w, r, requiredScope)
		if !ok {
			return
		}
		s.admitted(operation, g, s.recovered(operation, next))(w, rAuth)
	}))
}

// resolveOwner enforces user binding when r was authenticated with a restricted hz_u1_ token,
// auto-populating owner.UserID when omitted and rejecting mismatched user_id or raw key with 403.
func (s *Server) resolveOwner(w http.ResponseWriter, r *http.Request, owner *viewOwner) bool {
	tok := boundTokenFromContext(r.Context())
	if tok == nil {
		return true
	}
	if owner.Key != "" {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"code":  "forbidden_user",
			"error": "Restricted user token cannot specify raw tenant key",
		})
		return false
	}
	if strings.TrimSpace(owner.UserID) != "" && owner.UserID != tok.UserID {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"code":  "forbidden_user",
			"error": "Request user_id does not match bound user token",
		})
		return false
	}
	if strings.TrimSpace(owner.UserID) == "" {
		owner.UserID = tok.UserID
	}
	return true
}
