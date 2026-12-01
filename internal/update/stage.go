package update

import (
	"bot-hub/internal/fetchutil"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxBinaryExtractBytes = 256 << 20 // 256 MiB
	binaryVerifyTimeout   = 15 * time.Second
	codesignVerifyTimeout = 15 * time.Second
)

func randomHexToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func cleanupStagedArtifact(stageDir, stagedPath string) {
	if stageDir != "" {
		_ = os.RemoveAll(stageDir)
	} else if stagedPath != "" {
		_ = os.Remove(stagedPath)
	}
}

func extractBinaryFromTarGz(archivePath, destDir string) (string, error) {
	stagedPath := filepath.Join(destDir, ".pebble-update-"+randomHexToken(6))
	err := fetchutil.ExtractSingleFromTarGz(archivePath, stagedPath, fetchutil.ExtractOptions{
		MaxFileBytes:      maxBinaryExtractBytes,
		RejectUnsafePaths: true,
		RequireNonEmpty:   true,
		SyncFiles:         true,
		Exclusive:         true,
		Filter:            func(_, base string) bool { return base == "pebble" },
		FileMode:          func(string, os.FileMode) os.FileMode { return 0o755 },
	})
	if err != nil {
		if errors.Is(err, fetchutil.ErrArchiveEntryNotFound) {
			return "", &CheckError{Code: ErrCodeVerifyFailed, Message: "pebble binary not found inside release archive"}
		}
		if errors.Is(err, fetchutil.ErrSizeExceeded) {
			return "", &CheckError{Code: ErrCodeVerifyFailed, Message: "extracted binary exceeds maximum size"}
		}
		var fileErr *fetchutil.FileOpError
		if errors.As(err, &fileErr) {
			if fileErr.Op == "create" {
				return "", &CheckError{Code: ErrCodeNotWritable, Message: fmt.Sprintf("cannot stage binary in %s: %v", destDir, fileErr.Err), Err: fileErr.Err}
			}
			return "", &CheckError{Code: ErrCodeApplyFailed, Message: fileErr.Error(), Err: fileErr.Err}
		}
		return "", &CheckError{Code: ErrCodeVerifyFailed, Message: err.Error(), Err: err}
	}
	return stagedPath, nil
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
	if _, err := fetchutil.WriteFileLimited(stagedPath, in, maxBinaryExtractBytes, 0o755, true, true); err != nil {
		if errors.Is(err, fetchutil.ErrSizeExceeded) {
			return "", &CheckError{Code: ErrCodeInvalidLocalArtifact, Message: "local binary exceeds maximum size"}
		}
		var fileErr *fetchutil.FileOpError
		if errors.As(err, &fileErr) && fileErr.Op == "create" {
			return "", &CheckError{Code: ErrCodeNotWritable, Message: fmt.Sprintf("cannot stage binary in %s: %v", destDir, fileErr.Err), Err: fileErr.Err}
		}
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

func verifyStagedMacOSApp(ctx context.Context, stagedApp, expectedVersion string, skipCodesign bool) (string, error) {
	if !skipCodesign {
		if err := verifyMacOSAppCodesign(ctx, stagedApp); err != nil {
			return "", err
		}
	}
	bundledBin := filepath.Join(stagedApp, "Contents", "Resources", "bin", "pebble")
	return verifyPebbleBinary(ctx, bundledBin, expectedVersion)
}

func stageAndVerifyReleaseArchive(ctx context.Context, archivePath string, target InstallTarget, targetVer string, skipCodesign bool) (stageDir, stagedPath string, err error) {
	switch target.Kind {
	case InstallKindBinary:
		stagedPath, err = extractBinaryFromTarGz(archivePath, filepath.Dir(target.Path))
		if err != nil {
			return "", "", err
		}
		if _, err := verifyPebbleBinary(ctx, stagedPath, targetVer); err != nil {
			cleanupStagedArtifact("", stagedPath)
			return "", "", err
		}
		return "", stagedPath, nil
	case InstallKindMacOSApp:
		stageDir, stagedPath, err = extractMacOSAppFromZip(ctx, archivePath, filepath.Dir(target.Path))
		if err != nil {
			cleanupStagedArtifact(stageDir, stagedPath)
			return "", "", err
		}
		if _, err := verifyStagedMacOSApp(ctx, stagedPath, targetVer, skipCodesign); err != nil {
			cleanupStagedArtifact(stageDir, stagedPath)
			return "", "", err
		}
		return stageDir, stagedPath, nil
	default:
		return "", "", &CheckError{Code: ErrCodeSelfUpdateUnsupported, Message: "unsupported install target kind"}
	}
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
		targetVer, err = verifyStagedMacOSApp(ctx, stagedPath, "", skipCodesign)
		if err != nil {
			cleanupStagedArtifact(stageDir, stagedPath)
			return "", "", "", err
		}
		return stageDir, stagedPath, targetVer, nil
	default:
		return "", "", "", &CheckError{Code: ErrCodeSelfUpdateUnsupported, Message: "unsupported install target kind"}
	}
}
