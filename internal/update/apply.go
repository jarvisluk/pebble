package update

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const (
	StateDownloading = "downloading"
	StateVerifying   = "verifying"
	StateWaitingIdle = "waiting_idle"
	StateDraining    = "draining"
	StateRestarting  = "restarting"

	InstallKindBinary   = "binary"
	InstallKindMacOSApp = "macos_app"

	ReasonDevBuild            = "dev_build"
	ReasonNotWritable         = "not_writable"
	ReasonUnsupportedPlatform = "unsupported_platform"

	ErrCodeSelfUpdateUnsupported = "self_update_unsupported"
	ErrCodeNotWritable           = "not_writable"
	ErrCodeAssetNotFound         = "asset_not_found"
	ErrCodeChecksumMismatch      = "checksum_mismatch"
	ErrCodeVerifyFailed          = "verify_failed"
	ErrCodeDrainTimeout          = "drain_timeout"
	ErrCodeApplyFailed           = "apply_failed"
	ErrCodeBusy                  = "update_in_progress"
	ErrCodeLocalUpdateForbidden  = "local_update_forbidden"
	ErrCodeInvalidLocalArtifact  = "invalid_local_artifact"

	maxSumsBytes          = 1 << 20   // 1 MiB
	maxDownloadBytes      = 512 << 20 // 512 MiB
	maxBinaryExtractBytes = 256 << 20 // 256 MiB
	binaryVerifyTimeout   = 5 * time.Second
	codesignVerifyTimeout = 15 * time.Second
	restartNotifyGrace    = 150 * time.Millisecond
)

// DrainStatus describes in-flight work the hub is waiting on before restarting.
type DrainStatus struct {
	ActiveTurns   int    `json:"activeTurns"`
	QueuedTurns   int    `json:"queuedTurns"`
	ActiveTasks   int    `json:"activeTasks"`
	PendingInputs int    `json:"pendingInputs"`
	StartedAt     string `json:"startedAt,omitempty"`
	IdleSeconds   int    `json:"idleSeconds,omitempty"`
}

// Total returns active turns + queued turns + active tasks.
func (d DrainStatus) Total() int {
	return d.ActiveTurns + d.QueuedTurns + d.ActiveTasks
}

// DrainHooks connects Manager's L1 self-update flow to the Hub's graceful drain gate.
type DrainHooks struct {
	BeginDrain  func(reason string) DrainStatus
	EndDrain    func()
	WaitDrained func(ctx context.Context, onChange func(DrainStatus)) error
	WaitIdle    func(ctx context.Context, quiet time.Duration, onChange func(DrainStatus)) error
}

// InstallTarget describes the detected local Pebble installation that would be replaced.
type InstallTarget struct {
	Supported bool
	Kind      string // "binary" | "macos_app" | ""
	Path      string // resolved executable path or *.app bundle path
	Reason    string // ReasonDevBuild | ReasonNotWritable | ReasonUnsupportedPlatform
}

// ApplyOptions configures Manager.StartApply / Manager.ApplySync.
type ApplyOptions struct {
	Version         string
	Channel         string
	Proxy           string
	LocalPath       string
	IdleSeconds     int
	IdleWait        time.Duration
	DrainTimeoutSec int
	Force           bool
	NoRestart       bool
}

func (o ApplyOptions) effectiveIdleWait() (time.Duration, int) {
	if o.IdleWait > 0 {
		sec := o.IdleSeconds
		if sec <= 0 {
			sec = int((o.IdleWait + time.Second - 1) / time.Second)
			if sec < 1 {
				sec = 1
			}
		}
		return o.IdleWait, sec
	}
	if o.IdleSeconds > 0 {
		return time.Duration(o.IdleSeconds) * time.Second, o.IdleSeconds
	}
	return 0, 0
}

// RestartRequest carries the post-drain restart handoff invoked after HTTP/Hub shutdown.
type RestartRequest struct {
	Kind       string
	TargetPath string
	StagedPath string
	StageDir   string
	BackupPath string
	NewVersion string
	Exec       func() error
}

// AppSwapHelperOptions configures ApplyAppSwapHelper (used by `pebble update __apply-app`).
type AppSwapHelperOptions struct {
	TargetApp   string
	StagedApp   string
	StageDir    string
	WaitPIDs    []int
	Relaunch    bool
	WaitTimeout time.Duration
}

// IsApplyingState reports whether state is an active self-update lifecycle stage.
func IsApplyingState(state string) bool {
	switch state {
	case StateDownloading, StateVerifying, StateWaitingIdle, StateDraining, StateRestarting:
		return true
	default:
		return false
	}
}

// DetectInstallTarget inspects the running executable (or overridePath / PEBBLE_SELF_UPDATE_TARGET)
// to determine whether in-place self-update is supported and whether the target is a standalone
// CLI binary or a macOS Pebble.app bundle.
func DetectInstallTarget(overridePath string) InstallTarget {
	return detectInstallTargetFor(overridePath, runtime.GOOS)
}

func detectInstallTargetFor(overridePath, goos string) InstallTarget {
	if goos != "darwin" && goos != "linux" {
		return InstallTarget{Supported: false, Reason: ReasonUnsupportedPlatform}
	}

	explicit := strings.TrimSpace(overridePath)
	if explicit == "" {
		explicit = strings.TrimSpace(os.Getenv("PEBBLE_SELF_UPDATE_TARGET"))
	}

	exePath := explicit
	if exePath == "" {
		var err error
		exePath, err = os.Executable()
		if err != nil || strings.TrimSpace(exePath) == "" {
			return InstallTarget{Supported: false, Reason: ReasonUnsupportedPlatform}
		}
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil && resolved != "" {
		exePath = resolved
	}
	if abs, err := filepath.Abs(exePath); err == nil && abs != "" {
		exePath = abs
	}
	exePath = filepath.Clean(exePath)

	// Detect ephemeral `go run` / `go test` binaries unless explicitly overridden.
	if explicit == "" && isEphemeralGoBuildPath(exePath) {
		return InstallTarget{Supported: false, Path: exePath, Reason: ReasonDevBuild}
	}

	// Detect macOS app bundle: <parent>/Pebble.app/Contents/Resources/bin/{pebble,bot-hub}
	// or explicit <parent>/Pebble.app.
	if goos == "darwin" {
		if appPath, ok := extractMacOSAppBundlePath(exePath); ok {
			parentDir := filepath.Dir(appPath)
			if !isDirWritable(parentDir) {
				return InstallTarget{
					Supported: false,
					Kind:      InstallKindMacOSApp,
					Path:      appPath,
					Reason:    ReasonNotWritable,
				}
			}
			return InstallTarget{
				Supported: true,
				Kind:      InstallKindMacOSApp,
				Path:      appPath,
			}
		}
	}

	parentDir := filepath.Dir(exePath)
	if !isDirWritable(parentDir) {
		return InstallTarget{
			Supported: false,
			Kind:      InstallKindBinary,
			Path:      exePath,
			Reason:    ReasonNotWritable,
		}
	}
	return InstallTarget{
		Supported: true,
		Kind:      InstallKindBinary,
		Path:      exePath,
	}
}

func isEphemeralGoBuildPath(p string) bool {
	slash := filepath.ToSlash(p)
	if strings.Contains(slash, "/go-build") {
		return true
	}
	if strings.HasSuffix(slash, ".test") {
		return true
	}
	return false
}

func extractMacOSAppBundlePath(exePath string) (string, bool) {
	cleaned := filepath.Clean(exePath)
	if strings.HasSuffix(cleaned, ".app") {
		if info, err := os.Stat(cleaned); err == nil && info.IsDir() {
			return cleaned, true
		}
		return cleaned, true
	}
	slash := filepath.ToSlash(cleaned)
	for _, suffix := range []string{"/Contents/Resources/bin/pebble", "/Contents/Resources/bin/bot-hub"} {
		if strings.HasSuffix(slash, suffix) {
			appSlash := strings.TrimSuffix(slash, suffix)
			if strings.HasSuffix(appSlash, ".app") {
				return filepath.FromSlash(appSlash), true
			}
		}
	}
	return "", false
}

func isDirWritable(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	f, err := os.CreateTemp(dir, ".pebble-write-probe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// ParseSHA256Sums parses standard sha256sum / shasum -a 256 text into filename -> lowercase hex digest.
func ParseSHA256Sums(raw string) map[string]string {
	out := make(map[string]string)
	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		digest := strings.ToLower(strings.TrimSpace(fields[0]))
		if len(digest) != 64 || !isHexString(digest) {
			continue
		}
		name := strings.TrimSpace(fields[1])
		name = strings.TrimPrefix(name, "*")
		name = strings.TrimPrefix(name, "./")
		name = filepath.Base(name)
		if name != "" && name != "." && name != "/" {
			out[name] = digest
		}
	}
	return out
}

func isHexString(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

// SelectAssetForTarget selects the matching release archive and expected SHA-256 from SHA256SUMS.txt.
func SelectAssetForTarget(sums map[string]string, version, installKind, goos, goarch string) (string, string, bool) {
	ver := strings.TrimPrefix(strings.TrimSpace(version), "v")
	ver = strings.TrimPrefix(ver, "V")
	if ver == "" {
		return "", "", false
	}
	var candidates []string
	switch installKind {
	case InstallKindMacOSApp:
		archLabel := goarch
		if goarch == "amd64" {
			archLabel = "x86_64"
		}
		candidates = []string{
			fmt.Sprintf("Pebble_%s_macos_%s.zip", ver, archLabel),
			fmt.Sprintf("Pebble_%s_macos_universal.zip", ver),
		}
	case InstallKindBinary:
		candidates = []string{
			fmt.Sprintf("pebble_%s_%s_%s.tar.gz", ver, goos, goarch),
		}
	default:
		return "", "", false
	}
	for _, name := range candidates {
		if sha, ok := sums[name]; ok && sha != "" {
			return name, sha, true
		}
	}
	return "", "", false
}

func (c *Checker) downloadHTTPClient(proxyURL string) (*http.Client, func(), error) {
	cleanProxy, err := ValidateProxyURL(proxyURL)
	if err != nil {
		return nil, nil, err
	}
	if cleanProxy == "" {
		if c.HTTPClient != nil {
			cp := *c.HTTPClient
			cp.Timeout = 0
			return &cp, func() {}, nil
		}
		tr := &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		}
		return &http.Client{Transport: tr}, tr.CloseIdleConnections, nil
	}
	u, _ := url.Parse(cleanProxy)
	tr := &http.Transport{
		Proxy:                 http.ProxyURL(u),
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       15 * time.Second,
	}
	return &http.Client{Transport: tr}, tr.CloseIdleConnections, nil
}

func (c *Checker) effectiveDownloadWebBase() string {
	if v := strings.TrimSpace(os.Getenv("PEBBLE_UPDATE_DOWNLOAD_BASE")); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := c.explicitWebBase(); v != "" {
		return v
	}
	return DefaultWebBase
}

func (c *Checker) releaseDownloadURL(repo, tag, assetName string) string {
	base := c.effectiveDownloadWebBase()
	return fmt.Sprintf("%s/%s/releases/download/%s/%s", base, repo, url.PathEscape(tag), url.PathEscape(assetName))
}

func (c *Checker) fetchReleaseAssetBytes(ctx context.Context, client *http.Client, repo, tag, assetName string, maxBytes int64) ([]byte, error) {
	tmpFile, err := os.CreateTemp("", "pebble-upd-buf-*")
	if err != nil {
		return nil, &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if _, err := c.downloadReleaseAssetToFile(ctx, client, repo, tag, assetName, tmpPath, maxBytes, nil); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(tmpPath)
	if err != nil {
		return nil, &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
	}
	return raw, nil
}

func (c *Checker) downloadReleaseAssetToFile(
	ctx context.Context,
	client *http.Client,
	repo, tag, assetName, destPath string,
	maxBytes int64,
	onProgress func(pct int),
) (string, error) {
	directURL := c.releaseDownloadURL(repo, tag, assetName)
	sha, statusCode, err := c.streamURLToFile(ctx, client, directURL, "", "", destPath, maxBytes, onProgress)
	if err == nil {
		return sha, nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	// Private repo fallback: look up release asset via GitHub REST API when direct web download returns 401/403/404.
	apiBase := c.explicitAPIBase()
	if apiBase == "" {
		apiBase = DefaultAPIBase
	}
	if statusCode == http.StatusNotFound || statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		if tok := c.effectiveToken(ctx, apiBase); tok != "" {
			assetAPIURL, aerr := c.lookupGitHubAPIAssetURL(ctx, client, apiBase, repo, tag, assetName, tok)
			if aerr == nil && assetAPIURL != "" {
				sha2, _, err2 := c.streamURLToFile(ctx, client, assetAPIURL, "Bearer "+tok, "application/octet-stream", destPath, maxBytes, onProgress)
				if err2 == nil {
					return sha2, nil
				}
				return "", err2
			}
		}
	}
	if statusCode == http.StatusNotFound {
		return "", &CheckError{
			Code:    ErrCodeAssetNotFound,
			Message: fmt.Sprintf("release asset %q not found for %s", assetName, tag),
		}
	}
	return "", err
}

func (c *Checker) lookupGitHubAPIAssetURL(ctx context.Context, client *http.Client, apiBase, repo, tag, assetName, token string) (string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", strings.TrimRight(apiBase, "/"), repo, url.PathEscape(tag))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", c.userAgent())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("release lookup returned HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&doc); err != nil {
		return "", err
	}
	for _, a := range doc.Assets {
		if a.Name == assetName && strings.TrimSpace(a.URL) != "" {
			return strings.TrimSpace(a.URL), nil
		}
	}
	return "", os.ErrNotExist
}

func (c *Checker) streamURLToFile(
	ctx context.Context,
	client *http.Client,
	targetURL, authHeader, acceptHeader, destPath string,
	maxBytes int64,
	onProgress func(pct int),
) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", 0, &CheckError{Code: ErrCodeNetwork, Message: err.Error(), Err: err}
	}
	req.Header.Set("User-Agent", c.userAgent())
	if acceptHeader != "" {
		req.Header.Set("Accept", acceptHeader)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	// Strip Authorization header on cross-host redirects (e.g. GitHub -> S3 presigned URL).
	dlClient := *client
	dlClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if len(via) > 0 && r.URL.Host != via[0].URL.Host {
			r.Header.Del("Authorization")
		}
		return nil
	}

	resp, err := dlClient.Do(req)
	if err != nil {
		return "", 0, &CheckError{Code: ErrCodeNetwork, Message: fmt.Sprintf("download failed: %v", err), Err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return "", resp.StatusCode, &CheckError{Code: ErrCodeRateLimited, Message: "download rate limit reached; try again later"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", resp.StatusCode, &CheckError{
			Code:    ErrCodeNetwork,
			Message: fmt.Sprintf("download returned HTTP %d", resp.StatusCode),
		}
	}
	if maxBytes > 0 && resp.ContentLength > maxBytes {
		return "", resp.StatusCode, &CheckError{
			Code:    ErrCodeVerifyFailed,
			Message: fmt.Sprintf("release asset exceeds maximum size (%d bytes)", maxBytes),
		}
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", resp.StatusCode, &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
	}
	defer f.Close()

	hasher := sha256.New()
	total := resp.ContentLength
	var written int64
	lastPct := -1
	buf := make([]byte, 32*1024)

	for {
		if err := ctx.Err(); err != nil {
			return "", resp.StatusCode, err
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if maxBytes > 0 && written > maxBytes {
				return "", resp.StatusCode, &CheckError{
					Code:    ErrCodeVerifyFailed,
					Message: fmt.Sprintf("release asset exceeds maximum size (%d bytes)", maxBytes),
				}
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return "", resp.StatusCode, &CheckError{Code: ErrCodeApplyFailed, Message: werr.Error(), Err: werr}
			}
			_, _ = hasher.Write(buf[:n])
			if onProgress != nil && total > 0 {
				pct := int(written * 100 / total)
				if pct > 100 {
					pct = 100
				}
				if pct != lastPct && (pct == 100 || pct-lastPct >= 5) {
					lastPct = pct
					onProgress(pct)
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return "", resp.StatusCode, &CheckError{Code: ErrCodeNetwork, Message: rerr.Error(), Err: rerr}
		}
	}
	if err := f.Sync(); err != nil {
		return "", resp.StatusCode, &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
	}
	if onProgress != nil {
		onProgress(100)
	}
	return hex.EncodeToString(hasher.Sum(nil)), resp.StatusCode, nil
}

func randomHexToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func extractBinaryFromTarGz(archivePath, destDir string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", &CheckError{Code: ErrCodeVerifyFailed, Message: fmt.Sprintf("invalid gzip archive: %v", err), Err: err}
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", &CheckError{Code: ErrCodeVerifyFailed, Message: fmt.Sprintf("invalid tar archive: %v", err), Err: err}
		}
		cleaned := filepath.Clean(hdr.Name)
		if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
			return "", &CheckError{Code: ErrCodeVerifyFailed, Message: fmt.Sprintf("unsafe archive path %q", hdr.Name)}
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := filepath.Base(cleaned)
		if base != "pebble" {
			continue
		}
		if hdr.Size <= 0 || hdr.Size > maxBinaryExtractBytes {
			return "", &CheckError{Code: ErrCodeVerifyFailed, Message: fmt.Sprintf("invalid pebble binary size %d", hdr.Size)}
		}

		stagedPath := filepath.Join(destDir, ".pebble-update-"+randomHexToken(6))
		out, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
		if err != nil {
			return "", &CheckError{Code: ErrCodeNotWritable, Message: fmt.Sprintf("cannot stage binary in %s: %v", destDir, err), Err: err}
		}
		limited := io.LimitReader(tr, maxBinaryExtractBytes+1)
		n, copyErr := io.Copy(out, limited)
		syncErr := out.Sync()
		closeErr := out.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil || n > maxBinaryExtractBytes {
			_ = os.Remove(stagedPath)
			if copyErr != nil {
				return "", &CheckError{Code: ErrCodeVerifyFailed, Message: copyErr.Error(), Err: copyErr}
			}
			if syncErr != nil {
				return "", &CheckError{Code: ErrCodeApplyFailed, Message: syncErr.Error(), Err: syncErr}
			}
			if closeErr != nil {
				return "", &CheckError{Code: ErrCodeApplyFailed, Message: closeErr.Error(), Err: closeErr}
			}
			return "", &CheckError{Code: ErrCodeVerifyFailed, Message: "extracted binary exceeds maximum size"}
		}
		if err := os.Chmod(stagedPath, 0o755); err != nil {
			_ = os.Remove(stagedPath)
			return "", &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
		}
		return stagedPath, nil
	}
	return "", &CheckError{Code: ErrCodeVerifyFailed, Message: "pebble binary not found inside release archive"}
}

func extractMacOSAppFromZip(ctx context.Context, archivePath, parentDir string) (stageDir, stagedApp string, err error) {
	stageDir = filepath.Join(parentDir, ".pebble-app-update-"+randomHexToken(6))
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return "", "", &CheckError{Code: ErrCodeNotWritable, Message: fmt.Sprintf("cannot create staging dir in %s: %v", parentDir, err), Err: err}
	}
	cleanup := func() { _ = os.RemoveAll(stageDir) }

	cmd := exec.CommandContext(ctx, "/usr/bin/ditto", "-x", "-k", archivePath, stageDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		cleanup()
		return "", "", &CheckError{Code: ErrCodeVerifyFailed, Message: fmt.Sprintf("ditto extract failed: %s", strings.TrimSpace(string(out))), Err: err}
	}

	stagedApp = filepath.Join(stageDir, "Pebble.app")
	if info, statErr := os.Stat(stagedApp); statErr != nil || !info.IsDir() {
		// Fall back to searching one level deep for a single *.app bundle.
		entries, _ := os.ReadDir(stageDir)
		found := ""
		for _, e := range entries {
			if e.IsDir() && strings.HasSuffix(e.Name(), ".app") {
				found = filepath.Join(stageDir, e.Name())
				break
			}
		}
		if found == "" {
			cleanup()
			return "", "", &CheckError{Code: ErrCodeVerifyFailed, Message: "Pebble.app bundle not found inside release zip"}
		}
		stagedApp = found
	}
	return stageDir, stagedApp, nil
}

func verifyPebbleBinary(ctx context.Context, binPath, expectedVersion string) (string, error) {
	vctx, cancel := context.WithTimeout(ctx, binaryVerifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(vctx, binPath, "version", "--json")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return "", &CheckError{
			Code:    ErrCodeVerifyFailed,
			Message: fmt.Sprintf("staged binary verification failed: %v", err),
			Err:     err,
		}
	}
	var doc struct {
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	if err := json.Unmarshal(out, &doc); err != nil || strings.TrimSpace(doc.Version) == "" {
		return "", &CheckError{
			Code:    ErrCodeVerifyFailed,
			Message: "staged binary returned invalid version output",
			Err:     err,
		}
	}
	ver := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(doc.Version), "v"), "V")
	if strings.TrimSpace(expectedVersion) != "" {
		wantV, wantOK := ParseVersion(expectedVersion)
		gotV, gotOK := ParseVersion(doc.Version)
		if wantOK && gotOK && Compare(wantV, gotV) != 0 {
			return "", &CheckError{
				Code:    ErrCodeVerifyFailed,
				Message: fmt.Sprintf("staged binary version %q does not match expected %q", doc.Version, expectedVersion),
			}
		}
		return ver, nil
	}
	commit := strings.TrimSpace(doc.Commit)
	if commit != "" && !strings.EqualFold(commit, "unknown") {
		return ver + "+" + commit, nil
	}
	return ver, nil
}

func samePathOrFile(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ca == cb {
		return true
	}
	if ra, err := filepath.EvalSymlinks(ca); err == nil {
		ca = filepath.Clean(ra)
	}
	if rb, err := filepath.EvalSymlinks(cb); err == nil {
		cb = filepath.Clean(rb)
	}
	if ca == cb {
		return true
	}
	ia, errA := os.Stat(ca)
	ib, errB := os.Stat(cb)
	if errA == nil && errB == nil && os.SameFile(ia, ib) {
		return true
	}
	return false
}

func stageLocalBinary(srcPath, targetPath string) (string, error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: fmt.Sprintf("local binary not found: %v", err), Err: err}
	}
	if !info.Mode().IsRegular() {
		return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: fmt.Sprintf("local artifact %s must be a regular binary file", srcPath)}
	}
	if info.Size() <= 0 || info.Size() > maxBinaryExtractBytes {
		return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: fmt.Sprintf("invalid local binary size %d", info.Size())}
	}
	if samePathOrFile(srcPath, targetPath) {
		return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: "local artifact path must differ from the running installation; build to a separate staging path first"}
	}

	in, err := os.Open(srcPath)
	if err != nil {
		return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: fmt.Sprintf("cannot open local binary: %v", err), Err: err}
	}
	defer in.Close()

	destDir := filepath.Dir(targetPath)
	stagedPath := filepath.Join(destDir, ".pebble-update-"+randomHexToken(6))
	out, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		return "", &CheckError{Code: ErrCodeNotWritable, Message: fmt.Sprintf("cannot stage binary in %s: %v", destDir, err), Err: err}
	}
	n, copyErr := io.Copy(out, io.LimitReader(in, maxBinaryExtractBytes+1))
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil || syncErr != nil || closeErr != nil || n > maxBinaryExtractBytes {
		_ = os.Remove(stagedPath)
		if copyErr != nil {
			return "", &CheckError{Code: ErrCodeApplyFailed, Message: copyErr.Error(), Err: copyErr}
		}
		if syncErr != nil {
			return "", &CheckError{Code: ErrCodeApplyFailed, Message: syncErr.Error(), Err: syncErr}
		}
		if closeErr != nil {
			return "", &CheckError{Code: ErrCodeApplyFailed, Message: closeErr.Error(), Err: closeErr}
		}
		return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: "local binary exceeds maximum size"}
	}
	if err := os.Chmod(stagedPath, 0o755); err != nil {
		_ = os.Remove(stagedPath)
		return "", &CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}
	}
	return stagedPath, nil
}

func copyDirRecursive(src, dst string) error {
	return filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		linfo, lerr := os.Lstat(p)
		if lerr != nil {
			return lerr
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			linkDest, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(linkDest, target)
		}
		if linfo.IsDir() {
			return os.MkdirAll(target, linfo.Mode().Perm())
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, linfo.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

func stageLocalMacOSApp(ctx context.Context, srcPath, targetApp string) (stageDir, stagedApp string, err error) {
	info, err := os.Stat(srcPath)
	if err != nil {
		return "", "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: fmt.Sprintf("local app bundle not found: %v", err), Err: err}
	}
	if !info.IsDir() || !strings.HasSuffix(filepath.Clean(srcPath), ".app") {
		return "", "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: fmt.Sprintf("local artifact %s must be a .app bundle directory", srcPath)}
	}
	if samePathOrFile(srcPath, targetApp) {
		return "", "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: "local app bundle path must differ from the running Pebble.app; build to a separate staging path first"}
	}
	bundledBin := filepath.Join(srcPath, "Contents", "Resources", "bin", "pebble")
	if binfo, berr := os.Stat(bundledBin); berr != nil || binfo.IsDir() {
		return "", "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: "local app bundle is missing Contents/Resources/bin/pebble"}
	}

	parentDir := filepath.Dir(targetApp)
	stageDir = filepath.Join(parentDir, ".pebble-app-update-"+randomHexToken(6))
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return "", "", &CheckError{Code: ErrCodeNotWritable, Message: fmt.Sprintf("cannot create staging dir in %s: %v", parentDir, err), Err: err}
	}
	cleanup := func() { _ = os.RemoveAll(stageDir) }

	stagedApp = filepath.Join(stageDir, "Pebble.app")
	if _, lookErr := os.Stat("/usr/bin/ditto"); lookErr == nil {
		cmd := exec.CommandContext(ctx, "/usr/bin/ditto", srcPath, stagedApp)
		if out, err := cmd.CombinedOutput(); err != nil {
			cleanup()
			return "", "", &CheckError{Code: ErrCodeApplyFailed, Message: fmt.Sprintf("ditto stage copy failed: %s", strings.TrimSpace(string(out))), Err: err}
		}
	} else {
		if err := copyDirRecursive(srcPath, stagedApp); err != nil {
			cleanup()
			return "", "", &CheckError{Code: ErrCodeApplyFailed, Message: fmt.Sprintf("stage copy failed: %v", err), Err: err}
		}
	}
	return stageDir, stagedApp, nil
}

func stageAndVerifyLocalArtifact(ctx context.Context, localPath string, target InstallTarget, skipCodesign bool) (stageDir, stagedPath, targetVer string, err error) {
	cleaned := strings.TrimSpace(localPath)
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return "", "", "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: "local artifact path must be an absolute path"}
	}
	cleaned = filepath.Clean(cleaned)

	switch target.Kind {
	case InstallKindBinary:
		stagedPath, err = stageLocalBinary(cleaned, target.Path)
		if err != nil {
			return "", "", "", err
		}
		targetVer, err = verifyPebbleBinary(ctx, stagedPath, "")
		if err != nil {
			_ = os.Remove(stagedPath)
			return "", "", "", err
		}
		return "", stagedPath, targetVer, nil
	case InstallKindMacOSApp:
		stageDir, stagedPath, err = stageLocalMacOSApp(ctx, cleaned, target.Path)
		if err != nil {
			return "", "", "", err
		}
		cleanup := func() { _ = os.RemoveAll(stageDir) }
		if !skipCodesign {
			if err := verifyMacOSAppCodesign(ctx, stagedPath); err != nil {
				cleanup()
				return "", "", "", err
			}
		}
		bundledBin := filepath.Join(stagedPath, "Contents", "Resources", "bin", "pebble")
		targetVer, err = verifyPebbleBinary(ctx, bundledBin, "")
		if err != nil {
			cleanup()
			return "", "", "", err
		}
		return stageDir, stagedPath, targetVer, nil
	default:
		return "", "", "", &CheckError{Code: ErrCodeSelfUpdateUnsupported, Message: "unsupported install target kind"}
	}
}

func verifyMacOSAppCodesign(ctx context.Context, appPath string) error {
	if _, err := exec.LookPath("codesign"); err != nil {
		return nil
	}
	vctx, cancel := context.WithTimeout(ctx, codesignVerifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(vctx, "codesign", "--verify", "--deep", "--strict", appPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return &CheckError{
			Code:    ErrCodeVerifyFailed,
			Message: fmt.Sprintf("app bundle signature verification failed: %s", strings.TrimSpace(string(out))),
			Err:     err,
		}
	}
	return nil
}

func swapBinaryAtomic(stagedPath, targetPath string) (backupPath string, err error) {
	backupPath = targetPath + ".prev"
	_ = os.Remove(backupPath)
	// Preserve a hardlink backup of the current binary on the same filesystem for exec rollback.
	if linkErr := os.Link(targetPath, backupPath); linkErr != nil {
		backupPath = ""
	}
	if err := os.Rename(stagedPath, targetPath); err != nil {
		if backupPath != "" {
			_ = os.Remove(backupPath)
		}
		return "", &CheckError{
			Code:    ErrCodeApplyFailed,
			Message: fmt.Sprintf("atomic binary swap failed: %v", err),
			Err:     err,
		}
	}
	return backupPath, nil
}

// CleanupStaleBackup removes a leftover `<exe>.prev` backup after a successful restart.
func CleanupStaleBackup(targetPath string) {
	if strings.TrimSpace(targetPath) == "" {
		return
	}
	_ = os.Remove(targetPath + ".prev")
}

// ApplyAppSwapHelper waits for waitPIDs to exit, atomically swaps stagedApp into targetApp,
// cleans up staging directories, and optionally relaunches targetApp via `open -g`.
func ApplyAppSwapHelper(opts AppSwapHelperOptions) error {
	targetApp := strings.TrimSpace(opts.TargetApp)
	stagedApp := strings.TrimSpace(opts.StagedApp)
	if targetApp == "" || stagedApp == "" {
		return errors.New("target and staged app paths are required")
	}
	waitTimeout := opts.WaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = 20 * time.Second
	}

	deadline := time.Now().Add(waitTimeout)
	for _, pid := range opts.WaitPIDs {
		if pid <= 1 || pid == os.Getpid() {
			continue
		}
		for time.Now().Before(deadline) {
			err := syscall.Kill(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	backupApp := targetApp + ".prev"
	_ = os.RemoveAll(backupApp)

	hadTarget := false
	if _, err := os.Stat(targetApp); err == nil {
		hadTarget = true
		if err := os.Rename(targetApp, backupApp); err != nil {
			return fmt.Errorf("backup existing app failed: %w", err)
		}
	}

	if err := os.Rename(stagedApp, targetApp); err != nil {
		if hadTarget {
			_ = os.Rename(backupApp, targetApp)
		}
		return fmt.Errorf("replace app bundle failed: %w", err)
	}

	if hadTarget {
		_ = os.RemoveAll(backupApp)
	}
	if stageDir := strings.TrimSpace(opts.StageDir); stageDir != "" && stageDir != filepath.Dir(targetApp) {
		_ = os.RemoveAll(stageDir)
	}

	if opts.Relaunch && runtime.GOOS == "darwin" {
		// Brief settle after old PIDs exit so macOS LaunchServices clears the exiting app instance.
		if len(opts.WaitPIDs) > 0 {
			time.Sleep(350 * time.Millisecond)
		}
		var lastOut []byte
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			cmd := exec.Command("/usr/bin/open", "-g", targetApp)
			lastOut, lastErr = cmd.CombinedOutput()
			if lastErr == nil {
				return nil
			}
			time.Sleep(500 * time.Millisecond)
		}
		return fmt.Errorf("relaunch app failed: %w (%s)", lastErr, strings.TrimSpace(string(lastOut)))
	}
	return nil
}

func spawnDetachedAppSwapHelper(stagedApp, targetApp, stageDir, logDir string, waitPIDs []int) error {
	helperBin := filepath.Join(stagedApp, "Contents", "Resources", "bin", "pebble")
	if _, err := os.Stat(helperBin); err != nil {
		return &CheckError{Code: ErrCodeApplyFailed, Message: fmt.Sprintf("staged helper binary missing: %v", err), Err: err}
	}
	args := []string{
		"update", "__apply-app",
		"--target", targetApp,
		"--staged", stagedApp,
		"--stage-dir", stageDir,
		"--relaunch",
	}
	for _, pid := range waitPIDs {
		if pid > 1 {
			args = append(args, "--wait-pid", fmt.Sprintf("%d", pid))
		}
	}

	cmd := exec.Command(helperBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = nil
	if logDir != "" {
		_ = os.MkdirAll(logDir, 0o755)
		if lf, err := os.OpenFile(filepath.Join(logDir, "update-apply.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			cmd.Stdout = lf
			cmd.Stderr = lf
			defer lf.Close()
		}
	}
	if err := cmd.Start(); err != nil {
		return &CheckError{Code: ErrCodeApplyFailed, Message: fmt.Sprintf("start app swap helper: %v", err), Err: err}
	}
	return nil
}

// StartApply validates the installation target and starts an asynchronous L1
// self-update (download/local-stage -> verify -> optional idle wait -> graceful
// drain -> atomic swap -> restart).
// When the current version is already up to date (and !opts.Force and no
// opts.LocalPath), it returns the current Status with no error.
func (m *Manager) StartApply(ctx context.Context, opts ApplyOptions) (Status, error) {
	if ch := strings.ToLower(strings.TrimSpace(opts.Channel)); ch != "" && ch != ChannelStable && ch != ChannelPrerelease {
		return m.Status(), fmt.Errorf("invalid update channel %q (expected stable or prerelease)", opts.Channel)
	}
	if _, err := ValidateProxyURL(opts.Proxy); err != nil {
		return m.Status(), err
	}
	if opts.IdleSeconds < 0 || opts.IdleWait < 0 {
		return m.Status(), errors.New("idle wait duration must be >= 0")
	}

	target := DetectInstallTarget(m.installTargetPath)
	localPath := strings.TrimSpace(opts.LocalPath)

	m.mu.Lock()
	m.installTarget = target
	if IsApplyingState(m.state) && m.state != StateWaitingIdle {
		snap := m.snapshotLocked()
		m.mu.Unlock()
		return snap, nil
	}
	if !target.Supported {
		code := ErrCodeSelfUpdateUnsupported
		msg := fmt.Sprintf("in-place self-update is not supported for this installation (%s)", target.Reason)
		if target.Reason == ReasonNotWritable {
			code = ErrCodeNotWritable
			msg = fmt.Sprintf("installation path %s is not writable", target.Path)
		}
		snap := m.snapshotLocked()
		m.mu.Unlock()
		return snap, &CheckError{Code: code, Message: msg}
	}

	// Local artifact mode: stage and verify synchronously before arming so callers
	// (including Pebble bots) get immediate validation errors without disturbing
	// any existing waiting_idle update.
	if localPath != "" {
		skipCodesign := m.skipCodesignVerify
		m.mu.Unlock()

		stageDir, stagedPath, targetVer, err := stageAndVerifyLocalArtifact(ctx, localPath, target, skipCodesign)
		if err != nil {
			return m.Status(), err
		}
		cleanupNew := func() {
			if stageDir != "" {
				_ = os.RemoveAll(stageDir)
			} else if stagedPath != "" {
				_ = os.Remove(stagedPath)
			}
		}

		// Supersede any previously armed waiting_idle update cleanly.
		for {
			m.mu.Lock()
			if m.state == StateWaitingIdle && m.applyCancel != nil {
				prevCancel := m.applyCancel
				prevDone := m.applyDone
				m.mu.Unlock()
				prevCancel()
				if prevDone != nil {
					select {
					case <-prevDone:
					case <-time.After(3 * time.Second):
					}
				}
				continue
			}
			if IsApplyingState(m.state) {
				snap := m.snapshotLocked()
				m.mu.Unlock()
				cleanupNew()
				return snap, nil
			}
			break
		}

		idleWait, idleSec := opts.effectiveIdleWait()
		applyCtx, applyCancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		startedAt := time.Now().UTC().Format(time.RFC3339)

		m.targetVer = targetVer
		m.localSource = true
		m.progress = 100
		m.errMsg = ""
		m.errCode = ""
		m.applyCancel = applyCancel
		m.applyDone = done
		m.applyErr = nil

		alreadyDraining := false
		if !opts.NoRestart && idleWait > 0 && m.drainHooks != nil && m.drainHooks.WaitIdle != nil {
			m.state = StateWaitingIdle
			m.drain = &DrainStatus{
				StartedAt:   startedAt,
				IdleSeconds: idleSec,
			}
		} else if !opts.NoRestart && m.drainHooks != nil && m.drainHooks.BeginDrain != nil {
			m.state = StateDraining
			m.drain = &DrainStatus{StartedAt: startedAt}
			alreadyDraining = true
		} else {
			m.state = StateVerifying
			m.drain = nil
		}
		snap := m.snapshotLocked()
		m.mu.Unlock()

		if alreadyDraining {
			initDrain := m.drainHooks.BeginDrain("update")
			initDrain.StartedAt = startedAt
			m.mu.Lock()
			if m.state == StateDraining {
				d := initDrain
				m.drain = &d
				snap = m.snapshotLocked()
			}
			m.mu.Unlock()
		}

		m.emit(snap)
		go m.runStagedApply(applyCtx, done, target, targetVer, stagedPath, stageDir, opts, alreadyDraining, startedAt)
		return snap, nil
	}

	proxy := m.cfg.Proxy
	if s := strings.TrimSpace(opts.Proxy); s != "" {
		proxy = s
	}
	explicitVer := strings.TrimSpace(opts.Version)
	var targetVer, targetTag string
	needCheck := false
	if explicitVer != "" {
		v, ok := ParseVersion(explicitVer)
		if !ok {
			snap := m.snapshotLocked()
			m.mu.Unlock()
			return snap, &CheckError{Code: ErrCodeInvalidResponse, Message: fmt.Sprintf("invalid target version %q", explicitVer)}
		}
		targetVer = v.Normalized
		if strings.HasPrefix(explicitVer, "v") || strings.HasPrefix(explicitVer, "V") {
			targetTag = explicitVer
		} else {
			targetTag = "v" + v.Normalized
		}
	} else if m.latest != nil && (opts.Force || IsNewer(m.latest.Version, m.currentVersion)) {
		targetVer = m.latest.Version
		targetTag = m.latest.Tag
		if targetTag == "" {
			targetTag = "v" + targetVer
		}
	} else {
		needCheck = true
	}
	m.mu.Unlock()

	if needCheck {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		st := m.CheckNow(cctx, opts.Channel, opts.Proxy)
		cancel()
		if st.State == StateError {
			return st, &CheckError{Code: st.ErrorCode, Message: st.Error}
		}
		if st.Latest == nil || (!opts.Force && !st.HasUpdate) {
			return st, nil
		}
		targetVer = st.Latest.Version
		targetTag = st.Latest.Tag
		if targetTag == "" {
			targetTag = "v" + targetVer
		}
	}

	// Supersede any previously armed waiting_idle update before starting a new download.
	for {
		m.mu.Lock()
		if m.state == StateWaitingIdle && m.applyCancel != nil {
			prevCancel := m.applyCancel
			prevDone := m.applyDone
			m.mu.Unlock()
			prevCancel()
			if prevDone != nil {
				select {
				case <-prevDone:
				case <-time.After(3 * time.Second):
				}
			}
			continue
		}
		if IsApplyingState(m.state) {
			snap := m.snapshotLocked()
			m.mu.Unlock()
			return snap, nil
		}
		break
	}
	applyCtx, applyCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.state = StateDownloading
	m.targetVer = targetVer
	m.localSource = false
	m.progress = 0
	m.drain = nil
	m.errMsg = ""
	m.errCode = ""
	m.applyCancel = applyCancel
	m.applyDone = done
	m.applyErr = nil
	snap := m.snapshotLocked()
	m.mu.Unlock()

	m.emit(snap)
	go m.runApply(applyCtx, done, target, targetVer, targetTag, proxy, opts)
	return snap, nil
}

// ApplySync starts an update and blocks until completion, cancellation, or error.
func (m *Manager) ApplySync(ctx context.Context, opts ApplyOptions) (Status, error) {
	st, err := m.StartApply(ctx, opts)
	if err != nil {
		return st, err
	}
	if !IsApplyingState(st.State) {
		return st, nil
	}

	m.mu.Lock()
	done := m.applyDone
	m.mu.Unlock()
	if done == nil {
		return m.Status(), nil
	}

	select {
	case <-done:
	case <-ctx.Done():
		_, _ = m.CancelApply()
		return m.Status(), ctx.Err()
	}

	m.mu.Lock()
	finalSt := m.snapshotLocked()
	applyErr := m.applyErr
	m.mu.Unlock()
	return finalSt, applyErr
}

// CancelApply cancels an in-progress download, verification, or drain phase and
// restores normal hub operation without interrupting any running work.
func (m *Manager) CancelApply() (Status, error) {
	m.mu.Lock()
	if m.state == StateRestarting {
		snap := m.snapshotLocked()
		m.mu.Unlock()
		return snap, &CheckError{Code: ErrCodeBusy, Message: "update restart is already underway and cannot be cancelled"}
	}
	cancel := m.applyCancel
	done := m.applyDone
	if cancel == nil {
		snap := m.snapshotLocked()
		m.mu.Unlock()
		return snap, nil
	}
	m.mu.Unlock()

	cancel()
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
	return m.Status(), nil
}

func (m *Manager) restoreIdleStateLocked() {
	m.targetVer = ""
	m.localSource = false
	m.progress = 0
	m.drain = nil
	m.errMsg = ""
	m.errCode = ""
	if m.latest != nil && IsNewer(m.latest.Version, m.currentVersion) {
		m.state = StateAvailable
	} else if m.checked != "" || m.latest != nil {
		m.state = StateUpToDate
	} else {
		m.state = StateIdle
	}
}

func (m *Manager) failApply(err error, draining bool) {
	if draining && m.drainHooks != nil && m.drainHooks.EndDrain != nil {
		m.drainHooks.EndDrain()
	}
	code := ErrorCodeOf(err)
	if code == "" {
		if errors.Is(err, context.DeadlineExceeded) {
			code = ErrCodeDrainTimeout
		} else {
			code = ErrCodeApplyFailed
		}
	}
	m.mu.Lock()
	m.state = StateError
	m.errMsg = err.Error()
	m.errCode = code
	m.targetVer = ""
	m.localSource = false
	m.progress = 0
	m.drain = nil
	m.applyCancel = nil
	m.applyErr = err
	snap := m.snapshotLocked()
	m.mu.Unlock()
	m.emit(snap)
}

func (m *Manager) cancelApplyCleanup(draining bool) {
	if draining && m.drainHooks != nil && m.drainHooks.EndDrain != nil {
		m.drainHooks.EndDrain()
	}
	m.mu.Lock()
	m.restoreIdleStateLocked()
	m.applyCancel = nil
	m.applyErr = context.Canceled
	snap := m.snapshotLocked()
	m.mu.Unlock()
	m.emit(snap)
}

func (m *Manager) runStagedApply(
	ctx context.Context,
	done chan struct{},
	target InstallTarget,
	targetVer, stagedPath, stageDir string,
	opts ApplyOptions,
	alreadyDraining bool,
	startedAt string,
) {
	defer close(done)
	m.finishStagedApply(ctx, target, targetVer, stagedPath, stageDir, opts, alreadyDraining, startedAt)
}

func (m *Manager) runApply(
	ctx context.Context,
	done chan struct{},
	target InstallTarget,
	targetVer, targetTag, proxy string,
	opts ApplyOptions,
) {
	defer close(done)

	client, cleanupClient, err := m.checker.downloadHTTPClient(proxy)
	if err != nil {
		m.failApply(err, false)
		return
	}
	defer cleanupClient()

	repo := m.checker.effectiveRepo()

	// 1. Download SHA256SUMS.txt and resolve matching asset.
	sumsRaw, err := m.checker.fetchReleaseAssetBytes(ctx, client, repo, targetTag, "SHA256SUMS.txt", maxSumsBytes)
	if err != nil {
		if ctx.Err() != nil {
			m.cancelApplyCleanup(false)
			return
		}
		m.failApply(err, false)
		return
	}
	sums := ParseSHA256Sums(string(sumsRaw))
	assetName, expectedSHA, ok := SelectAssetForTarget(sums, targetVer, target.Kind, runtime.GOOS, runtime.GOARCH)
	if !ok {
		m.failApply(&CheckError{
			Code:    ErrCodeAssetNotFound,
			Message: fmt.Sprintf("no release asset for %s (%s/%s) in %s", target.Kind, runtime.GOOS, runtime.GOARCH, targetTag),
		}, false)
		return
	}

	// 2. Stream-download release archive while computing SHA-256.
	tmpFile, err := os.CreateTemp("", "pebble-release-*")
	if err != nil {
		m.failApply(&CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}, false)
		return
	}
	tmpArchive := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpArchive)

	actualSHA, err := m.checker.downloadReleaseAssetToFile(ctx, client, repo, targetTag, assetName, tmpArchive, maxDownloadBytes, func(pct int) {
		m.mu.Lock()
		changed := m.state == StateDownloading && m.progress != pct
		if changed {
			m.progress = pct
		}
		snap := m.snapshotLocked()
		m.mu.Unlock()
		if changed {
			m.emit(snap)
		}
	})
	if err != nil {
		if ctx.Err() != nil {
			m.cancelApplyCleanup(false)
			return
		}
		m.failApply(err, false)
		return
	}

	// 3. Verify checksum, extract to staging location on target filesystem, and validate binary/signature.
	m.mu.Lock()
	m.state = StateVerifying
	m.progress = 100
	verifySnap := m.snapshotLocked()
	m.mu.Unlock()
	m.emit(verifySnap)

	if !strings.EqualFold(actualSHA, expectedSHA) {
		m.failApply(&CheckError{
			Code:    ErrCodeChecksumMismatch,
			Message: fmt.Sprintf("SHA-256 mismatch for %s (expected %s, got %s)", assetName, expectedSHA, actualSHA),
		}, false)
		return
	}

	var stagedPath, stageDir string
	cleanupStaged := func() {
		if stageDir != "" {
			_ = os.RemoveAll(stageDir)
		} else if stagedPath != "" {
			_ = os.Remove(stagedPath)
		}
	}

	switch target.Kind {
	case InstallKindBinary:
		stagedPath, err = extractBinaryFromTarGz(tmpArchive, filepath.Dir(target.Path))
		if err != nil {
			m.failApply(err, false)
			return
		}
		if _, err := verifyPebbleBinary(ctx, stagedPath, targetVer); err != nil {
			cleanupStaged()
			if ctx.Err() != nil {
				m.cancelApplyCleanup(false)
				return
			}
			m.failApply(err, false)
			return
		}
	case InstallKindMacOSApp:
		stageDir, stagedPath, err = extractMacOSAppFromZip(ctx, tmpArchive, filepath.Dir(target.Path))
		if err != nil {
			cleanupStaged()
			if ctx.Err() != nil {
				m.cancelApplyCleanup(false)
				return
			}
			m.failApply(err, false)
			return
		}
		if !m.skipCodesignVerify {
			if err := verifyMacOSAppCodesign(ctx, stagedPath); err != nil {
				cleanupStaged()
				if ctx.Err() != nil {
					m.cancelApplyCleanup(false)
					return
				}
				m.failApply(err, false)
				return
			}
		}
		bundledBin := filepath.Join(stagedPath, "Contents", "Resources", "bin", "pebble")
		if _, err := verifyPebbleBinary(ctx, bundledBin, targetVer); err != nil {
			cleanupStaged()
			if ctx.Err() != nil {
				m.cancelApplyCleanup(false)
				return
			}
			m.failApply(err, false)
			return
		}
	default:
		m.failApply(&CheckError{Code: ErrCodeSelfUpdateUnsupported, Message: "unsupported install target kind"}, false)
		return
	}

	_ = os.Remove(tmpArchive)
	m.finishStagedApply(ctx, target, targetVer, stagedPath, stageDir, opts, false, "")
}

func (m *Manager) finishStagedApply(
	ctx context.Context,
	target InstallTarget,
	targetVer, stagedPath, stageDir string,
	opts ApplyOptions,
	alreadyDraining bool,
	startedAt string,
) {
	cleanupStaged := func() {
		if stageDir != "" {
			_ = os.RemoveAll(stageDir)
		} else if stagedPath != "" {
			_ = os.Remove(stagedPath)
		}
	}

	if ctx.Err() != nil {
		cleanupStaged()
		m.cancelApplyCleanup(alreadyDraining)
		return
	}

	if startedAt == "" {
		startedAt = time.Now().UTC().Format(time.RFC3339)
	}

	draining := alreadyDraining
	idleWait, idleSec := opts.effectiveIdleWait()

	// 4a. Optional idle-wait phase: allow normal traffic until the hub stays
	// continuously idle for idleWait, then atomically acquire the drain gate.
	if !draining && !opts.NoRestart && idleWait > 0 && m.drainHooks != nil && m.drainHooks.WaitIdle != nil {
		waitCtx := ctx
		var waitCancel context.CancelFunc
		if opts.DrainTimeoutSec > 0 {
			waitCtx, waitCancel = context.WithTimeout(ctx, time.Duration(opts.DrainTimeoutSec)*time.Second)
		}
		defer func() {
			if waitCancel != nil {
				waitCancel()
			}
		}()

		for {
			m.mu.Lock()
			m.state = StateWaitingIdle
			if m.drain == nil {
				m.drain = &DrainStatus{
					StartedAt:   startedAt,
					IdleSeconds: idleSec,
				}
			} else {
				m.drain.StartedAt = startedAt
				m.drain.IdleSeconds = idleSec
			}
			waitSnap := m.snapshotLocked()
			m.mu.Unlock()
			m.emit(waitSnap)

			waitErr := m.drainHooks.WaitIdle(waitCtx, idleWait, func(cur DrainStatus) {
				cur.StartedAt = startedAt
				cur.IdleSeconds = idleSec
				m.mu.Lock()
				if m.state == StateWaitingIdle {
					c := cur
					m.drain = &c
				}
				snap := m.snapshotLocked()
				m.mu.Unlock()
				m.emit(snap)
			})
			if waitErr != nil {
				cleanupStaged()
				if ctx.Err() != nil {
					m.cancelApplyCleanup(false)
					return
				}
				if errors.Is(waitErr, context.DeadlineExceeded) {
					m.failApply(&CheckError{
						Code:    ErrCodeDrainTimeout,
						Message: "timed out waiting for hub to become idle; update cancelled without interrupting running work",
						Err:     waitErr,
					}, false)
					return
				}
				m.failApply(waitErr, false)
				return
			}

			if m.drainHooks.BeginDrain != nil {
				act := m.drainHooks.BeginDrain("update")
				if act.Total() > 0 || act.PendingInputs > 0 {
					// Activity arrived right at the boundary; release gate and keep waiting.
					if m.drainHooks.EndDrain != nil {
						m.drainHooks.EndDrain()
					}
					continue
				}
				draining = true
				act.StartedAt = startedAt
				m.mu.Lock()
				m.state = StateDraining
				m.drain = &act
				drainSnap := m.snapshotLocked()
				m.mu.Unlock()
				m.emit(drainSnap)
			}
			break
		}
	}

	// 4b. L1 graceful drain: wait for all in-flight turns & tasks to finish without interrupting them.
	if !opts.NoRestart && m.drainHooks != nil && m.drainHooks.BeginDrain != nil {
		if !draining {
			initDrain := m.drainHooks.BeginDrain("update")
			initDrain.StartedAt = startedAt
			draining = true

			m.mu.Lock()
			m.state = StateDraining
			m.drain = &initDrain
			drainSnap := m.snapshotLocked()
			m.mu.Unlock()
			m.emit(drainSnap)
		}

		if m.drainHooks.WaitDrained != nil {
			drainCtx := ctx
			var drainCancel context.CancelFunc
			if opts.DrainTimeoutSec > 0 {
				drainCtx, drainCancel = context.WithTimeout(ctx, time.Duration(opts.DrainTimeoutSec)*time.Second)
			}
			waitErr := m.drainHooks.WaitDrained(drainCtx, func(cur DrainStatus) {
				cur.StartedAt = startedAt
				m.mu.Lock()
				if m.state == StateDraining {
					c := cur
					m.drain = &c
				}
				snap := m.snapshotLocked()
				m.mu.Unlock()
				m.emit(snap)
			})
			if drainCancel != nil {
				drainCancel()
			}
			if waitErr != nil {
				cleanupStaged()
				if ctx.Err() != nil {
					m.cancelApplyCleanup(draining)
					return
				}
				if errors.Is(waitErr, context.DeadlineExceeded) {
					m.failApply(&CheckError{
						Code:    ErrCodeDrainTimeout,
						Message: "timed out waiting for active tasks to finish; update cancelled without interrupting running work",
						Err:     waitErr,
					}, draining)
					return
				}
				m.failApply(waitErr, draining)
				return
			}
		}
	}

	// Final cancellation check before entering point-of-no-return swap + restart.
	if ctx.Err() != nil {
		cleanupStaged()
		m.cancelApplyCleanup(draining)
		return
	}

	// 5. Point of no return: mark restarting and swap into place.
	m.mu.Lock()
	m.state = StateRestarting
	m.drain = nil
	m.applyCancel = nil
	restartSnap := m.snapshotLocked()
	m.mu.Unlock()
	m.emit(restartSnap)

	if opts.NoRestart {
		switch target.Kind {
		case InstallKindBinary:
			backupPath, err := swapBinaryAtomic(stagedPath, target.Path)
			if err != nil {
				cleanupStaged()
				m.failApply(err, draining)
				return
			}
			if backupPath != "" {
				_ = os.Remove(backupPath)
			}
		case InstallKindMacOSApp:
			if err := ApplyAppSwapHelper(AppSwapHelperOptions{
				TargetApp: target.Path,
				StagedApp: stagedPath,
				StageDir:  stageDir,
				Relaunch:  false,
			}); err != nil {
				cleanupStaged()
				m.failApply(&CheckError{Code: ErrCodeApplyFailed, Message: err.Error(), Err: err}, draining)
				return
			}
		}

		m.mu.Lock()
		m.currentVersion = targetVer
		m.checker.CurrentVersion = targetVer
		m.restoreIdleStateLocked()
		m.state = StateUpToDate
		doneSnap := m.snapshotLocked()
		m.mu.Unlock()
		m.emit(doneSnap)
		return
	}

	var req RestartRequest
	switch target.Kind {
	case InstallKindBinary:
		backupPath, err := swapBinaryAtomic(stagedPath, target.Path)
		if err != nil {
			cleanupStaged()
			m.failApply(err, draining)
			return
		}
		targetPath := target.Path
		req = RestartRequest{
			Kind:       InstallKindBinary,
			TargetPath: targetPath,
			BackupPath: backupPath,
			NewVersion: targetVer,
			Exec: func() error {
				execErr := syscall.Exec(targetPath, os.Args, os.Environ())
				if execErr != nil && backupPath != "" {
					_ = os.Rename(backupPath, targetPath)
				}
				return execErr
			},
		}
	case InstallKindMacOSApp:
		logDir := ""
		if m.statePath != "" {
			logDir = filepath.Dir(m.statePath)
		}
		targetPath := target.Path
		staged := stagedPath
		sDir := stageDir
		req = RestartRequest{
			Kind:       InstallKindMacOSApp,
			TargetPath: targetPath,
			StagedPath: staged,
			StageDir:   sDir,
			NewVersion: targetVer,
			Exec: func() error {
				waitPIDs := []int{os.Getpid()}
				if ppid := os.Getppid(); ppid > 1 {
					waitPIDs = append(waitPIDs, ppid)
				}
				return spawnDetachedAppSwapHelper(staged, targetPath, sDir, logDir, waitPIDs)
			},
		}
	}

	if m.restartGrace > 0 {
		time.Sleep(m.restartGrace)
	}
	if m.onRestart != nil {
		m.onRestart(req)
	}
}
