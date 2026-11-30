package fetchutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

var (
	// ErrSizeExceeded reports that a download or extracted entry exceeded its byte limit.
	ErrSizeExceeded = errors.New("size limit exceeded")
	// ErrChecksumMismatch reports that a computed SHA-256 digest did not match the expected digest.
	ErrChecksumMismatch = errors.New("sha256 mismatch")
	// ErrFileOp reports a local filesystem create/open/write/sync/close/chmod/rename/symlink error.
	ErrFileOp = errors.New("file operation failed")
)

// HTTPStatusError reports a non-2xx HTTP response status.
type HTTPStatusError struct {
	StatusCode int
	URL        string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("HTTP %d from %s", e.StatusCode, e.URL)
}

// FileOpError wraps a local filesystem operation error with its operation name.
type FileOpError struct {
	Op  string
	Err error
}

func (e *FileOpError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Op
}

func (e *FileOpError) Unwrap() error { return e.Err }

func (e *FileOpError) Is(target error) bool { return target == ErrFileOp }

// DownloadOptions configures DownloadToFile.
type DownloadOptions struct {
	Client         *http.Client
	URL            string
	DestPath       string
	UserAgent      string
	Accept         string
	Authorization  string
	ExpectedSize   int64
	ExpectedSHA256 string
	MaxBytes       int64
	FileMode       os.FileMode
	OnProgress     func(written, total int64)
}

// DownloadResult holds metadata from a completed download.
type DownloadResult struct {
	SHA256       string
	BytesWritten int64
	StatusCode   int
}

// VerifySHA256 compares actual and expected hex digests case-insensitively.
func VerifySHA256(actual, expected string) error {
	a := strings.TrimSpace(actual)
	e := strings.TrimSpace(expected)
	if !strings.EqualFold(a, e) {
		return fmt.Errorf("%w: got %s want %s", ErrChecksumMismatch, a, e)
	}
	return nil
}

// PercentProgress adapts byte-level download progress into throttled integer
// percentage callbacks (0..100) firing whenever progress advances by at least
// minStep percentage points or reaches 100%.
func PercentProgress(minStep int, onPct func(pct int)) func(written, total int64) {
	if onPct == nil {
		return nil
	}
	if minStep <= 0 {
		minStep = 1
	}
	lastPct := -1
	return func(written, total int64) {
		if total <= 0 {
			return
		}
		pct := int(written * 100 / total)
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		if pct != lastPct && (pct == 100 || pct-lastPct >= minStep) {
			lastPct = pct
			onPct(pct)
		}
	}
}

// DownloadToFile streams opts.URL to a temporary sibling file, computes SHA-256
// while enforcing opts.MaxBytes and context cancellation, optionally verifies
// opts.ExpectedSHA256, syncs to disk, and atomically renames into opts.DestPath.
// On any error, the temporary file is removed and opts.DestPath is not replaced.
func DownloadToFile(ctx context.Context, opts DownloadOptions) (DownloadResult, error) {
	if strings.TrimSpace(opts.DestPath) == "" {
		return DownloadResult{}, &FileOpError{Op: "create", Err: errors.New("destination path is required")}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, opts.URL, nil)
	if err != nil {
		return DownloadResult{}, err
	}
	if opts.UserAgent != "" {
		req.Header.Set("User-Agent", opts.UserAgent)
	}
	if opts.Accept != "" {
		req.Header.Set("Accept", opts.Accept)
	}
	if opts.Authorization != "" {
		req.Header.Set("Authorization", opts.Authorization)
	}

	baseClient := opts.Client
	if baseClient == nil {
		baseClient = http.DefaultClient
	}
	dlClient := *baseClient
	origCheckRedirect := baseClient.CheckRedirect
	// Strip Authorization header on cross-host or scheme-downgrade redirects
	// (e.g. GitHub API -> presigned S3 URL).
	dlClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) > 0 && (!strings.EqualFold(r.URL.Host, via[0].URL.Host) || !strings.EqualFold(r.URL.Scheme, via[0].URL.Scheme)) {
			r.Header.Del("Authorization")
		}
		if origCheckRedirect != nil {
			return origCheckRedirect(r, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}

	resp, err := dlClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return DownloadResult{}, ctx.Err()
		}
		return DownloadResult{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return DownloadResult{StatusCode: resp.StatusCode}, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			URL:        opts.URL,
		}
	}
	if opts.MaxBytes > 0 && resp.ContentLength > opts.MaxBytes {
		return DownloadResult{StatusCode: resp.StatusCode}, fmt.Errorf("%w (%d bytes)", ErrSizeExceeded, opts.MaxBytes)
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(opts.DestPath), ".download-*")
	if err != nil {
		return DownloadResult{StatusCode: resp.StatusCode}, &FileOpError{Op: "create", Err: err}
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	total := resp.ContentLength
	if total <= 0 {
		total = opts.ExpectedSize
	}

	hasher := sha256.New()
	var written int64
	buf := make([]byte, 64*1024)

	for {
		if err := ctx.Err(); err != nil {
			return DownloadResult{StatusCode: resp.StatusCode}, err
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			written += int64(n)
			if opts.MaxBytes > 0 && written > opts.MaxBytes {
				return DownloadResult{StatusCode: resp.StatusCode}, fmt.Errorf("%w (%d bytes)", ErrSizeExceeded, opts.MaxBytes)
			}
			if _, werr := tmpFile.Write(buf[:n]); werr != nil {
				return DownloadResult{StatusCode: resp.StatusCode}, &FileOpError{Op: "write", Err: werr}
			}
			_, _ = hasher.Write(buf[:n])
			if opts.OnProgress != nil {
				opts.OnProgress(written, total)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				return DownloadResult{StatusCode: resp.StatusCode}, ctx.Err()
			}
			return DownloadResult{StatusCode: resp.StatusCode}, rerr
		}
	}

	if err := tmpFile.Sync(); err != nil {
		return DownloadResult{StatusCode: resp.StatusCode}, &FileOpError{Op: "sync", Err: err}
	}
	if err := tmpFile.Close(); err != nil {
		return DownloadResult{StatusCode: resp.StatusCode}, &FileOpError{Op: "close", Err: err}
	}

	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	res := DownloadResult{
		SHA256:       actualSHA,
		BytesWritten: written,
		StatusCode:   resp.StatusCode,
	}
	if opts.ExpectedSHA256 != "" {
		if err := VerifySHA256(actualSHA, opts.ExpectedSHA256); err != nil {
			return res, err
		}
	}

	mode := opts.FileMode
	if mode == 0 {
		mode = 0o644
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return res, &FileOpError{Op: "chmod", Err: err}
	}
	if err := os.Rename(tmpPath, opts.DestPath); err != nil {
		return res, &FileOpError{Op: "rename", Err: err}
	}
	committed = true
	return res, nil
}

// WriteFileLimited copies up to maxBytes from r into destPath with mode,
// removing destPath if any write/sync/close/chmod error occurs or if r exceeds maxBytes.
func WriteFileLimited(destPath string, r io.Reader, maxBytes int64, mode os.FileMode, exclusive, syncFile bool) (int64, error) {
	flags := os.O_CREATE | os.O_WRONLY
	if exclusive {
		flags |= os.O_EXCL
	} else {
		flags |= os.O_TRUNC
	}
	if mode == 0 {
		mode = 0o644
	}
	out, err := os.OpenFile(destPath, flags, mode)
	if err != nil {
		return 0, &FileOpError{Op: "create", Err: err}
	}

	var n int64
	var copyErr error
	if maxBytes > 0 {
		n, copyErr = io.Copy(out, io.LimitReader(r, maxBytes+1))
	} else {
		n, copyErr = io.Copy(out, r)
	}
	var syncErr error
	if syncFile && copyErr == nil && (maxBytes <= 0 || n <= maxBytes) {
		syncErr = out.Sync()
	}
	closeErr := out.Close()

	if copyErr != nil {
		_ = os.Remove(destPath)
		return n, copyErr
	}
	if maxBytes > 0 && n > maxBytes {
		_ = os.Remove(destPath)
		return n, fmt.Errorf("%w (%d bytes)", ErrSizeExceeded, maxBytes)
	}
	if syncErr != nil {
		_ = os.Remove(destPath)
		return n, &FileOpError{Op: "sync", Err: syncErr}
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return n, &FileOpError{Op: "close", Err: closeErr}
	}
	if err := os.Chmod(destPath, mode); err != nil {
		_ = os.Remove(destPath)
		return n, &FileOpError{Op: "chmod", Err: err}
	}
	return n, nil
}
