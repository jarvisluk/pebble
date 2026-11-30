package memory

import (
	"archive/tar"
	"bot-hub/internal/state"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func buildFakeLlamaServerScript() []byte {
	return []byte(`#!/usr/bin/env python3
import http.server, json, os, sys

port = 0
args = sys.argv[1:]
for i, a in enumerate(args):
    if a == "--port" and i + 1 < len(args):
        port = int(args[i + 1])

args_log = os.environ.get("FAKE_LLAMA_ARGS_FILE")
if args_log:
    with open(args_log, "w") as f:
        f.write("\n".join(args))

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        pass
    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"status":"ok"}')
            return
        self.send_response(404)
        self.end_headers()
    def do_POST(self):
        if self.path == "/v1/embeddings":
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length)
            req = json.loads(raw.decode("utf-8"))
            inputs = req.get("input", [])
            if isinstance(inputs, str):
                inputs = [inputs]
            data = []
            for idx, txt in enumerate(inputs):
                low = txt.lower()
                vec = [
                    1.0 if ("quantum" in low or "physics" in low) else 0.1,
                    1.0 if ("recipe" in low or "pasta" in low) else 0.1,
                    0.5,
                    0.25,
                ]
                data.append({"object": "embedding", "index": idx, "embedding": vec})
            body = json.dumps({"object": "list", "data": data}).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        self.send_response(404)
        self.end_headers()

http.server.HTTPServer(("127.0.0.1", port), Handler).serve_forever()
`)
}

func makeFakeRuntimeTarGz(t *testing.T, script []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	entries := []struct {
		name string
		body []byte
		mode int64
	}{
		{"llama-" + LlamaCppReleaseTag + "/llama-server", script, 0o755},
		{"llama-" + LlamaCppReleaseTag + "/libggml.dylib", []byte("fake-dylib"), 0o644},
		{"../../evil-traversal.dylib", []byte("must-be-ignored"), 0o644},
		{"llama-" + LlamaCppReleaseTag + "/README.md", []byte("ignored-doc"), 0o644},
	}
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Name:     e.name,
			Size:     int64(len(e.body)),
			Mode:     e.mode,
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLocalLlamaInstallLazyStartEmbedIdleUnloadAndUninstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("python3 shebang fake llama-server test is unix-only")
	}

	root := t.TempDir()
	wsDir := filepath.Join(root, "workspaces")
	embedDir := filepath.Join(root, "local-embed")
	argsFile := filepath.Join(root, "llama-args.txt")
	t.Setenv("FAKE_LLAMA_ARGS_FILE", argsFile)

	archiveBytes := makeFakeRuntimeTarGz(t, buildFakeLlamaServerScript())
	modelBytes := []byte("GGUF-fake-qwen3-weights-content")
	var primaryHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/runtime.tar.gz":
			_, _ = w.Write(archiveBytes)
		case "/model-primary.gguf":
			primaryHits.Add(1)
			http.Error(w, "upstream 503", http.StatusServiceUnavailable)
		case "/model-mirror.gguf":
			_, _ = w.Write(modelBytes)
		case "/model-bad.gguf":
			_, _ = w.Write([]byte("corrupted"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st, err := state.NewStore(filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	store, err := NewStore(wsDir, st, Config{
		LocalEmbedDir: embedDir,
		Semantic: EmbeddingConfig{
			Enabled:        true,
			Provider:       EmbedProviderLocal,
			LocalModel:     "qwen3-embedding-0.6b",
			IdleTimeoutSec: 1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	mgr := store.LocalLlama()
	if mgr == nil {
		t.Fatal("expected non-nil LocalLlamaManager")
	}
	mgr.platformKeyOverride = "darwin/arm64"
	mgr.skipRuntimeSHA = true
	mgr.skipModelSHA = true
	mgr.runtimeURLsFor = func(_ llamaRuntimeAsset, _ string) []string {
		return []string{srv.URL + "/runtime.tar.gz"}
	}
	mgr.modelURLsFor = func(_ LocalEmbedPreset, _ string) []string {
		return []string{srv.URL + "/model-primary.gguf", srv.URL + "/model-mirror.gguf"}
	}

	// Before install, Ready() is false and server is not running.
	if stBefore := store.semanticStatus(context.Background()); stBefore.ModelReady || stBefore.Local.Running {
		t.Fatalf("expected ModelReady=false and Running=false before install, got %+v", stBefore)
	}

	// 1. Install asynchronously; verify mirror fallback, zip-slip defense, and completion callback.
	doneCh := make(chan error, 1)
	_, err = mgr.StartInstall(context.Background(), "qwen3-embedding-0.6b", "", func(_ string, installErr error) {
		doneCh <- installErr
	})
	if err != nil {
		t.Fatalf("StartInstall failed: %v", err)
	}
	select {
	case installErr := <-doneCh:
		if installErr != nil {
			t.Fatalf("install returned error: %v", installErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for install")
	}

	if primaryHits.Load() != 1 {
		t.Fatalf("expected mirror fallback after 1 failed primary attempt, got %d", primaryHits.Load())
	}
	if _, err := os.Stat(filepath.Join(root, "evil-traversal.dylib")); !os.IsNotExist(err) {
		t.Fatalf("zip-slip file must not be extracted outside runtime dir")
	}
	if !mgr.IsModelInstalled("qwen3-embedding-0.6b") {
		t.Fatal("expected qwen3-embedding-0.6b to be installed")
	}
	if stAfter := mgr.Status("qwen3-embedding-0.6b"); stAfter.Running || !stAfter.RuntimeInstalled {
		t.Fatalf("expected runtime installed and server still sleeping (0 RAM), got %+v", stAfter)
	}

	// 2. Save memories and sync embeddings -> lazily boots fake llama-server with --pooling last!
	if _, err := store.Save(context.Background(), SaveReq{
		Scope: ScopeGlobal,
		Kind:  KindFact,
		Title: "Quantum note",
		Text:  "Quantum physics entanglement experiments",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(context.Background(), SaveReq{
		Scope: ScopeGlobal,
		Kind:  KindFact,
		Title: "Pasta recipe",
		Text:  "Boil salted water for pasta recipe",
	}); err != nil {
		t.Fatal(err)
	}

	// Shorten idle timeout to verify automatic idle shutdown after embedding completes.
	mgr.mu.Lock()
	mgr.idleTimeout = 450 * time.Millisecond
	mgr.mu.Unlock()

	n, err := store.SyncEmbeddings(context.Background())
	if err != nil || n < 2 {
		t.Fatalf("SyncEmbeddings = (%d, %v), want >= 2", n, err)
	}
	if !mgr.Status("qwen3-embedding-0.6b").Running {
		t.Fatal("expected llama-server to be running immediately after lazy embed")
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read fake llama args: %v", err)
	}
	argStr := string(rawArgs)
	if !strings.Contains(argStr, "--embeddings") || !strings.Contains(argStr, "--pooling\nlast") {
		t.Fatalf("expected --embeddings and --pooling last for qwen3-embedding-0.6b, got:\n%s", argStr)
	}

	// Semantic search uses the running local server and returns active semantic status.
	res, err := store.Search(context.Background(), SearchOpts{
		Scope: ScopeGlobal,
		Query: "physics",
		Limit: 5,
	})
	if err != nil || res == nil || len(res.Items) == 0 || !strings.Contains(res.Items[0].Title, "Quantum") {
		t.Fatalf("unexpected semantic search result: %+v err=%v", res, err)
	}
	if res.Semantic == nil || !res.Semantic.Active || res.Semantic.Provider != EmbedProviderLocal {
		t.Fatalf("expected active local semantic status, got %+v", res.Semantic)
	}

	// 3. Wait for idle auto-unload -> server exits cleanly to 0 RAM.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if !mgr.Status("qwen3-embedding-0.6b").Running {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if mgr.Status("qwen3-embedding-0.6b").Running {
		t.Fatal("expected llama-server to auto-unload after idle timeout")
	}

	// 4. Uninstall removes both GGUF and runtime when no models remain.
	stUn, err := mgr.Uninstall("qwen3-embedding-0.6b", false)
	if err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if stUn.RuntimeInstalled || mgr.IsModelInstalled("qwen3-embedding-0.6b") {
		t.Fatalf("expected model and runtime removed after uninstalling last model, got %+v", stUn)
	}
}

func TestLocalLlamaDownloadVerifiesSHA256AndRejectsMismatch(t *testing.T) {
	root := t.TempDir()
	mgr := NewLocalLlamaManager(root)
	defer mgr.Close()

	payload := []byte("valid-gguf-payload")
	sum := sha256.Sum256(payload)
	validSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	badDest := filepath.Join(root, "bad.part")
	if err := mgr.downloadFile(context.Background(), srv.URL+"/file", badDest, int64(len(payload)), "0000000000000000000000000000000000000000000000000000000000000000"); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	goodDest := filepath.Join(root, "good.part")
	if err := mgr.downloadFile(context.Background(), srv.URL+"/file", goodDest, int64(len(payload)), validSHA); err != nil {
		t.Fatalf("expected valid sha256 download to succeed, got %v", err)
	}
}
