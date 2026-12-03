package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"bot-hub/internal/state"
)

// ConflictDetail enriches a SyncConflict with concise previews of both versions for the client drawer.
type ConflictDetail struct {
	state.SyncConflict
	LocalPreview    string `json:"localPreview,omitempty"`
	ConflictPreview string `json:"conflictPreview,omitempty"`
	LocalSize       int64  `json:"localSize,omitempty"`
	ConflictSize    int64  `json:"conflictSize,omitempty"`
	LocalMTime      string `json:"localMtime,omitempty"`
	ConflictMTime   string `json:"conflictMtime,omitempty"`
}

const maxConflictPreviewBytes = 4096

// ReadConflictDetail reads metadata and truncated UTF-8 text previews for both the main file and conflict copy.
func ReadConflictDetail(projectRoot string, c state.SyncConflict, includePreview bool) ConflictDetail {
	d := ConflictDetail{SyncConflict: c}
	readOne := func(rel string) (preview string, size int64, mtime string) {
		if strings.TrimSpace(rel) == "" {
			return "", 0, ""
		}
		abs, err := safeJoin(projectRoot, rel)
		if err != nil {
			return "", 0, ""
		}
		fi, err := os.Lstat(abs)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return "", 0, ""
		}
		size = fi.Size()
		mtime = fi.ModTime().UTC().Format(time.RFC3339)
		if !includePreview {
			return "", size, mtime
		}
		f, err := os.Open(abs)
		if err != nil {
			return "", size, mtime
		}
		raw, err := io.ReadAll(io.LimitReader(f, maxConflictPreviewBytes))
		_ = f.Close()
		if err != nil {
			return "", size, mtime
		}
		if size > int64(len(raw)) {
			// Trim an incomplete multi-byte UTF-8 rune split across the preview byte boundary.
			for trim := 1; trim <= 3 && trim <= len(raw); trim++ {
				tail := raw[len(raw)-trim:]
				if utf8.RuneStart(tail[0]) {
					if !utf8.FullRune(tail) {
						raw = raw[:len(raw)-trim]
					}
					break
				}
			}
		}
		if utf8.Valid(raw) {
			preview = string(raw)
		}
		return preview, size, mtime
	}
	d.LocalPreview, d.LocalSize, d.LocalMTime = readOne(c.Path)
	d.ConflictPreview, d.ConflictSize, d.ConflictMTime = readOne(c.ConflictPath)
	return d
}

// ResolveConflict applies a lossless 3-way user decision ("keep_local" | "keep_conflict" | "keep_both")
// on disk, updates vector clock tracking, and marks the conflict resolved in SQLite.
func ResolveConflict(projectRoot, hostID string, store *state.Store, conflictID, action string) (state.SyncConflict, error) {
	if store == nil {
		return state.SyncConflict{}, errors.New("state store unavailable")
	}
	c, ok, err := store.GetSyncConflict(conflictID)
	if err != nil {
		return state.SyncConflict{}, err
	}
	if !ok {
		return state.SyncConflict{}, fmt.Errorf("sync conflict %q not found", conflictID)
	}

	act := strings.ToLower(strings.TrimSpace(action))
	switch act {
	case "keep_local", "keep_winner":
		act = "keep_local"
		if strings.TrimSpace(c.ConflictPath) != "" {
			if abs, jerr := safeJoin(projectRoot, c.ConflictPath); jerr == nil {
				_ = os.Remove(abs)
			}
		}
	case "keep_conflict":
		mainAbs, err := safeJoin(projectRoot, c.Path)
		if err != nil {
			return state.SyncConflict{}, err
		}
		conflictAbs, err := safeJoin(projectRoot, c.ConflictPath)
		if err != nil {
			return state.SyncConflict{}, err
		}
		data, err := os.ReadFile(conflictAbs)
		if err != nil {
			return state.SyncConflict{}, fmt.Errorf("read conflict copy: %w", err)
		}
		now := time.Now().UTC()
		if err := atomicWriteFile(mainAbs, data, 0o644, now); err != nil {
			return state.SyncConflict{}, err
		}
		_ = os.Remove(conflictAbs)

		// Bump vector clock on main file so the resolved content propagates cleanly to peers.
		sum := sha256.Sum256(data)
		sha := hex.EncodeToString(sum[:])
		var vc VectorClock
		if rec, exists, _ := store.GetSyncFile(c.Path); exists {
			vc = ParseVectorClock(rec.VCJSON)
		}
		if vc == nil {
			vc = make(VectorClock)
		}
		vc = vc.Increment(hostID)
		_ = store.UpsertSyncFile(state.SyncFileRecord{
			Path:      c.Path,
			SHA256:    sha,
			Size:      int64(len(data)),
			MTimeUnix: now.Unix(),
			Deleted:   false,
			VCJSON:    vc.MarshalJSONString(),
			UpdatedBy: hostID,
			UpdatedAt: now.Format(time.RFC3339),
		})
	case "keep_both":
		// Preserve both files on disk and simply mark the conflict reviewed/resolved.
	default:
		return state.SyncConflict{}, fmt.Errorf("invalid conflict resolution action %q (want keep_local, keep_conflict, or keep_both)", action)
	}

	return store.ResolveSyncConflict(conflictID, act)
}
