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
	HostID           string    `json:"hostId"`
	Priority         int       `json:"priority"`
	Online           bool      `json:"online"`
	RoleState        RoleState `json:"roleState,omitempty"`
	ActiveHostID     string    `json:"activeHostId,omitempty"`
	ActiveHostOnline bool      `json:"activeHostOnline,omitempty"`
	LastSeenAt       time.Time `json:"lastSeenAt"`
}

// OwnershipDecision describes the deterministic Option 1 state transition for a host.
type OwnershipDecision struct {
	State        RoleState
	ActiveHostID string
	Reason       string
}

// higherPriorityThan defines the strict total order over cluster hosts:
// smaller Priority wins, and equal priorities are deterministically broken by smaller HostID.
func higherPriorityThan(prioA int, idA string, prioB int, idB string) bool {
	if prioA != prioB {
		return prioA < prioB
	}
	return idA < idB
}

// EvaluateOwnership computes this host's Option 1 role state from peer observations with partial-partition safety:
//   - If no peers are configured -> STANDALONE.
//   - If all peers are unreachable -> OFFLINE_LOCAL (keep running locally while offline; merge on reconnect).
//   - If a strictly higher-priority peer (under (Priority, HostID)) is online -> STANDBY.
//   - If any reachable peer reports RoleActive (or directly observes ActiveHostID online) for a higher-priority host -> STANDBY
//     (prevents 3-host partial-partition split-brain while breaking cyclic standby deadlocks).
//   - Otherwise (all higher-priority peers are offline beyond grace, and no reachable peer confirms them active) -> ACTIVE.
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
	bestHigherPrio := 0

	for _, p := range peers {
		prioByHost[p.HostID] = p.Priority
		if p.Online {
			anyPeerReachable = true
			if higherPriorityThan(p.Priority, p.HostID, selfPriority, selfHostID) {
				if bestHigherOnline == "" || higherPriorityThan(p.Priority, p.HostID, bestHigherPrio, bestHigherOnline) {
					bestHigherPrio = p.Priority
					bestHigherOnline = p.HostID
				}
			}
		}
	}

	if !anyPeerReachable {
		return OwnershipDecision{State: RoleOfflineLocal, ActiveHostID: selfHostID, Reason: "all_peers_unreachable"}
	}

	// Partial-partition guard: honor a reachable peer's ActiveHostID ONLY when that peer
	// is directly observed online AND either reports RoleActive itself or directly observes
	// ActiveHostID online (never honor standby-echoed rumors, which deadlock 3-host failovers).
	for _, p := range peers {
		if !p.Online || p.ActiveHostID == "" || p.ActiveHostID == selfHostID {
			continue
		}
		if p.RoleState != RoleActive && !p.ActiveHostOnline {
			continue
		}
		if ap, ok := prioByHost[p.ActiveHostID]; ok && higherPriorityThan(ap, p.ActiveHostID, selfPriority, selfHostID) {
			if bestHigherOnline == "" || higherPriorityThan(ap, p.ActiveHostID, bestHigherPrio, bestHigherOnline) {
				bestHigherPrio = ap
				bestHigherOnline = p.ActiveHostID
			}
		}
	}

	if bestHigherOnline != "" {
		return OwnershipDecision{State: RoleStandby, ActiveHostID: bestHigherOnline, Reason: "higher_priority_online"}
	}

	// Check hysteresis grace for recently-seen higher-priority peers before promoting.
	bestGraceHost := ""
	bestGracePrio := 0
	for _, p := range peers {
		if !p.Online && higherPriorityThan(p.Priority, p.HostID, selfPriority, selfHostID) && !p.LastSeenAt.IsZero() && now.Sub(p.LastSeenAt) < failoverGrace {
			if bestGraceHost == "" || higherPriorityThan(p.Priority, p.HostID, bestGracePrio, bestGraceHost) {
				bestGraceHost = p.HostID
				bestGracePrio = p.Priority
			}
		}
	}
	if bestGraceHost != "" {
		return OwnershipDecision{State: RoleStandby, ActiveHostID: bestGraceHost, Reason: "failover_grace_wait"}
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
	if st != RoleHandingBack {
		f.yieldedUntil = time.Time{}
	}
	f.mu.Unlock()
}

// Yield temporarily transitions this host into RoleHandingBack for duration so a peer can take over.
func (f *FleetRuntime) Yield(duration time.Duration, now time.Time) {
	if duration <= 0 {
		duration = 30 * time.Second
	}
	if now.IsZero() {
		now = time.Now()
	}
	f.mu.Lock()
	f.roleState = RoleHandingBack
	f.yieldedUntil = now.Add(duration)
	f.mu.Unlock()
}

// Evaluate recomputes ownership using EvaluateOwnership while respecting active Yield windows.
func (f *FleetRuntime) Evaluate(selfHostID string, selfPriority int, peers []PeerObservation, now time.Time, failoverGrace time.Duration) OwnershipDecision {
	if now.IsZero() {
		now = time.Now()
	}
	decision := EvaluateOwnership(selfHostID, selfPriority, peers, now, failoverGrace)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.roleState == RoleHandingBack && !f.yieldedUntil.IsZero() && now.Before(f.yieldedUntil) {
		if decision.State == RoleActive {
			// Still within yield window; remain handing_back until a peer claims active or window expires.
			return OwnershipDecision{State: RoleHandingBack, ActiveHostID: f.activeHostID, Reason: "yield_window"}
		}
		f.yieldedUntil = time.Time{}
	} else if f.roleState == RoleHandingBack && !f.yieldedUntil.IsZero() && !now.Before(f.yieldedUntil) {
		f.yieldedUntil = time.Time{}
	}
	f.roleState = decision.State
	if decision.ActiveHostID != "" {
		f.activeHostID = decision.ActiveHostID
	}
	return decision
}

func (f *FleetRuntime) RecordMerge(summary string) {
	f.mu.Lock()
	f.lastMergeSummary = summary
	f.lastMergedAt = time.Now().UTC().Format(time.RFC3339)
	f.mu.Unlock()
}
