package memory

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultEmbeddingTimeout   = 15 * time.Second
	localEmbeddingTimeout     = 60 * time.Second
	embeddingBatchSize        = 32
	queryCacheMaxEntries      = 64
	queryCacheTTL             = 5 * time.Minute
	defaultEmbedMaxInputRunes = 4000
)

type cachedQueryVec struct {
	vec       []float32
	expiresAt time.Time
}

// EmbeddingClient calls an OpenAI-compatible /v1/embeddings endpoint using stdlib net/http.
type EmbeddingClient struct {
	cfg           EmbeddingConfig
	endpoint      string
	endpointLease func(ctx context.Context) (string, func(), error)
	readyFn       func() bool
	httpClient    *http.Client
	maxInputRunes int

	cacheMu sync.Mutex
	cache   map[string]cachedQueryVec
}

// NewEmbeddingClient constructs a Tier 1 embedding client from cfg.
func NewEmbeddingClient(cfg EmbeddingConfig) *EmbeddingClient {
	timeout := defaultEmbeddingTimeout
	if cfg.TimeoutSec > 0 {
		timeout = time.Duration(cfg.TimeoutSec) * time.Second
	}
	return &EmbeddingClient{
		cfg:           cfg,
		endpoint:      normalizeEmbeddingEndpoint(cfg.BaseURL),
		httpClient:    &http.Client{Timeout: timeout},
		maxInputRunes: defaultEmbedMaxInputRunes,
		cache:         make(map[string]cachedQueryVec),
	}
}

// NewLocalEmbeddingClient constructs a lazy Tier 1 embedding client backed by a managed
// on-demand llama-server process. Ready() checks disk installation without waking the server;
// Embed() starts llama-server lazily and holds an active-request lease across the request.
func NewLocalEmbeddingClient(mgr *LocalLlamaManager, cfg EmbeddingConfig) *EmbeddingClient {
	preset, ok := FindLocalEmbedPreset(cfg.LocalModel)
	modelID := strings.TrimSpace(cfg.LocalModel)
	maxRunes := defaultEmbedMaxInputRunes
	if ok {
		modelID = preset.ID
		if preset.ContextLen > 0 {
			maxRunes = (preset.ContextLen * 3) / 5
			if maxRunes < 512 {
				maxRunes = 512
			}
		}
	}
	cfg.Provider = EmbedProviderLocal
	cfg.LocalModel = modelID
	cfg.Model = modelID
	cfg.APIKey = ""
	timeout := localEmbeddingTimeout
	if cfg.TimeoutSec > 0 {
		timeout = time.Duration(cfg.TimeoutSec) * time.Second
	}
	return &EmbeddingClient{
		cfg:           cfg,
		httpClient:    &http.Client{Timeout: timeout},
		maxInputRunes: maxRunes,
		cache:         make(map[string]cachedQueryVec),
		readyFn: func() bool {
			return cfg.Enabled && ok && mgr != nil && mgr.IsModelInstalled(modelID)
		},
		endpointLease: func(ctx context.Context) (string, func(), error) {
			if !ok || mgr == nil {
				return "", nil, ErrLocalEmbedNotReady
			}
			base, release, err := mgr.AcquireEndpoint(ctx, modelID)
			if err != nil {
				return "", nil, err
			}
			return normalizeEmbeddingEndpoint(base), release, nil
		},
	}
}

func normalizeEmbeddingEndpoint(baseURL string) string {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return ""
	}
	if strings.HasSuffix(u, "/embeddings") {
		return u
	}
	if strings.HasSuffix(u, "/v1") {
		return u + "/embeddings"
	}
	return u + "/v1/embeddings"
}

// Model returns the configured embedding model identifier.
func (c *EmbeddingClient) Model() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.cfg.Model)
}

// Ready reports whether the client has the minimum configuration required to run.
func (c *EmbeddingClient) Ready() bool {
	if c == nil {
		return false
	}
	if c.readyFn != nil {
		return c.readyFn()
	}
	return c.cfg.Enabled && c.endpoint != "" && c.Model() != ""
}

func truncateEmbedInput(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// Embed computes float32 embeddings for each input string in order.
func (c *EmbeddingClient) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if !c.Ready() {
		return nil, fmt.Errorf("embedding client is not configured")
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	endpoint := c.endpoint
	if c.endpointLease != nil {
		var release func()
		var err error
		endpoint, release, err = c.endpointLease(ctx)
		if err != nil {
			return nil, err
		}
		if release != nil {
			defer release()
		}
	}

	reqInputs := inputs
	if c.maxInputRunes > 0 {
		for i, in := range inputs {
			if len([]rune(in)) > c.maxInputRunes {
				if &reqInputs[0] == &inputs[0] {
					reqInputs = append([]string(nil), inputs...)
				}
				reqInputs[i] = truncateEmbedInput(in, c.maxInputRunes)
			}
		}
	}

	payload := map[string]any{
		"model": c.Model(),
		"input": reqInputs,
	}
	if c.cfg.Dimensions > 0 {
		payload["dimensions"] = c.cfg.Dimensions
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(c.cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embedding request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("embedding endpoint returned HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("decode embedding response: %w", err)
	}
	if len(parsed.Data) != len(inputs) {
		return nil, fmt.Errorf("embedding count mismatch: got %d, want %d", len(parsed.Data), len(inputs))
	}

	sort.SliceStable(parsed.Data, func(i, j int) bool { return parsed.Data[i].Index < parsed.Data[j].Index })
	out := make([][]float32, len(parsed.Data))
	for i, d := range parsed.Data {
		out[i] = d.Embedding
	}
	return out, nil
}

// EmbedQuery embeds a single search query with a short in-memory TTL cache.
func (c *EmbeddingClient) EmbedQuery(ctx context.Context, query string) ([]float32, error) {
	key := c.Model() + "|" + strings.TrimSpace(query)
	now := time.Now()

	c.cacheMu.Lock()
	if hit, ok := c.cache[key]; ok && now.Before(hit.expiresAt) {
		c.cacheMu.Unlock()
		return hit.vec, nil
	}
	c.cacheMu.Unlock()

	vecs, err := c.Embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, fmt.Errorf("empty embedding response")
	}

	c.cacheMu.Lock()
	if len(c.cache) >= queryCacheMaxEntries {
		for k, v := range c.cache {
			if now.After(v.expiresAt) {
				delete(c.cache, k)
			}
		}
		if len(c.cache) >= queryCacheMaxEntries {
			c.cache = make(map[string]cachedQueryVec)
		}
	}
	c.cache[key] = cachedQueryVec{vec: vecs[0], expiresAt: now.Add(queryCacheTTL)}
	c.cacheMu.Unlock()
	return vecs[0], nil
}

// EncodeFloat32s serializes a float32 slice into little-endian bytes for SQLite BLOB storage.
func EncodeFloat32s(vec []float32) []byte {
	if len(vec) == 0 {
		return nil
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

// DecodeFloat32s deserializes little-endian bytes into a float32 slice.
func DecodeFloat32s(b []byte) []float32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// CosineSimilarity computes cosine similarity between two equal-length float32 vectors.
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa := float64(a[i])
		fb := float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

type pendingEmbedChunk struct {
	chunkID string
	sha256  string
	text    string
}

// SyncEmbeddings backfills missing embeddings for indexed chunks when Tier 1 semantic search is enabled.
// It serializes backfills via embedMu and NEVER holds Store.mu across network or llama-server I/O.
func (s *Store) SyncEmbeddings(ctx context.Context) (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	s.embedMu.Lock()
	defer s.embedMu.Unlock()

	s.embedInFlight.Store(true)
	defer s.embedInFlight.Store(false)

	initCfg, embedClient := s.runtimeConfig()
	if !initCfg.Semantic.Enabled || embedClient == nil || !embedClient.Ready() || s.db == nil {
		return 0, nil
	}
	model := embedClient.Model()

	pending, err := s.snapshotPendingEmbeddings(ctx, model)
	if err != nil || len(pending) == 0 {
		return 0, err
	}

	isStillCurrent := func() bool {
		liveCfg, liveClient := s.runtimeConfig()
		return liveCfg.Semantic.Enabled && liveClient == embedClient && liveClient.Ready() && liveClient.Model() == model
	}

	embedded := 0
	var lastErr error
	for start := 0; start < len(pending); start += embeddingBatchSize {
		if err := ctx.Err(); err != nil {
			return embedded, err
		}
		if !isStillCurrent() {
			return embedded, nil
		}
		end := start + embeddingBatchSize
		if end > len(pending) {
			end = len(pending)
		}
		batch := pending[start:end]
		inputs := make([]string, len(batch))
		for i, p := range batch {
			inputs[i] = truncateEmbedInput(p.text, embedClient.maxInputRunes)
		}

		// Run embedding inference completely unlocked (without holding s.mu).
		vecs, batchErr := embedClient.Embed(ctx, inputs)
		if batchErr != nil {
			if ctx.Err() != nil {
				return embedded, ctx.Err()
			}
			if !isStillCurrent() {
				return embedded, nil
			}
			if len(batch) == 1 {
				return embedded, batchErr
			}
			// Batch failed: fall back to per-chunk embedding so one bad chunk cannot poison the queue.
			vecs = make([][]float32, len(batch))
			succeeded := 0
			var singleErr error
			for i := range batch {
				if ctx.Err() != nil {
					return embedded, ctx.Err()
				}
				if !isStillCurrent() {
					return embedded, nil
				}
				single, sErr := embedClient.Embed(ctx, []string{inputs[i]})
				if sErr != nil {
					if ctx.Err() != nil {
						return embedded, ctx.Err()
					}
					if !isStillCurrent() {
						return embedded, nil
					}
					singleErr = sErr
					continue
				}
				if len(single) > 0 && len(single[0]) > 0 {
					vecs[i] = single[0]
					succeeded++
				}
			}
			if succeeded == 0 {
				if singleErr != nil {
					return embedded, singleErr
				}
				return embedded, batchErr
			}
			if singleErr != nil {
				lastErr = singleErr
			}
		}

		written, commitErr := s.commitEmbeddingBatch(ctx, embedClient, model, batch, vecs)
		embedded += written
		if commitErr != nil {
			return embedded, commitErr
		}
		if !isStillCurrent() {
			return embedded, nil
		}
	}
	return embedded, lastErr
}

func (s *Store) snapshotPendingEmbeddings(ctx context.Context, model string) ([]pendingEmbedChunk, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.chunk_id, c.sha256, d.title, c.heading, c.text
		FROM memory_chunks c
		JOIN memory_docs d ON d.doc_id = c.doc_id
		LEFT JOIN memory_embeddings e ON e.chunk_id = c.chunk_id AND e.model = ?
		WHERE e.chunk_id IS NULL AND c.text != ''
		ORDER BY c.chunk_id ASC
	`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pending []pendingEmbedChunk
	for rows.Next() {
		var cid, sha, title, heading, text string
		if scanErr := rows.Scan(&cid, &sha, &title, &heading, &text); scanErr != nil {
			return nil, scanErr
		}
		combined := strings.TrimSpace(strings.Join([]string{title, heading, text}, "\n"))
		pending = append(pending, pendingEmbedChunk{chunkID: cid, sha256: sha, text: combined})
	}
	return pending, rows.Err()
}

func (s *Store) commitEmbeddingBatch(ctx context.Context, expectedClient *EmbeddingClient, model string, batch []pendingEmbedChunk, vecs [][]float32) (int, error) {
	if len(batch) == 0 || len(vecs) == 0 {
		return 0, nil
	}
	cfg, curClient := s.runtimeConfig()
	if !cfg.Semantic.Enabled || curClient == nil || curClient != expectedClient || curClient.Model() != model {
		return 0, nil
	}

	nowISO := s.now().UTC().Format(time.RFC3339)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	written := 0
	for i, vec := range vecs {
		if i >= len(batch) || len(vec) == 0 {
			continue
		}
		res, execErr := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO memory_embeddings(chunk_id, model, dim, vec, updated_at)
			SELECT ?, ?, ?, ?, ?
			WHERE EXISTS (SELECT 1 FROM memory_chunks WHERE chunk_id = ? AND sha256 = ?)
		`, batch[i].chunkID, model, len(vec), EncodeFloat32s(vec), nowISO, batch[i].chunkID, batch[i].sha256)
		if execErr != nil {
			return 0, execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			written++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return written, nil
}

func (s *Store) hasPendingEmbeddings(ctx context.Context, model string) bool {
	if s == nil || s.db == nil || strings.TrimSpace(model) == "" {
		return false
	}
	var one int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1
		FROM memory_chunks c
		LEFT JOIN memory_embeddings e ON e.chunk_id = c.chunk_id AND e.model = ?
		WHERE e.chunk_id IS NULL AND c.text != ''
		LIMIT 1
	`, model).Scan(&one)
	return err == nil
}

func (s *Store) triggerEmbedBackfill() {
	if s == nil || s.db == nil || s.embedInFlight.Load() {
		return
	}
	s.bgMu.Lock()
	if s.closed || s.bgEmbedActive {
		s.bgMu.Unlock()
		return
	}
	if s.bgCtx == nil {
		s.bgCtx, s.bgCancel = context.WithCancel(context.Background())
	}
	ctx := s.bgCtx
	s.bgEmbedActive = true
	s.bgWG.Add(1)
	s.bgMu.Unlock()

	go func() {
		defer s.bgWG.Done()
		defer func() {
			s.bgMu.Lock()
			s.bgEmbedActive = false
			s.bgMu.Unlock()
		}()
		_, _ = s.SyncEmbeddings(ctx)
	}()
}

func (s *Store) semanticStatus(ctx context.Context) *SemanticStatus {
	cfg, embedClient := s.runtimeConfig()
	provider := normalizeEmbedProvider(cfg.Semantic.Provider)
	modelName := strings.TrimSpace(cfg.Semantic.Model)
	if provider == EmbedProviderLocal {
		if p, ok := FindLocalEmbedPreset(cfg.Semantic.LocalModel); ok {
			modelName = p.ID
		} else {
			modelName = strings.TrimSpace(cfg.Semantic.LocalModel)
		}
	}
	st := &SemanticStatus{
		Enabled:  cfg.Semantic.Enabled,
		Provider: provider,
		Model:    modelName,
	}
	if embedClient != nil && embedClient.Ready() {
		st.ModelReady = true
	}
	if s.localLlama != nil {
		activeLocal := ""
		if cfg.Semantic.Enabled && provider == EmbedProviderLocal {
			activeLocal = modelName
		}
		ls := s.localLlama.Status(activeLocal)
		st.Local = &ls
	}
	if s.db != nil {
		st.TotalChunks = fmtDocCountQuery(s.db, ctx, "memory_chunks")
		if st.Model != "" {
			_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memory_embeddings WHERE model = ?`, st.Model).Scan(&st.EmbeddedChunks)
		} else {
			st.EmbeddedChunks = fmtDocCountQuery(s.db, ctx, "memory_embeddings")
		}
		st.IndexReady = st.EmbeddedChunks > 0
	}
	st.Active = st.Enabled && st.ModelReady && (st.IndexReady || st.TotalChunks == 0)
	return st
}

func normalizeEmbedProvider(p string) string {
	if strings.EqualFold(strings.TrimSpace(p), EmbedProviderLocal) {
		return EmbedProviderLocal
	}
	return EmbedProviderCustom
}
