package fuse

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func parseConflictMarkers(data []byte) (baseExists bool, base []byte, ours []byte, theirs []byte, ok bool) {
	lines := strings.SplitAfter(string(data), "\n")
	var oursBuf, baseBuf, theirsBuf strings.Builder
	inOurs, inBase, inTheirs := false, false, false
	sawStart, sawEnd, sawBase := false, false, false
	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(trimmed, "<<<<<<< MONOFS-LOCAL"):
			inOurs, inBase, inTheirs = true, false, false
			sawStart = true
		case strings.HasPrefix(trimmed, "||||||| BASE"):
			inOurs, inBase, inTheirs = false, true, false
			sawBase = true
		case strings.TrimSpace(trimmed) == "=======":
			inOurs, inBase, inTheirs = false, false, true
		case strings.HasPrefix(trimmed, ">>>>>>> MONOFS-UPSTREAM"):
			inOurs, inBase, inTheirs = false, false, false
			sawEnd = true
		default:
			switch {
			case inOurs:
				oursBuf.WriteString(line)
			case inBase:
				baseBuf.WriteString(line)
			case inTheirs:
				theirsBuf.WriteString(line)
			}
		}
	}
	if !sawStart || !sawEnd {
		return false, nil, nil, nil, false
	}
	return sawBase, []byte(baseBuf.String()), []byte(oursBuf.String()), []byte(theirsBuf.String()), true
}

func (h *SessionSocketHandler) handleKegResolve(rawPaths []string, rawSide string, stage bool) SessionResponse {
	if !h.sessionMgr.HasActiveSession() {
		return SessionResponse{Success: false, Error: "no active session"}
	}
	side := strings.ToLower(strings.TrimSpace(rawSide))
	if side != "ours" && side != "theirs" && side != "base" {
		return SessionResponse{Success: false, Error: "resolve side must be ours, theirs, or base"}
	}
	requested := normalizeKegPaths(rawPaths)
	matches := func(path string) bool {
		if len(requested) == 0 {
			return true
		}
		for _, req := range requested {
			if req == "" || requestedPathMatchesChange(req, path) {
				return true
			}
		}
		return false
	}
	conflicts, err := h.sessionMgr.ListSessionConflicts()
	if err != nil {
		return SessionResponse{Success: false, Error: err.Error()}
	}
	if len(conflicts) == 0 {
		return SessionResponse{Success: false, Error: "no unresolved conflicts"}
	}
	resolved := 0
	changed := make([]string, 0)
	for _, c := range conflicts {
		if !matches(c.Path) {
			continue
		}
		baseExists, base := c.BaseExists, c.BaseContent
		oursExists, ours := c.OursExists, c.OursContent
		theirsExists, theirs := c.TheirsExists, c.TheirsContent
		if !c.SidesCaptured {
			localPath, pathErr := h.sessionMgr.GetLocalPath(c.Path)
			if pathErr != nil {
				return SessionResponse{Success: false, Error: pathErr.Error()}
			}
			data, readErr := os.ReadFile(localPath)
			if readErr != nil {
				return SessionResponse{Success: false, Error: fmt.Sprintf("conflict %s sides unavailable: %v; edit the file and run 'keg add %s'", c.Path, readErr, c.Path)}
			}
			bE, b, o, t, ok := parseConflictMarkers(data)
			if !ok {
				return SessionResponse{Success: false, Error: fmt.Sprintf("conflict %s has no conflict markers/sides; edit the file and run 'keg add %s'", c.Path, c.Path)}
			}
			baseExists, base = bE, b
			oursExists, ours = true, o
			theirsExists, theirs = true, t
		}

		var exists bool
		var content []byte
		switch side {
		case "ours":
			exists, content = oursExists, ours
		case "theirs":
			exists, content = theirsExists, theirs
		case "base":
			exists, content = baseExists, base
		}

		localPath, err := h.sessionMgr.GetLocalPath(c.Path)
		if err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
		db := h.sessionMgr.GetOverlayDB()
		if db == nil {
			return SessionResponse{Success: false, Error: "overlay database unavailable"}
		}
		if exists {
			if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
				return SessionResponse{Success: false, Error: err.Error()}
			}
			mode := os.FileMode(0o644)
			if info, statErr := os.Stat(localPath); statErr == nil {
				mode = info.Mode()
			}
			if err := os.WriteFile(localPath, content, mode); err != nil {
				return SessionResponse{Success: false, Error: err.Error()}
			}
			changeType := ChangeCreate
			if baseExists {
				changeType = ChangeModify
			}
			if err := h.sessionMgr.TrackChange(changeType, c.Path, ""); err != nil {
				return SessionResponse{Success: false, Error: err.Error()}
			}
			_ = db.UnmarkDeleted(c.Path)
		} else {
			_ = os.Remove(localPath)
			_ = db.DeleteFile(c.Path)
			if strings.Contains(c.Reason, "local delete") {
				if err := db.MarkDeletedWithType(c.Path, ChangeDelete); err != nil {
					return SessionResponse{Success: false, Error: err.Error()}
				}
			} else {
				_ = db.UnmarkDeleted(c.Path)
				_ = db.DeleteStagedEntry(c.Path)
			}
		}
		if err := h.sessionMgr.ClearSessionConflict(c.Path); err != nil {
			return SessionResponse{Success: false, Error: err.Error()}
		}
		if stage {
			addResp := h.handleAdd([]string{c.Path})
			if !addResp.Success && !strings.Contains(strings.ToLower(addResp.Error), "no pending source changes") {
				h.logger.Warn("stage resolved path failed", "path", c.Path, "error", addResp.Error)
			}
		}
		changed = append(changed, c.Path)
		resolved++
	}
	if resolved == 0 {
		return SessionResponse{Success: false, Error: "no unresolved conflicts matched the requested paths"}
	}
	h.invalidateKegPaths(changed)
	return SessionResponse{
		Success: true,
		Message: fmt.Sprintf("resolved %d conflict(s) using %s", resolved, side),
	}
}
