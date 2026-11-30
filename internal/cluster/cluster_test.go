package cluster

import (
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"
)

func TestManifestHashChainAndStolenHostRejection(t *testing.T) {
	t.Parallel()
	_, rootPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, stolenHostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	m1 := ClusterManifest{
		ClusterID: "cls_1",
		Epoch:     1,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Hosts: []ManifestHost{
			{HostID: "host_macbook", Name: "MacBook Pro", Priority: 10},
			{HostID: "host_macmini", Name: "Mac mini", Priority: 20},
		},
	}
	if err := m1.SignWithRoot(rootPriv); err != nil {
		t.Fatal(err)
	}
	if err := m1.VerifyRootSignature(""); err != nil {
		t.Fatalf("m1 signature verification failed: %v", err)
	}

	h1, err := m1.Hash()
	if err != nil {
		t.Fatal(err)
	}

	// Forged update signed with a stolen host key (NOT root key) MUST be rejected.
	forged := ClusterManifest{
		ClusterID:      "cls_1",
		Epoch:          2,
		PrevHash:       h1,
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
		Hosts:          []ManifestHost{{HostID: "host_macbook", Name: "MacBook Pro", Priority: 10}},
		RevokedHostIDs: []string{"host_macmini"},
	}
	_ = forged.SignWithRoot(stolenHostPriv)
	if err := VerifyManifestUpdate(m1, forged); err == nil {
		t.Fatal("expected stolen-host forged manifest update to be rejected")
	}

	// Legitimate root-signed revocation of lost laptop MUST succeed.
	valid := ClusterManifest{
		ClusterID:      "cls_1",
		Epoch:          2,
		PrevHash:       h1,
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
		Hosts:          []ManifestHost{{HostID: "host_macmini", Name: "Mac mini", Priority: 10}},
		RevokedHostIDs: []string{"host_macbook"},
	}
	if err := valid.SignWithRoot(rootPriv); err != nil {
		t.Fatal(err)
	}
	if err := VerifyManifestUpdate(m1, valid); err != nil {
		t.Fatalf("expected valid root-signed revocation to pass, got %v", err)
	}
	if !valid.IsHostRevoked("host_macbook") {
		t.Fatal("expected host_macbook to be marked revoked")
	}
}

func TestEvaluateOwnershipPartialPartitionAndOfflineLocal(t *testing.T) {
	t.Parallel()
	now := time.Now()
	grace := 25 * time.Second

	// 1. Single host -> STANDALONE
	if d := EvaluateOwnership("h1", 10, nil, now, grace); d.State != RoleStandalone {
		t.Fatalf("single host = %+v, want standalone", d)
	}

	// 2. Airplane mode (all peers unreachable) -> OFFLINE_LOCAL
	d := EvaluateOwnership("h1", 10, []PeerObservation{
		{HostID: "h2", Priority: 20, Online: false, LastSeenAt: now.Add(-10 * time.Minute)},
	}, now, grace)
	if d.State != RoleOfflineLocal || d.ActiveHostID != "h1" {
		t.Fatalf("airplane mode = %+v, want offline_local", d)
	}

	// 3. 3-host partial partition: #3 cannot reach #1, but #2 reports activeHostId=#1 -> #3 MUST stay STANDBY!
	d = EvaluateOwnership("h3", 30, []PeerObservation{
		{HostID: "h1", Priority: 10, Online: false, LastSeenAt: now.Add(-5 * time.Minute)},
		{HostID: "h2", Priority: 20, Online: true, ActiveHostID: "h1", LastSeenAt: now},
	}, now, grace)
	if d.State != RoleStandby || d.ActiveHostID != "h1" {
		t.Fatalf("partial partition = %+v, want standby respecting h1", d)
	}

	// 4. Higher-priority peer offline < grace -> wait in STANDBY
	d = EvaluateOwnership("h2", 20, []PeerObservation{
		{HostID: "h1", Priority: 10, Online: false, LastSeenAt: now.Add(-10 * time.Second)},
		{HostID: "h3", Priority: 30, Online: true, ActiveHostID: "h2", LastSeenAt: now},
	}, now, grace)
	if d.State != RoleStandby || d.Reason != "failover_grace_wait" {
		t.Fatalf("within grace = %+v, want standby(failover_grace_wait)", d)
	}

	// 5. Higher-priority peer offline > grace -> #2 promotes to ACTIVE
	d = EvaluateOwnership("h2", 20, []PeerObservation{
		{HostID: "h1", Priority: 10, Online: false, LastSeenAt: now.Add(-60 * time.Second)},
		{HostID: "h3", Priority: 30, Online: true, ActiveHostID: "h2", LastSeenAt: now},
	}, now, grace)
	if d.State != RoleActive || d.ActiveHostID != "h2" {
		t.Fatalf("past grace = %+v, want active(h2)", d)
	}
}

func TestLoadOrCreateIdentityPersists(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "host-identity.key")
	id1, err := LoadOrCreateIdentity(p, "macbook")
	if err != nil {
		t.Fatal(err)
	}
	id2, err := LoadOrCreateIdentity(p, "macbook")
	if err != nil {
		t.Fatal(err)
	}
	if id1.PublicKeyBase64() == "" || id1.PublicKeyBase64() != id2.PublicKeyBase64() {
		t.Fatalf("expected persisted identity public key, got %q vs %q", id1.PublicKeyBase64(), id2.PublicKeyBase64())
	}
}
