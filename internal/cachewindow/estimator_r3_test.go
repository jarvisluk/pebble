package cachewindow

import (
	"testing"
	"time"
)

func TestComputeUpperBoundDuplicateIdleSecCrossesThreshold(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// Two decayed MISSes at the exact same IdleSec=300 each have weight ~0.10 (< minSupportWeight=0.15),
	// so their combined weight ~0.20 crosses minSupportWeight at IdleSec=300.
	// A later MISS at IdleSec=600 must NOT shadow IdleSec=300.
	ageFor010 := time.Duration(float64(passiveHalfLife) * 3.32) // 0.5^3.32 ≈ 0.100
	obs := []Observation{
		{Source: SourcePassive, IdleSec: 60, Hit: true, ObservedAt: now},
		{Source: SourcePassive, IdleSec: 300, Hit: false, ObservedAt: now.Add(-ageFor010)},
		{Source: SourcePassive, IdleSec: 300, Hit: false, ObservedAt: now.Add(-ageFor010).Add(time.Second)},
		{Source: SourcePassive, IdleSec: 600, Hit: false, ObservedAt: now},
	}

	p := RecomputeProfile(obs, now)
	if p.LowerBoundSec != 60 {
		t.Fatalf("LowerBoundSec = %d, want 60", p.LowerBoundSec)
	}
	if p.UpperBoundSec != 300 {
		t.Fatalf("UpperBoundSec = %d, want 300 (duplicate IdleSec MISSes must trigger threshold)", p.UpperBoundSec)
	}
}

func TestDecayedZeroWeightsAndStaleProbeSmokeMiss(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// Extreme age where exponential decay underflows float64 weights to 0.0.
	ancient := now.Add(-50000 * 24 * time.Hour)
	obs := []Observation{
		{Source: SourcePassive, IdleSec: 120, Hit: true, ObservedAt: ancient},
		{Source: SourcePassive, IdleSec: 600, Hit: false, ObservedAt: ancient},
	}
	p := RecomputeProfile(obs, now)
	if p.LowerBoundSec != 0 {
		t.Fatalf("LowerBoundSec = %d, want 0 when all hit weights underflow to 0", p.LowerBoundSec)
	}
	if p.UpperBoundSec != 0 {
		t.Fatalf("UpperBoundSec = %d, want 0 when all miss weights underflow to 0", p.UpperBoundSec)
	}

	// An ancient probe smoke-miss whose weight has decayed below minSupportWeight
	// must NOT permanently lock the profile into StatusUnsupported.
	staleProbeAt := now.Add(-150 * 24 * time.Hour) // 2.0 * 0.5^(150/30) = 0.0625 < 0.15
	pStale := RecomputeProfile([]Observation{
		{Source: SourceProbe, IdleSec: 5, Hit: false, ObservedAt: staleProbeAt},
	}, now)
	if pStale.Status == StatusUnsupported {
		t.Fatalf("expected decayed probe smoke miss to expire, got status=%q", pStale.Status)
	}

	// A fresh probe smoke-miss still reports StatusUnsupported.
	pFresh := RecomputeProfile([]Observation{
		{Source: SourceProbe, IdleSec: 5, Hit: false, ObservedAt: now},
	}, now)
	if pFresh.Status != StatusUnsupported {
		t.Fatalf("expected fresh probe smoke miss -> StatusUnsupported, got %q", pFresh.Status)
	}
}
