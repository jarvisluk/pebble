package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// ScopedTokenPrefix marks hub-issued ephemeral/session tokens bound server-side
// to a specific bot, task, role, and approval capability.
const ScopedTokenPrefix = "pbl_s_"

const defaultScopedTokenTTL = 24 * time.Hour

// ScopedTokenClaims describes the server-verified identity and permissions of
// a hub-issued scoped token.
type ScopedTokenClaims struct {
	BotID          string
	TaskID         string
	DeviceID       string
	Role           string // "" (bot/task) | "computer_use"
	CanApprove     bool
	DynamicApprove bool // refresh CanApprove from live bot config on lookup (for long-lived bot tokens)
	ExpiresAt      time.Time
}

func hashScopedToken(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}

func generateScopedToken() string {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	return ScopedTokenPrefix + hex.EncodeToString(raw[:])
}

// IssueScopedToken registers a new server-verified scoped token and returns its
// bearer value. Callers for short-lived tasks should defer RevokeScopedToken.
func (h *Hub) IssueScopedToken(claims ScopedTokenClaims) string {
	if h == nil {
		return ""
	}
	claims.BotID = strings.TrimSpace(claims.BotID)
	claims.TaskID = strings.TrimSpace(claims.TaskID)
	claims.DeviceID = strings.TrimSpace(claims.DeviceID)
	claims.Role = strings.TrimSpace(claims.Role)
	if strings.EqualFold(claims.Role, "computer_use") {
		claims.CanApprove = false
		claims.DynamicApprove = false
	}
	now := time.Now()
	if claims.ExpiresAt.IsZero() {
		claims.ExpiresAt = now.Add(defaultScopedTokenTTL)
	}

	tok := generateScopedToken()
	key := hashScopedToken(tok)

	h.scopedTokensMu.Lock()
	if h.scopedTokens == nil {
		h.scopedTokens = make(map[[32]byte]ScopedTokenClaims)
	}
	for k, c := range h.scopedTokens {
		if !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt) {
			delete(h.scopedTokens, k)
		}
	}
	h.scopedTokens[key] = claims
	h.scopedTokensMu.Unlock()
	return tok
}

// GetOrIssueBotToken returns a stable hub-managed scoped session token for botID's
// pooled main-lane turns. Its CanApprove permission tracks live bot settings.
func (h *Hub) GetOrIssueBotToken(botID string) string {
	botID = strings.TrimSpace(botID)
	if h == nil || botID == "" {
		return ""
	}
	h.scopedTokensMu.Lock()
	if h.botScopedTokens == nil {
		h.botScopedTokens = make(map[string]string)
	}
	if existing := h.botScopedTokens[botID]; existing != "" {
		if claims, ok := h.scopedTokens[hashScopedToken(existing)]; ok && (claims.ExpiresAt.IsZero() || time.Now().Before(claims.ExpiresAt)) {
			h.scopedTokensMu.Unlock()
			return existing
		}
	}
	tok := generateScopedToken()
	key := hashScopedToken(tok)
	if h.scopedTokens == nil {
		h.scopedTokens = make(map[[32]byte]ScopedTokenClaims)
	}
	h.scopedTokens[key] = ScopedTokenClaims{
		BotID:          botID,
		DynamicApprove: true,
	}
	h.botScopedTokens[botID] = tok
	h.scopedTokensMu.Unlock()
	return tok
}

// RotateBotToken revokes any existing pooled session token for botID and issues
// a fresh hub-managed scoped token (Role: "", non-admin, DynamicApprove: true).
func (h *Hub) RotateBotToken(botID string) string {
	botID = strings.TrimSpace(botID)
	if h == nil || botID == "" {
		return ""
	}
	tok := generateScopedToken()
	key := hashScopedToken(tok)

	h.scopedTokensMu.Lock()
	if h.botScopedTokens == nil {
		h.botScopedTokens = make(map[string]string)
	}
	if h.scopedTokens == nil {
		h.scopedTokens = make(map[[32]byte]ScopedTokenClaims)
	}
	if prev := h.botScopedTokens[botID]; prev != "" {
		delete(h.scopedTokens, hashScopedToken(prev))
	}
	h.scopedTokens[key] = ScopedTokenClaims{
		BotID:          botID,
		DynamicApprove: true,
	}
	h.botScopedTokens[botID] = tok
	h.scopedTokensMu.Unlock()
	return tok
}

// RevokeScopedToken invalidates a previously issued scoped token.
func (h *Hub) RevokeScopedToken(token string) {
	if h == nil || strings.TrimSpace(token) == "" {
		return
	}
	key := hashScopedToken(strings.TrimSpace(token))
	h.scopedTokensMu.Lock()
	delete(h.scopedTokens, key)
	h.scopedTokensMu.Unlock()
}

// RevokeBotToken invalidates the pooled session token associated with botID.
func (h *Hub) RevokeBotToken(botID string) {
	botID = strings.TrimSpace(botID)
	if h == nil || botID == "" {
		return
	}
	h.scopedTokensMu.Lock()
	if tok := h.botScopedTokens[botID]; tok != "" {
		delete(h.scopedTokens, hashScopedToken(tok))
		delete(h.botScopedTokens, botID)
	}
	h.scopedTokensMu.Unlock()
}

// LookupScopedToken verifies a hub-issued scoped bearer token and returns its
// server-enforced claims.
func (h *Hub) LookupScopedToken(token string) (ScopedTokenClaims, bool) {
	if h == nil {
		return ScopedTokenClaims{}, false
	}
	tok := strings.TrimSpace(token)
	if !strings.HasPrefix(tok, ScopedTokenPrefix) {
		return ScopedTokenClaims{}, false
	}
	key := hashScopedToken(tok)
	now := time.Now()

	h.scopedTokensMu.Lock()
	claims, ok := h.scopedTokens[key]
	if ok && !claims.ExpiresAt.IsZero() && now.After(claims.ExpiresAt) {
		delete(h.scopedTokens, key)
		ok = false
	}
	h.scopedTokensMu.Unlock()
	if !ok {
		return ScopedTokenClaims{}, false
	}
	if strings.EqualFold(claims.Role, "computer_use") {
		claims.CanApprove = false
	} else if claims.DynamicApprove && claims.BotID != "" {
		claims.CanApprove = h.canCoordinatorApprove(claims.BotID)
	}
	return claims, true
}
