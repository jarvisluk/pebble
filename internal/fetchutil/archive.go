package fetchutil

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

var (
	// ErrUnsafePath reports a path traversal, absolute path, or unsafe symlink target inside an archive.
	ErrUnsafePath = errors.New("unsafe archive path")
	// ErrArchiveEntryNotFound reports that no entry matched during targeted extraction.
	ErrArchiveEntryNotFound = errors.New("archive entry not found")
)

// ExtractOptions configures safe tar.gz and zip extraction.
type ExtractOptions struct {
	MaxFileBytes      int64
	RejectUnsafePaths bool
	RequireNonEmpty   bool
	AllowSymlinks     bool
	SyncFiles         bool
	Exclusive         bool
	Filter            func(entryPath, baseName string) bool
	FileMode          func(baseName string, archiveMode os.FileMode) os.FileMode
}

// CleanArchivePath validates and normalizes an archive entry path using forward slashes.
// It rejects empty paths, NUL bytes, absolute paths, Windows drive prefixes, and any ".." segment.
func CleanArchivePath(rawName string) (string, bool) {
	trimmed := strings.TrimSpace(rawName)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", false
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(norm, "/") || filepath.IsAbs(trimmed) || (len(norm) >= 2 && norm[1] == ':') {
		return "", false
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "" || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return cleaned, true
}

// SafeFlatDest validates rawName and resolves its basename safely inside destDir.
func SafeFlatDest(destDir, rawName string) (targetPath, baseName string, ok bool) {
	cleaned, valid := CleanArchivePath(rawName)
	if !valid {
		return "", "", false
	}
	base := path.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == "/" {
		return "", "", false
	}
	target := filepath.Join(destDir, base)
	rel, err := filepath.Rel(destDir, target)
	if err != nil || rel != base || filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
		return "", "", false
	}
	return target, base, true
}

// SafeFlatSymlinkTarget validates a symlink target for flat directory extraction,
// allowing only relative non-traversing targets and returning the safe basename.
func SafeFlatSymlinkTarget(rawLink string) (string, bool) {
	cleaned, ok := CleanArchivePath(rawLink)
	if !ok {
		return "", false
	}
	base := path.Base(cleaned)
	if base == "" || base == "." || base == ".." || base == "/" {
		return "", false
	}
	return base, true
}

func resolveExtractMode(opts ExtractOptions, base string, archiveMode os.FileMode) os.FileMode {
	if opts.FileMode != nil {
		return opts.FileMode(base, archiveMode)
	}
	if archiveMode&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func createSafeFlatSymlink(target, rawLink string, rejectUnsafe bool) error {
	linkTarget, ok := SafeFlatSymlinkTarget(rawLink)
	if !ok {
		if rejectUnsafe {
			return fmt.Errorf("%w %q", ErrUnsafePath, rawLink)
		}
		return nil
	}
	_ = os.Remove(target)
	if err := os.Symlink(linkTarget, target); err != nil {
		return &FileOpError{Op: "symlink", Err: err}
	}
	return nil
}

func walkTarGz(archivePath string, rejectUnsafe bool, fn func(hdr *tar.Header, r io.Reader, cleaned string) (stop bool, err error)) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return &FileOpError{Op: "open", Err: err}
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("invalid gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("invalid tar archive: %w", err)
		}
		cleaned, ok := CleanArchivePath(hdr.Name)
		if !ok {
			if rejectUnsafe {
				return fmt.Errorf("%w %q", ErrUnsafePath, hdr.Name)
			}
			continue
		}
		stop, err := fn(hdr, tr, cleaned)
		if err != nil || stop {
			return err
		}
	}
}

// ExtractSingleFromTarGz extracts the first matching regular file from archivePath into destPath.
// It returns ErrArchiveEntryNotFound if no matching entry exists.
func ExtractSingleFromTarGz(archivePath, destPath string, opts ExtractOptions) error {
	found := false
	err := walkTarGz(archivePath, opts.RejectUnsafePaths, func(hdr *tar.Header, r io.Reader, cleaned string) (bool, error) {
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return false, nil
		}
		base := path.Base(cleaned)
		if base == "" || base == "." || base == ".." || base == "/" {
			return false, nil
		}
		if opts.Filter != nil && !opts.Filter(cleaned, base) {
			return false, nil
		}
		if opts.RequireNonEmpty && hdr.Size <= 0 {
			return false, fmt.Errorf("invalid archive entry size %d", hdr.Size)
		}
		if opts.MaxFileBytes > 0 && hdr.Size > opts.MaxFileBytes {
			return false, fmt.Errorf("%w: invalid archive entry size %d", ErrSizeExceeded, hdr.Size)
		}

		mode := resolveExtractMode(opts, base, os.FileMode(hdr.Mode))
		n, err := WriteFileLimited(destPath, r, opts.MaxFileBytes, mode, opts.Exclusive, opts.SyncFiles)
		if err != nil {
			return false, err
		}
		if opts.RequireNonEmpty && n <= 0 {
			_ = os.Remove(destPath)
			return false, fmt.Errorf("invalid archive entry size %d", n)
		}
		found = true
		return true, nil
	})
	if err != nil {
		return err
	}
	if !found {
		return ErrArchiveEntryNotFound
	}
	return nil
}

// ExtractFlatTarGz extracts matching entries from a tar.gz archive flatly into destDir,
// enforcing path-traversal, symlink, and per-file byte limits.
func ExtractFlatTarGz(archivePath, destDir string, opts ExtractOptions) error {
	return walkTarGz(archivePath, opts.RejectUnsafePaths, func(hdr *tar.Header, r io.Reader, cleaned string) (bool, error) {
		target, base, ok := SafeFlatDest(destDir, cleaned)
		if !ok || (opts.Filter != nil && !opts.Filter(cleaned, base)) {
			return false, nil
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			if opts.MaxFileBytes > 0 && hdr.Size > opts.MaxFileBytes {
				return false, fmt.Errorf("%w (%d bytes)", ErrSizeExceeded, opts.MaxFileBytes)
			}
			mode := resolveExtractMode(opts, base, os.FileMode(hdr.Mode))
			_, err := WriteFileLimited(target, r, opts.MaxFileBytes, mode, false, opts.SyncFiles)
			return false, err
		case tar.TypeSymlink:
			if !opts.AllowSymlinks {
				return false, nil
			}
			return false, createSafeFlatSymlink(target, hdr.Linkname, opts.RejectUnsafePaths)
		}
		return false, nil
	})
}

// ExtractFlatZip extracts matching entries from a zip archive flatly into destDir,
// enforcing path-traversal, symlink, and per-file byte limits.
func ExtractFlatZip(archivePath, destDir string, opts ExtractOptions) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("invalid zip archive: %w", err)
	}
	defer zr.Close()

	for _, zf := range zr.File {
		cleaned, ok := CleanArchivePath(zf.Name)
		if !ok {
			if opts.RejectUnsafePaths {
				return fmt.Errorf("%w %q", ErrUnsafePath, zf.Name)
			}
			continue
		}
		if zf.FileInfo().IsDir() {
			continue
		}
		target, base, ok := SafeFlatDest(destDir, cleaned)
		if !ok || (opts.Filter != nil && !opts.Filter(cleaned, base)) {
			continue
		}

		if zf.Mode()&os.ModeSymlink != 0 {
			if !opts.AllowSymlinks {
				continue
			}
			rc, err := zf.Open()
			if err != nil {
				return fmt.Errorf("invalid zip archive: %w", err)
			}
			rawLink, readErr := io.ReadAll(io.LimitReader(rc, 4097))
			_ = rc.Close()
			if readErr != nil {
				return fmt.Errorf("invalid zip archive: %w", readErr)
			}
			if len(rawLink) > 4096 {
				if opts.RejectUnsafePaths {
					return fmt.Errorf("%w %q", ErrUnsafePath, zf.Name)
				}
				continue
			}
			if err := createSafeFlatSymlink(target, string(rawLink), opts.RejectUnsafePaths); err != nil {
				return err
			}
			continue
		}

		if opts.MaxFileBytes > 0 && zf.UncompressedSize64 > uint64(opts.MaxFileBytes) {
			return fmt.Errorf("%w (%d bytes)", ErrSizeExceeded, opts.MaxFileBytes)
		}
		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("invalid zip archive: %w", err)
		}
		mode := resolveExtractMode(opts, base, zf.Mode())
		_, writeErr := WriteFileLimited(target, rc, opts.MaxFileBytes, mode, false, opts.SyncFiles)
		_ = rc.Close()
		if writeErr != nil {
			return writeErr
		}
	}
	return nil
}
