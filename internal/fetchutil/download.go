package fetchutil

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	// ErrSizeExceeded reports that a download or extracted entry exceeded its byte limit.
	ErrSizeExceeded = errors.New("size limit exceeded")
	// ErrChecksumMismatch reports that a computed SHA-256 digest did not match the expected digest.
	ErrChecksumMismatch = errors.New("sha256 mismatch")
	// ErrFileOp reports a local filesystem create/open/write/sync/close/chmod/rename/symlink error.
	ErrFileOp = errors.New("file operation failed")
	// ErrBlockedAddress reports a download or redirect targeting a private, loopback, link-local, or otherwise disallowed IP/host.
	ErrBlockedAddress = errors.New("blocked private or disallowed address")
	// ErrInsecureRedirect reports a disallowed redirect (such as https -> http downgrade or non-http(s) scheme).
	ErrInsecureRedirect = errors.New("disallowed redirect")
)

var disallowedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 CGNAT / Tailscale
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved + broadcast
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"),  // NAT64 local-use prefix
	netip.MustParsePrefix("100::/64"),        // discard-only
	netip.MustParsePrefix("2001:db8::/32"),   // documentation
}

// ValidatePublicIP rejects loopback, private, link-local (including cloud IMDS 169.254.169.254),
// multicast, unspecified, CGNAT, NAT64, and reserved IPv4/IPv6 addresses.
func ValidatePublicIP(ip net.IP) error {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("%w: invalid IP %q", ErrBlockedAddress, ip.String())
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		!addr.IsGlobalUnicast() {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, addr.String())
	}
	for _, pfx := range disallowedPrefixes {
		if pfx.Contains(addr) {
			return fmt.Errorf("%w: %s", ErrBlockedAddress, addr.String())
		}
	}
	return nil
}

// ValidateRemoteURL validates scheme (http/https) and host safety for remote HTTP requests.
// When allowPrivate is false, it also rejects localhost/local/internal names, IPv6 zone IDs,
// and literal non-public IP addresses before any network dial occurs.
func ValidateRemoteURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported URL scheme %q", ErrInsecureRedirect, u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return nil, fmt.Errorf("invalid URL: missing host")
	}
	if allowPrivate {
		return u, nil
	}
	if strings.Contains(host, "%") {
		return nil, fmt.Errorf("%w: IPv6 zone ID not allowed in %q", ErrBlockedAddress, host)
	}
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" ||
		strings.HasSuffix(lower, ".localhost") ||
		strings.HasSuffix(lower, ".local") ||
		strings.HasSuffix(lower, ".internal") {
		return nil, fmt.Errorf("%w: host %q is not allowed", ErrBlockedAddress, host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if err := ValidatePublicIP(ip); err != nil {
			return nil, err
		}
	}
	return u, nil
}

type allowedProxyAddrKey struct{}

// SafeDialContext wraps a TCP dialer with dial-time DNS resolution and public-IP validation
// to defeat SSRF and DNS rebinding (TOCTOU) by dialing only validated IP literals.
func SafeDialContext(baseDial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if baseDial == nil {
		d := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		baseDial = d.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		// If this request is routed through an explicitly configured HTTP/SOCKS proxy,
		// permit dialing the proxy endpoint itself while ValidateRemoteURL still guards the target URL.
		if allowedProxy, ok := ctx.Value(allowedProxyAddrKey{}).(string); ok && allowedProxy != "" && strings.EqualFold(addr, allowedProxy) {
			return baseDial(ctx, network, addr)
		}

		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address %q", ErrBlockedAddress, addr)
		}
		if host == "" || strings.Contains(host, "%") {
			return nil, fmt.Errorf("%w: invalid host %q", ErrBlockedAddress, host)
		}
		if ip := net.ParseIP(host); ip != nil {
			if err := ValidatePublicIP(ip); err != nil {
				return nil, err
			}
			return baseDial(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: no IP addresses resolved for %q", ErrBlockedAddress, host)
		}
		// Reject if any resolved address is non-public to prevent dual-homed/rebinding bypasses.
		for _, ipAddr := range ips {
			if err := ValidatePublicIP(ipAddr.IP); err != nil {
				return nil, fmt.Errorf("resolved %q to %w", host, err)
			}
		}
		var lastErr error
		for _, ipAddr := range ips {
			conn, derr := baseDial(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
}

type safeRoundTripper struct {
	rt           http.RoundTripper
	proxyFn      func(*http.Request) (*url.URL, error)
	allowPrivate bool
}

func (s *safeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, err := ValidateRemoteURL(req.URL.String(), s.allowPrivate); err != nil {
		return nil, err
	}
	if !s.allowPrivate && s.proxyFn != nil {
		if pURL, err := s.proxyFn(req); err == nil && pURL != nil && pURL.Host != "" {
			proxyAddr := pURL.Host
			if _, _, splitErr := net.SplitHostPort(proxyAddr); splitErr != nil {
				switch strings.ToLower(pURL.Scheme) {
				case "https":
					proxyAddr = net.JoinHostPort(pURL.Hostname(), "443")
				case "socks5", "socks5h":
					proxyAddr = net.JoinHostPort(pURL.Hostname(), "1080")
				default:
					proxyAddr = net.JoinHostPort(pURL.Hostname(), "80")
				}
			}
			req = req.Clone(context.WithValue(req.Context(), allowedProxyAddrKey{}, proxyAddr))
		}
	}
	return s.rt.RoundTrip(req)
}

// WrapSafeTransport clones baseRT (if *http.Transport) and enforces dial-time public IP validation
// when allowPrivate is false, without mutating the caller's transport.
func WrapSafeTransport(baseRT http.RoundTripper, allowPrivate bool) http.RoundTripper {
	if baseRT == nil {
		baseRT = http.DefaultTransport
	}
	if allowPrivate {
		return baseRT
	}
	if tr, ok := baseRT.(*http.Transport); ok {
		cloned := tr.Clone()
		cloned.DialContext = SafeDialContext(cloned.DialContext)
		return &safeRoundTripper{
			rt:           cloned,
			proxyFn:      cloned.Proxy,
			allowPrivate: false,
		}
	}
	return &safeRoundTripper{
		rt:           baseRT,
		allowPrivate: false,
	}
}

// SafeCheckRedirect enforces redirect safety:
//   - Allows only http/https schemes.
//   - Rejects https -> http scheme downgrades across any hop.
//   - Enforces ValidateRemoteURL (blocking private/loopback hosts when !allowPrivate).
//   - Strips Authorization, Cookie, and Proxy-Authorization on any host or scheme change.
//   - Caps redirect chains at 10 hops (and delegates to orig if non-nil).
func SafeCheckRedirect(allowPrivate bool, orig func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if _, err := ValidateRemoteURL(r.URL.String(), allowPrivate); err != nil {
			return err
		}
		for _, prev := range via {
			if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(r.URL.Scheme, "https") {
				return fmt.Errorf("%w: refusing https to %s downgrade redirect", ErrInsecureRedirect, r.URL.Scheme)
			}
		}
		if len(via) > 0 {
			first := via[0].URL
			last := via[len(via)-1].URL
			sameOrigin := strings.EqualFold(r.URL.Host, first.Host) &&
				strings.EqualFold(r.URL.Scheme, first.Scheme) &&
				strings.EqualFold(r.URL.Host, last.Host) &&
				strings.EqualFold(r.URL.Scheme, last.Scheme)
			if !sameOrigin {
				r.Header.Del("Authorization")
				r.Header.Del("Cookie")
				r.Header.Del("Proxy-Authorization")
			}
		}
		if orig != nil {
			return orig(r, via)
		}
		return nil
	}
}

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
	// AllowPrivateHosts opts out of dial-time private/loopback/link-local/IMDS IP blocking.
	// Use ONLY for explicit local unit tests (e.g. httptest.NewServer).
	AllowPrivateHosts bool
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
	if _, err := ValidateRemoteURL(opts.URL, opts.AllowPrivateHosts); err != nil {
		return DownloadResult{}, err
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
	// Never carry ambient cookies across download hops or redirects.
	dlClient.Jar = nil
	dlClient.Transport = WrapSafeTransport(baseClient.Transport, opts.AllowPrivateHosts)
	dlClient.CheckRedirect = SafeCheckRedirect(opts.AllowPrivateHosts, baseClient.CheckRedirect)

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

// WriteFileLimited copies up to maxBytes from r into destPath with mode.
// When exclusive is true, O_EXCL is used so existing files/symlinks fail without overwrite.
// When exclusive is false, existing symlinks at destPath are rejected and writes occur
// atomically via a sibling temporary file + os.Rename so failures never truncate destPath.
func WriteFileLimited(destPath string, r io.Reader, maxBytes int64, mode os.FileMode, exclusive, syncFile bool) (int64, error) {
	if mode == 0 {
		mode = 0o644
	}
	if exclusive {
		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode)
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

	// Non-exclusive mode: never follow or overwrite a symlink at destPath.
	if fi, err := os.Lstat(destPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return 0, &FileOpError{Op: "create", Err: fmt.Errorf("%w: refusing to overwrite symlink %q", ErrUnsafePath, destPath)}
		}
		if fi.IsDir() {
			return 0, &FileOpError{Op: "create", Err: fmt.Errorf("destination %q is a directory", destPath)}
		}
	}

	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".write-*")
	if err != nil {
		return 0, &FileOpError{Op: "create", Err: err}
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	var n int64
	var copyErr error
	if maxBytes > 0 {
		n, copyErr = io.Copy(tmp, io.LimitReader(r, maxBytes+1))
	} else {
		n, copyErr = io.Copy(tmp, r)
	}
	if copyErr != nil {
		return n, copyErr
	}
	if maxBytes > 0 && n > maxBytes {
		return n, fmt.Errorf("%w (%d bytes)", ErrSizeExceeded, maxBytes)
	}
	if syncFile {
		if err := tmp.Sync(); err != nil {
			return n, &FileOpError{Op: "sync", Err: err}
		}
	}
	if err := tmp.Close(); err != nil {
		return n, &FileOpError{Op: "close", Err: err}
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return n, &FileOpError{Op: "chmod", Err: err}
	}
	// Re-check destination immediately prior to rename so a concurrent symlink swap is rejected.
	if fi, err := os.Lstat(destPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return n, &FileOpError{Op: "rename", Err: fmt.Errorf("%w: refusing to overwrite symlink %q", ErrUnsafePath, destPath)}
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return n, &FileOpError{Op: "rename", Err: err}
	}
	committed = true
	return n, nil
}
