package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func buildFakeBinaryTarGz(t *testing.T, ver, scriptBody string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	name := fmt.Sprintf("pebble_%s_%s_%s/pebble", ver, runtime.GOOS, runtime.GOARCH)
	data := []byte(scriptBody)
	hdr := &tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(data)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestParseSHA256SumsAndSelectAsset(t *testing.T) {
	t.Parallel()
	raw := `
# release checksums
0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  pebble_0.3.0_linux_amd64.tar.gz
fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210 *./Pebble_0.3.0_macos_universal.zip
badline
`
	sums := ParseSHA256Sums(raw)
	if len(sums) != 2 {
		t.Fatalf("expected 2 entries, got %+v", sums)
	}

	name, sha, ok := SelectAssetForTarget(sums, "v0.3.0", InstallKindBinary, "linux", "amd64")
	if !ok || name != "pebble_0.3.0_linux_amd64.tar.gz" || sha != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected binary match: name=%q sha=%q ok=%v", name, sha, ok)
	}

	// macOS arm64 should fall back to universal zip when arch-specific zip is absent.
	appName, appSHA, ok := SelectAssetForTarget(sums, "0.3.0", InstallKindMacOSApp, "darwin", "arm64")
	if !ok || appName != "Pebble_0.3.0_macos_universal.zip" || appSHA != "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210" {
		t.Fatalf("unexpected macOS fallback match: name=%q sha=%q ok=%v", appName, appSHA, ok)
	}
}

func TestDetectInstallTarget(t *testing.T) {
	// Default go test binary should report dev_build when not overridden.
	t.Setenv("PEBBLE_SELF_UPDATE_TARGET", "")
	dev := DetectInstallTarget("")
	if dev.Supported || dev.Reason != ReasonDevBuild {
		t.Fatalf("expected dev_build for go test binary, got %+v", dev)
	}

	// Writable standalone binary.
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "pebble")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := detectInstallTargetFor(bin, "linux")
	if !got.Supported || got.Kind != InstallKindBinary || got.Path != bin {
		t.Fatalf("expected writable binary target, got %+v", got)
	}

	// Writable macOS .app bundle detected from bundled sidecar binary.
	appBinDir := filepath.Join(tmp, "Pebble.app", "Contents", "Resources", "bin")
	if err := os.MkdirAll(appBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	appBin := filepath.Join(appBinDir, "pebble")
	if err := os.WriteFile(appBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	appTarget := detectInstallTargetFor(appBin, "darwin")
	wantApp := filepath.Join(tmp, "Pebble.app")
	if !appTarget.Supported || appTarget.Kind != InstallKindMacOSApp || appTarget.Path != wantApp {
		t.Fatalf("expected writable macOS app target %s, got %+v", wantApp, appTarget)
	}
}

func TestManagerApplyBinaryWithGracefulDrain(t *testing.T) {
	tmp := t.TempDir()
	targetBin := filepath.Join(tmp, "pebble")
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\necho '{\"version\":\"0.1.0\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	newScript := "#!/bin/sh\necho '{\"version\":\"0.2.0\"}'\n"
	archiveBytes, archiveSHA := buildFakeBinaryTarGz(t, "0.2.0", newScript)
	assetName := fmt.Sprintf("pebble_0.2.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	sumsBody := fmt.Sprintf("%s  %s\n", archiveSHA, assetName)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jarvisluk/pebble/releases/download/v0.2.0/SHA256SUMS.txt":
			_, _ = w.Write([]byte(sumsBody))
		case "/jarvisluk/pebble/releases/download/v0.2.0/" + assetName:
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(archiveBytes)))
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drainStarted := make(chan struct{})
	releaseDrain := make(chan struct{})
	restartCh := make(chan RestartRequest, 1)

	var statesMu sync.Mutex
	var states []string
	var drainEvents []DrainStatus

	mgr := NewManager(Options{
		StateDir:          filepath.Join(tmp, "state"),
		CurrentVersion:    "0.1.0",
		WebBase:           srv.URL,
		InstallTargetPath: targetBin,
		RestartGrace:      time.Millisecond,
		Drain: &DrainHooks{
			BeginDrain: func(reason string) DrainStatus {
				close(drainStarted)
				return DrainStatus{ActiveTurns: 1, PendingInputs: 1}
			},
			EndDrain: func() {},
			WaitDrained: func(ctx context.Context, onChange func(DrainStatus)) error {
				onChange(DrainStatus{ActiveTurns: 1, PendingInputs: 1})
				select {
				case <-releaseDrain:
					onChange(DrainStatus{ActiveTurns: 0, PendingInputs: 0})
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		},
		OnRestart: func(req RestartRequest) {
			restartCh <- req
		},
		OnChange: func(st Status) {
			statesMu.Lock()
			states = append(states, st.State)
			if st.Drain != nil {
				drainEvents = append(drainEvents, *st.Drain)
			}
			statesMu.Unlock()
		},
	})

	st, err := mgr.StartApply(context.Background(), ApplyOptions{Version: "0.2.0"})
	if err != nil {
		t.Fatalf("StartApply: %v", err)
	}
	if st.State != StateDownloading {
		t.Fatalf("expected initial state downloading, got %+v", st)
	}

	// Wait until download & verification complete and Hub enters drain mode.
	select {
	case <-drainStarted:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for drain stage; status=%+v", mgr.Status())
	}

	// Target binary must NOT be swapped while draining!
	rawBefore, err := os.ReadFile(targetBin)
	if err != nil || !strings.Contains(string(rawBefore), "0.1.0") {
		t.Fatalf("target binary changed prematurely during drain: %q err=%v", string(rawBefore), err)
	}

	// Release active turn so drain finishes cleanly.
	close(releaseDrain)

	var req RestartRequest
	select {
	case req = <-restartCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for OnRestart; status=%+v", mgr.Status())
	}

	if req.Kind != InstallKindBinary || req.NewVersion != "0.2.0" || req.TargetPath != targetBin || req.Exec == nil {
		t.Fatalf("unexpected restart request: %+v", req)
	}

	// Target binary on disk must now be atomically replaced with 0.2.0.
	rawAfter, err := os.ReadFile(targetBin)
	if err != nil || !strings.Contains(string(rawAfter), "0.2.0") {
		t.Fatalf("expected replaced binary 0.2.0, got %q err=%v", string(rawAfter), err)
	}

	statesMu.Lock()
	defer statesMu.Unlock()
	joined := strings.Join(states, ",")
	for _, want := range []string{StateDownloading, StateVerifying, StateDraining, StateRestarting} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected state %q in transitions %v", want, states)
		}
	}
	if len(drainEvents) == 0 || drainEvents[0].ActiveTurns != 1 {
		t.Fatalf("expected drain status events with activeTurns=1, got %+v", drainEvents)
	}
}

func TestManagerApplyChecksumMismatchNeverDrains(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	targetBin := filepath.Join(tmp, "pebble")
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\necho '{\"version\":\"0.1.0\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	archiveBytes, _ := buildFakeBinaryTarGz(t, "0.2.0", "#!/bin/sh\necho '{\"version\":\"0.2.0\"}'\n")
	assetName := fmt.Sprintf("pebble_0.2.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	badSHA := strings.Repeat("a", 64)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jarvisluk/pebble/releases/download/v0.2.0/SHA256SUMS.txt":
			_, _ = w.Write([]byte(fmt.Sprintf("%s  %s\n", badSHA, assetName)))
		case "/jarvisluk/pebble/releases/download/v0.2.0/" + assetName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var drainCalled atomic.Bool
	mgr := NewManager(Options{
		StateDir:          filepath.Join(tmp, "state"),
		CurrentVersion:    "0.1.0",
		WebBase:           srv.URL,
		InstallTargetPath: targetBin,
		Drain: &DrainHooks{
			BeginDrain: func(string) DrainStatus {
				drainCalled.Store(true)
				return DrainStatus{}
			},
		},
	})

	st, err := mgr.ApplySync(context.Background(), ApplyOptions{Version: "0.2.0"})
	if err == nil || ErrorCodeOf(err) != ErrCodeChecksumMismatch || st.ErrorCode != ErrCodeChecksumMismatch {
		t.Fatalf("expected checksum_mismatch error, got st=%+v err=%v", st, err)
	}
	if drainCalled.Load() {
		t.Fatal("BeginDrain must NOT be called when checksum verification fails")
	}
	raw, _ := os.ReadFile(targetBin)
	if !strings.Contains(string(raw), "0.1.0") {
		t.Fatalf("target binary must remain untouched on checksum failure")
	}
}

func TestManagerCancelDuringDrainRestoresHub(t *testing.T) {
	tmp := t.TempDir()
	targetBin := filepath.Join(tmp, "pebble")
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\necho '{\"version\":\"0.1.0\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	archiveBytes, archiveSHA := buildFakeBinaryTarGz(t, "0.2.0", "#!/bin/sh\necho '{\"version\":\"0.2.0\"}'\n")
	assetName := fmt.Sprintf("pebble_0.2.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jarvisluk/pebble/releases/download/v0.2.0/SHA256SUMS.txt":
			_, _ = w.Write([]byte(fmt.Sprintf("%s  %s\n", archiveSHA, assetName)))
		case "/jarvisluk/pebble/releases/download/v0.2.0/" + assetName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	inDrain := make(chan struct{})
	var endDrainCalled atomic.Bool
	mgr := NewManager(Options{
		StateDir:          filepath.Join(tmp, "state"),
		CurrentVersion:    "0.1.0",
		WebBase:           srv.URL,
		InstallTargetPath: targetBin,
		Drain: &DrainHooks{
			BeginDrain: func(string) DrainStatus {
				close(inDrain)
				return DrainStatus{ActiveTasks: 2}
			},
			EndDrain: func() {
				endDrainCalled.Store(true)
			},
			WaitDrained: func(ctx context.Context, onChange func(DrainStatus)) error {
				<-ctx.Done()
				return ctx.Err()
			},
		},
	})
	mgr.mu.Lock()
	mgr.latest = &ReleaseInfo{Version: "0.2.0", Tag: "v0.2.0", URL: srv.URL + "/releases/tag/v0.2.0"}
	mgr.state = StateAvailable
	mgr.mu.Unlock()

	if _, err := mgr.StartApply(context.Background(), ApplyOptions{}); err != nil {
		t.Fatalf("StartApply: %v", err)
	}
	select {
	case <-inDrain:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for draining state")
	}

	st, err := mgr.CancelApply()
	if err != nil {
		t.Fatalf("CancelApply: %v", err)
	}
	if !endDrainCalled.Load() {
		t.Fatal("expected EndDrain to be called when update is cancelled")
	}
	if st.State != StateAvailable || st.Drain != nil {
		t.Fatalf("expected restored available state after cancel, got %+v", st)
	}
	raw, _ := os.ReadFile(targetBin)
	if !strings.Contains(string(raw), "0.1.0") {
		t.Fatalf("target binary must remain 0.1.0 after cancellation")
	}
	// Staged temporary files must be cleaned up.
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pebble-update-") {
			t.Fatalf("leaked staged temp file: %s", e.Name())
		}
	}
}

func TestApplyAppSwapHelperAtomicSwap(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	targetApp := filepath.Join(tmp, "Pebble.app")
	stageDir := filepath.Join(tmp, ".pebble-app-update-test")
	stagedApp := filepath.Join(stageDir, "Pebble.app")

	if err := os.MkdirAll(filepath.Join(targetApp, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetApp, "Contents", "ver.txt"), []byte("0.1.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stagedApp, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagedApp, "Contents", "ver.txt"), []byte("0.2.0"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ApplyAppSwapHelper(AppSwapHelperOptions{
		TargetApp: targetApp,
		StagedApp: stagedApp,
		StageDir:  stageDir,
		Relaunch:  false,
	}); err != nil {
		t.Fatalf("ApplyAppSwapHelper: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(targetApp, "Contents", "ver.txt"))
	if err != nil || string(got) != "0.2.0" {
		t.Fatalf("expected swapped app version 0.2.0, got %q err=%v", string(got), err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("expected stageDir to be cleaned up")
	}
	if _, err := os.Stat(targetApp + ".prev"); !os.IsNotExist(err) {
		t.Fatalf("expected backup app to be cleaned up")
	}
}

func TestApplyLocalBinaryWithIdleWaitAndSupersede(t *testing.T) {
	tmp := t.TempDir()
	targetBin := filepath.Join(tmp, "pebble")
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\",\"commit\":\"old0000\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage1 := filepath.Join(tmp, "build1-pebble")
	if err := os.WriteFile(stage1, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\",\"commit\":\"abc1234\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage2 := filepath.Join(tmp, "build2-pebble")
	if err := os.WriteFile(stage2, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\",\"commit\":\"def5678\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	badBin := filepath.Join(tmp, "broken-pebble")
	if err := os.WriteFile(badBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	releaseIdle := make(chan struct{})
	var waitIdleCalls atomic.Int32
	var beginDrainCalls atomic.Int32
	restartCh := make(chan RestartRequest, 1)

	mgr := NewManager(Options{
		StateDir:          filepath.Join(tmp, "state"),
		CurrentVersion:    "0.4.5",
		InstallTargetPath: targetBin,
		RestartGrace:      time.Millisecond,
		Drain: &DrainHooks{
			WaitIdle: func(ctx context.Context, quiet time.Duration, onChange func(DrainStatus)) error {
				call := waitIdleCalls.Add(1)
				if onChange != nil {
					onChange(DrainStatus{ActiveTurns: 1})
				}
				if call == 1 {
					<-ctx.Done()
					return ctx.Err()
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-releaseIdle:
					return nil
				}
			},
			BeginDrain: func(string) DrainStatus {
				beginDrainCalls.Add(1)
				return DrainStatus{}
			},
			WaitDrained: func(context.Context, func(DrainStatus)) error { return nil },
		},
		OnRestart: func(req RestartRequest) {
			restartCh <- req
		},
	})

	// Reject using the running target binary itself as localPath.
	if _, err := mgr.StartApply(context.Background(), ApplyOptions{LocalPath: targetBin, IdleSeconds: 10}); err == nil || ErrorCodeOf(err) != ErrCodeInvalidLocalArtifact {
		t.Fatalf("expected invalid_local_artifact for self-target path, got err=%v", err)
	}

	// Arm first valid local build with idle wait.
	st1, err := mgr.StartApply(context.Background(), ApplyOptions{LocalPath: stage1, IdleSeconds: 30})
	if err != nil {
		t.Fatalf("StartApply stage1: %v", err)
	}
	if st1.State != StateWaitingIdle || !st1.LocalSource || st1.TargetVersion != "0.4.5+abc1234" {
		t.Fatalf("unexpected stage1 status: %+v", st1)
	}
	if st1.Drain == nil || st1.Drain.IdleSeconds != 30 {
		t.Fatalf("expected IdleSeconds=30 in status, got %+v", st1.Drain)
	}
	if beginDrainCalls.Load() != 0 {
		t.Fatal("BeginDrain must not be called while waiting for idle")
	}

	// Broken replacement must fail synchronously AND leave the previously armed stage1 intact.
	if _, err := mgr.StartApply(context.Background(), ApplyOptions{LocalPath: badBin, IdleSeconds: 30}); err == nil || ErrorCodeOf(err) != ErrCodeVerifyFailed {
		t.Fatalf("expected verify_failed for broken local binary, got err=%v", err)
	}
	if cur := mgr.Status(); cur.State != StateWaitingIdle || cur.TargetVersion != "0.4.5+abc1234" {
		t.Fatalf("broken local build must not disturb existing armed update, got %+v", cur)
	}

	// Valid newer local build must cleanly supersede stage1.
	st2, err := mgr.StartApply(context.Background(), ApplyOptions{LocalPath: stage2, IdleSeconds: 15})
	if err != nil {
		t.Fatalf("StartApply stage2 supersede: %v", err)
	}
	if st2.State != StateWaitingIdle || st2.TargetVersion != "0.4.5+def5678" || st2.Drain == nil || st2.Drain.IdleSeconds != 15 {
		t.Fatalf("unexpected superseded status: %+v", st2)
	}

	// Release idle wait and verify atomic swap + restart handoff.
	close(releaseIdle)
	select {
	case req := <-restartCh:
		if req.NewVersion != "0.4.5+def5678" {
			t.Fatalf("expected superseded target version 0.4.5+def5678, got %+v", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for restart after idle release")
	}

	raw, err := os.ReadFile(targetBin)
	if err != nil || !strings.Contains(string(raw), "def5678") {
		t.Fatalf("expected target binary swapped to stage2 (def5678), got %q err=%v", string(raw), err)
	}
	if beginDrainCalls.Load() != 1 {
		t.Fatalf("expected BeginDrain called once after idle wait, got %d", beginDrainCalls.Load())
	}
}

func TestApplyLocalMacOSAppStagingAndSwap(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macos_app install target detection is darwin-only")
	}
	tmp := t.TempDir()
	targetApp := filepath.Join(tmp, "Pebble.app")
	targetBin := filepath.Join(targetApp, "Contents", "Resources", "bin", "pebble")
	if err := os.MkdirAll(filepath.Dir(targetBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\",\"commit\":\"old111\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	stagedSrc := filepath.Join(tmp, "build-stage", "Pebble.app")
	stagedSrcBin := filepath.Join(stagedSrc, "Contents", "Resources", "bin", "pebble")
	if err := os.MkdirAll(filepath.Dir(stagedSrcBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagedSrcBin, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\",\"commit\":\"new222\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(Options{
		StateDir:           filepath.Join(tmp, "state"),
		CurrentVersion:     "0.4.5",
		InstallTargetPath:  targetBin,
		SkipCodesignVerify: true,
	})

	// Reject swapping an app onto itself.
	if _, err := mgr.StartApply(context.Background(), ApplyOptions{LocalPath: targetApp, NoRestart: true}); err == nil || ErrorCodeOf(err) != ErrCodeInvalidLocalArtifact {
		t.Fatalf("expected invalid_local_artifact for self-target app, got err=%v", err)
	}

	st, err := mgr.ApplySync(context.Background(), ApplyOptions{LocalPath: stagedSrc, NoRestart: true})
	if err != nil {
		t.Fatalf("ApplySync local macOS app: %v", err)
	}
	if st.State != StateUpToDate {
		t.Fatalf("expected up_to_date after NoRestart swap, got %+v", st)
	}
	got, err := os.ReadFile(targetBin)
	if err != nil || !strings.Contains(string(got), "new222") {
		t.Fatalf("expected swapped app binary to contain new222, got %q err=%v", string(got), err)
	}
}

func TestApplyWaitingIdleCancelCleansUpStagedFile(t *testing.T) {
	tmp := t.TempDir()
	targetBin := filepath.Join(tmp, "pebble")
	if err := os.WriteFile(targetBin, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stageBin := filepath.Join(tmp, "staged-pebble")
	if err := os.WriteFile(stageBin, []byte("#!/bin/sh\necho '{\"version\":\"0.4.5\",\"commit\":\"cafebabe\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(Options{
		StateDir:          filepath.Join(tmp, "state"),
		CurrentVersion:    "0.4.5",
		InstallTargetPath: targetBin,
		Drain: &DrainHooks{
			WaitIdle: func(ctx context.Context, _ time.Duration, _ func(DrainStatus)) error {
				<-ctx.Done()
				return ctx.Err()
			},
			BeginDrain: func(string) DrainStatus { return DrainStatus{} },
		},
	})

	st, err := mgr.StartApply(context.Background(), ApplyOptions{LocalPath: stageBin, IdleSeconds: 60})
	if err != nil || st.State != StateWaitingIdle {
		t.Fatalf("expected waiting_idle, got st=%+v err=%v", st, err)
	}

	cancelled, err := mgr.CancelApply()
	if err != nil {
		t.Fatalf("CancelApply: %v", err)
	}
	if cancelled.State != StateIdle || cancelled.LocalSource || cancelled.Drain != nil {
		t.Fatalf("expected clean idle status after cancel, got %+v", cancelled)
	}
	entries, _ := os.ReadDir(tmp)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".pebble-update-") {
			t.Fatalf("leaked staged temp file after waiting_idle cancel: %s", e.Name())
		}
	}
}

func TestExtractBinaryFromTarGzRejectsUnsafePathAndMissingBinary(t *testing.T) {
	tmp := t.TempDir()

	writeTar := func(name string, entryName string, body []byte) string {
		p := filepath.Join(tmp, name)
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		if err := tw.WriteHeader(&tar.Header{Name: entryName, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	evilArchive := writeTar("evil.tar.gz", "../pebble", []byte("evil"))
	if _, err := extractBinaryFromTarGz(evilArchive, tmp); err == nil || ErrorCodeOf(err) != ErrCodeVerifyFailed {
		t.Fatalf("expected verify_failed for unsafe archive path, got %v", err)
	}

	missingArchive := writeTar("missing.tar.gz", "other-file", []byte("data"))
	if _, err := extractBinaryFromTarGz(missingArchive, tmp); err == nil || ErrorCodeOf(err) != ErrCodeVerifyFailed {
		t.Fatalf("expected verify_failed when pebble binary is absent, got %v", err)
	}
}

func TestStreamURLToFileMapsRateLimitAndSizeErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/429":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/big":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 256))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := &Checker{CurrentVersion: "0.1.0", HTTPClient: srv.Client()}
	tmp := t.TempDir()

	if _, status, err := c.streamURLToFile(context.Background(), srv.Client(), srv.URL+"/429", "", "", filepath.Join(tmp, "a"), 1024, nil); status != http.StatusTooManyRequests || ErrorCodeOf(err) != ErrCodeRateLimited {
		t.Fatalf("expected rate_limited (429), got status=%d err=%v", status, err)
	}
	if _, _, err := c.streamURLToFile(context.Background(), srv.Client(), srv.URL+"/big", "", "", filepath.Join(tmp, "b"), 64, nil); ErrorCodeOf(err) != ErrCodeVerifyFailed {
		t.Fatalf("expected verify_failed on maxBytes exceeded, got err=%v", err)
	}
}
