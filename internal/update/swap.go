package update

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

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
