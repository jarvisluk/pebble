package desktop

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestEnginePoolPeekSlotAndNilSafety(t *testing.T) {
	t.Parallel()

	// Nil pool methods must be safe.
	var nilPool *EnginePool
	if nilPool.Default() != nil || nilPool.VirtualSupported() || nilPool.PeekSlot("a") != nil || nilPool.SlotEnv("a") != nil || nilPool.ListSlots() != nil {
		t.Fatal("expected nil EnginePool accessors to return zero values")
	}
	if _, err := nilPool.ForSlot("a"); err == nil {
		t.Fatal("expected error from nilPool.ForSlot")
	}
	nilPool.SetHasTakeover(nil)
	nilPool.RemoveSlot("a")
	nilPool.Close()

	var factoryCalls atomic.Int32
	pool := NewEnginePoolWithFactory(VirtualConfig{}, func() virtualBackend {
		factoryCalls.Add(1)
		return &mockVirtualBackend{
			probe: ProbeInfo{
				VirtualSupported: true,
				VirtualReady:     true,
			},
		}
	})
	defer pool.Close()

	// 1 factory call for defaultEng.
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("initial factory calls = %d, want 1", got)
	}

	// PeekSlot for empty string returns Default() without allocating.
	if pool.PeekSlot("") != pool.Default() {
		t.Fatal("PeekSlot(\"\") should return Default()")
	}

	// PeekSlot for nonexistent slots must return nil and must NOT allocate engines or goroutines.
	for _, slot := range []string{"nonexistent", "bot-1", "bad/slot"} {
		if got := pool.PeekSlot(slot); got != nil {
			t.Fatalf("PeekSlot(%q) = %v, want nil", slot, got)
		}
	}
	if got := factoryCalls.Load(); got != 1 {
		t.Fatalf("PeekSlot triggered backend factory (%d calls)", got)
	}
	if slots := pool.ListSlots(); len(slots) != 0 {
		t.Fatalf("expected 0 slots after PeekSlot, got %+v", slots)
	}

	// After ForSlot creates a slot, PeekSlot returns that exact engine.
	eng, err := pool.ForSlot("worker_1")
	if err != nil {
		t.Fatalf("ForSlot(worker_1): %v", err)
	}
	if pool.PeekSlot("worker_1") != eng {
		t.Fatal("PeekSlot should return the existing slot engine")
	}
}

func TestEnginePoolSlotValidationCapAndClose(t *testing.T) {
	t.Parallel()

	pool := NewEnginePoolWithFactory(VirtualConfig{}, func() virtualBackend {
		return &mockVirtualBackend{
			probe: ProbeInfo{
				VirtualSupported: true,
				VirtualReady:     true,
			},
		}
	})
	pool.maxSlots = 3
	defer pool.Close()

	// Invalid slot names must be rejected before allocating.
	invalidNames := []string{
		"../escape",
		"bad slot",
		"a/b",
		"a:b",
		"slot$1",
		strings.Repeat("a", 65),
	}
	for _, bad := range invalidNames {
		if _, err := pool.ForSlot(bad); err == nil {
			t.Errorf("ForSlot(%q) succeeded, expected validation error", bad)
		}
	}

	// Fill up to maxSlots = 3.
	e1, err := pool.ForSlot("slot-1")
	if err != nil {
		t.Fatalf("ForSlot(slot-1): %v", err)
	}
	if _, err := pool.ForSlot("slot-2"); err != nil {
		t.Fatalf("ForSlot(slot-2): %v", err)
	}
	if _, err := pool.ForSlot("slot-3"); err != nil {
		t.Fatalf("ForSlot(slot-3): %v", err)
	}

	// Re-fetching an existing slot succeeds even at capacity.
	again, err := pool.ForSlot("slot-1")
	if err != nil || again != e1 {
		t.Fatalf("expected existing slot-1 at cap, got (%v, %v)", again, err)
	}

	// Creating a 4th distinct slot must fail with ErrMaxVirtualSlots.
	if _, err := pool.ForSlot("slot-4"); !errors.Is(err, ErrMaxVirtualSlots) {
		t.Fatalf("ForSlot(slot-4) err = %v, want ErrMaxVirtualSlots", err)
	}

	// Removing one slot frees capacity for a new slot.
	pool.RemoveSlot("slot-2")
	if pool.PeekSlot("slot-2") != nil {
		t.Fatal("expected slot-2 removed")
	}
	if _, err := pool.ForSlot("slot-4"); err != nil {
		t.Fatalf("ForSlot(slot-4) after RemoveSlot: %v", err)
	}

	// Closing the pool rejects subsequent new slots.
	pool.Close()
	if _, err := pool.ForSlot("slot-5"); err == nil {
		t.Fatal("expected error from ForSlot after Close")
	}
}

func TestEnginePoolConcurrentCapEnforcement(t *testing.T) {
	t.Parallel()

	pool := NewEnginePoolWithFactory(VirtualConfig{}, func() virtualBackend {
		return &mockVirtualBackend{
			probe: ProbeInfo{
				VirtualSupported: true,
				VirtualReady:     true,
			},
		}
	})
	pool.maxSlots = 4
	defer pool.Close()

	pool.SetHasTakeover(func(target string) bool { return false })

	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			slot := fmt.Sprintf("s-%d", idx)
			if _, err := pool.ForSlot(slot); err == nil {
				okCount.Add(1)
			}
			_ = pool.PeekSlot(slot)
			_ = pool.ListSlots()
		}(i)
	}
	wg.Wait()

	if got := len(pool.ListSlots()); got != 4 {
		t.Fatalf("expected exactly 4 active slots at cap, got %d", got)
	}
	if got := okCount.Load(); got != 4 {
		t.Fatalf("expected exactly 4 successful unique slot creations, got %d", got)
	}
}
