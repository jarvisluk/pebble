package cluster

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// RoleState represents a Host Group member's Option 1 ownership state.
type RoleState string

const (
	RoleStandalone   RoleState = "standalone"
	RoleActive       RoleState = "active"
	RoleStandby      RoleState = "standby"
	RoleOfflineLocal RoleState = "offline_local"
	RoleRejoining    RoleState = "rejoining"
	RoleHandingBack  RoleState = "handing_back"
)

// HostIdentity holds a machine's persistent Ed25519 keypair stored in state/host-identity.key.
type HostIdentity struct {
	HostID     string             `json:"hostId"`
	PublicKey  ed25519.PublicKey  `json:"publicKey"`
	PrivateKey ed25519.PrivateKey `json:"-"`
}

type persistedKeyFile struct {
	HostID        string `json:"hostId"`
	PublicKeyB64  string `json:"publicKey"`
	PrivateKeyB64 string `json:"privateKey"`
}

// LoadOrCreateIdentity loads or creates a persistent Ed25519 identity at keyPath (mode 0600).
func LoadOrCreateIdentity(keyPath, hostID string) (*HostIdentity, error) {
	if strings.TrimSpace(keyPath) == "" {
		return nil, errors.New("keyPath is required")
	}
	if raw, err := os.ReadFile(keyPath); err == nil {
		var f persistedKeyFile
		if err := json.Unmarshal(raw, &f); err == nil {
			pub, err1 := base64.StdEncoding.DecodeString(f.PublicKeyB64)
			priv, err2 := base64.StdEncoding.DecodeString(f.PrivateKeyB64)
			if err1 == nil && err2 == nil && len(pub) == ed25519.PublicKeySize && len(priv) == ed25519.PrivateKeySize {
				id := strings.TrimSpace(f.HostID)
				if id == "" {
					id = strings.TrimSpace(hostID)
				}
				return &HostIdentity{
					HostID:     id,
					PublicKey:  ed25519.PublicKey(pub),
					PrivateKey: ed25519.PrivateKey(priv),
				}, nil
			}
		}
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, err
	}
	f := persistedKeyFile{
		HostID:        strings.TrimSpace(hostID),
		PublicKeyB64:  base64.StdEncoding.EncodeToString(pub),
		PrivateKeyB64: base64.StdEncoding.EncodeToString(priv),
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyPath, data, 0o600); err != nil {
		return nil, err
	}
	return &HostIdentity{
		HostID:     f.HostID,
		PublicKey:  pub,
		PrivateKey: priv,
	}, nil
}

// PublicKeyBase64 returns the base64-encoded Ed25519 public key.
func (h *HostIdentity) PublicKeyBase64() string {
	if h == nil || len(h.PublicKey) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(h.PublicKey)
}

// Sign signs payload with this identity's Ed25519 private key.
func (h *HostIdentity) Sign(payload []byte) string {
	if h == nil || len(h.PrivateKey) != ed25519.PrivateKeySize {
		return ""
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(h.PrivateKey, payload))
}

// ManifestHost describes one computer enrolled in the Host Group priority fleet.
type ManifestHost struct {
	HostID    string   `json:"hostId"`
	Name      string   `json:"name"`
	OS        string   `json:"os,omitempty"`
	Arch      string   `json:"arch,omitempty"`
	Priority  int      `json:"priority"` // smaller = higher priority (#1 = 10, #2 = 20, ...)
	URL       string   `json:"url,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	PubKey    string   `json:"pubKey,omitempty"`
}

// ClusterManifest is the hash-chained, Root-signed source of truth for Host Group membership and priority order.
type ClusterManifest struct {
	ClusterID      string         `json:"clusterId"`
	Epoch          int64          `json:"epoch"`
	PrevHash       string         `json:"prevHash,omitempty"`
	RootPubKey     string         `json:"rootPubKey,omitempty"`
	UpdatedAt      string         `json:"updatedAt"`
	Hosts          []ManifestHost `json:"hosts"`
	RevokedHostIDs []string       `json:"revokedHostIds,omitempty"`
	Signature      string         `json:"signature,omitempty"`
}

// CanonicalBytes produces deterministic JSON bytes (excluding Signature) for hashing and Ed25519 verification.
func (m ClusterManifest) CanonicalBytes() ([]byte, error) {
	clone := m
	clone.Signature = ""
	clone.Hosts = append([]ManifestHost(nil), m.Hosts...)
	sort.Slice(clone.Hosts, func(i, j int) bool {
		if clone.Hosts[i].Priority != clone.Hosts[j].Priority {
			return clone.Hosts[i].Priority < clone.Hosts[j].Priority
		}
		return clone.Hosts[i].HostID < clone.Hosts[j].HostID
	})
	clone.RevokedHostIDs = append([]string(nil), m.RevokedHostIDs...)
	sort.Strings(clone.RevokedHostIDs)
	return json.Marshal(clone)
}

// Hash returns the SHA-256 hex digest of CanonicalBytes.
func (m ClusterManifest) Hash() (string, error) {
	b, err := m.CanonicalBytes()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// SignWithRoot signs the manifest with rootPriv (requiring Root Admin Key / local biometric custody).
func (m *ClusterManifest) SignWithRoot(rootPriv ed25519.PrivateKey) error {
	if len(rootPriv) != ed25519.PrivateKeySize {
		return errors.New("invalid root private key")
	}
	pub := rootPriv.Public().(ed25519.PublicKey)
	m.RootPubKey = base64.StdEncoding.EncodeToString(pub)
	b, err := m.CanonicalBytes()
	if err != nil {
		return err
	}
	m.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(rootPriv, b))
	return nil
}

// VerifyRootSignature checks that the manifest is validly signed by its pinned RootPubKey.
func (m ClusterManifest) VerifyRootSignature(expectedRootPubKey string) error {
	pubB64 := strings.TrimSpace(expectedRootPubKey)
	if pubB64 == "" {
		pubB64 = strings.TrimSpace(m.RootPubKey)
	}
	if pubB64 == "" || strings.TrimSpace(m.Signature) == "" {
		return errors.New("manifest signature or root public key missing")
	}
	pubBytes, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		return errors.New("invalid root public key")
	}
	sigBytes, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return errors.New("invalid manifest signature encoding")
	}
	b, err := m.CanonicalBytes()
	if err != nil {
		return err
	}
	if !ed25519.Verify(ed25519.PublicKey(pubBytes), b, sigBytes) {
		return errors.New("manifest signature verification failed")
	}
	return nil
}

// VerifyManifestUpdate ensures next strictly advances cur's hash-chain and is signed by the same Root Admin Key,
// preventing a stolen host key from forging an epoch bump or revoking another host.
func VerifyManifestUpdate(cur, next ClusterManifest) error {
	if cur.ClusterID != "" && next.ClusterID != cur.ClusterID {
		return errors.New("cluster id mismatch")
	}
	if next.Epoch <= cur.Epoch {
		return fmt.Errorf("manifest epoch %d must exceed current epoch %d", next.Epoch, cur.Epoch)
	}
	if cur.RootPubKey != "" && next.RootPubKey != cur.RootPubKey {
		return errors.New("root public key mismatch")
	}
	curHash, err := cur.Hash()
	if err != nil {
		return err
	}
	if next.PrevHash != curHash {
		return errors.New("manifest hash chain broken")
	}
	return next.VerifyRootSignature(cur.RootPubKey)
}

// IsHostRevoked reports whether hostID appears in RevokedHostIDs.
func (m ClusterManifest) IsHostRevoked(hostID string) bool {
	want := strings.TrimSpace(hostID)
	for _, id := range m.RevokedHostIDs {
		if id == want {
			return true
		}
	}
	return false
}

// PeerObservation captures the latest health/ownership observation of another host in the priority fleet.
type PeerObservation struct {
	HostID       string    `json:"hostId"`
	Priority     int       `json:"priority"`
	Online       bool      `json:"online"`
	ActiveHostID string    `json:"activeHostId,omitempty"`
	LastSeenAt   time.Time `json:"lastSeenAt"`
}

// OwnershipDecision describes the deterministic Option 1 state transition for a host.
type OwnershipDecision struct {
	State        RoleState
	ActiveHostID string
	Reason       string
}

// EvaluateOwnership computes this host's Option 1 role state from peer observations with partial-partition safety:
//   - If no peers are configured -> STANDALONE.
//   - If all peers are unreachable -> OFFLINE_LOCAL (keep running locally while offline; merge on reconnect).
//   - If any reachable peer reports a strictly higher-priority host as active -> STANDBY (prevents 3-host partial partition split).
//   - If a strictly higher-priority peer is online -> STANDBY (unless currently yielding/handing back).
//   - Otherwise (all higher-priority peers are offline beyond grace, and no reachable peer sees them active) -> ACTIVE.
func EvaluateOwnership(selfHostID string, selfPriority int, peers []PeerObservation, now time.Time, failoverGrace time.Duration) OwnershipDecision {
	if len(peers) == 0 {
		return OwnershipDecision{State: RoleStandalone, ActiveHostID: selfHostID, Reason: "single_host"}
	}
	if failoverGrace <= 0 {
		failoverGrace = 25 * time.Second
	}

	prioByHost := map[string]int{selfHostID: selfPriority}
	anyPeerReachable := false
	bestHigherOnline := ""
	bestHigherPrio := selfPriority

	for _, p := range peers {
		prioByHost[p.HostID] = p.Priority
		if p.Online {
			anyPeerReachable = true
			if p.Priority < bestHigherPrio || (p.Priority == bestHigherPrio && p.HostID < selfHostID && bestHigherOnline == "") {
				bestHigherPrio = p.Priority
				bestHigherOnline = p.HostID
			}
		}
	}

	if !anyPeerReachable {
		return OwnershipDecision{State: RoleOfflineLocal, ActiveHostID: selfHostID, Reason: "all_peers_unreachable"}
	}

	// Partial-partition guard: if any reachable peer reports a higher-priority host as active,
	// respect that host even if we cannot reach it directly.
	for _, p := range peers {
		if !p.Online || p.ActiveHostID == "" || p.ActiveHostID == selfHostID {
			continue
		}
		if ap, ok := prioByHost[p.ActiveHostID]; ok && ap < selfPriority {
			if bestHigherOnline == "" || ap < bestHigherPrio {
				bestHigherPrio = ap
				bestHigherOnline = p.ActiveHostID
			}
		}
	}

	if bestHigherOnline != "" {
		return OwnershipDecision{State: RoleStandby, ActiveHostID: bestHigherOnline, Reason: "higher_priority_online"}
	}

	// Check hysteresis grace for recently-seen higher-priority peers before promoting.
	for _, p := range peers {
		if p.Priority < selfPriority && !p.LastSeenAt.IsZero() && now.Sub(p.LastSeenAt) < failoverGrace {
			return OwnershipDecision{State: RoleStandby, ActiveHostID: p.HostID, Reason: "failover_grace_wait"}
		}
	}

	return OwnershipDecision{State: RoleActive, ActiveHostID: selfHostID, Reason: "highest_online_priority"}
}

// FleetRuntime holds runtime cluster state (yield/handback/merge summary) inside the HTTP/Hub process.
type FleetRuntime struct {
	mu               sync.RWMutex
	roleState        RoleState
	activeHostID     string
	yieldedUntil     time.Time
	lastMergeSummary string
	lastMergedAt     string
}

func NewFleetRuntime(selfHostID string, hasPeers bool) *FleetRuntime {
	st := RoleStandalone
	if hasPeers {
		st = RoleActive
	}
	return &FleetRuntime{
		roleState:    st,
		activeHostID: selfHostID,
	}
}

func (f *FleetRuntime) Snapshot() (RoleState, string, string, string) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.roleState, f.activeHostID, f.lastMergeSummary, f.lastMergedAt
}

func (f *FleetRuntime) SetState(st RoleState, activeHostID string) {
	f.mu.Lock()
	f.roleState = st
	if activeHostID != "" {
		f.activeHostID = activeHostID
	}
	f.mu.Unlock()
}

func (f *FleetRuntime) RecordMerge(summary string) {
	f.mu.Lock()
	f.lastMergeSummary = summary
	f.lastMergedAt = time.Now().UTC().Format(time.RFC3339)
	f.mu.Unlock()
}
