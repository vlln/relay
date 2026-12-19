package store

import (
	"relay/internal/profile"
	"relay/internal/trace"
)

func (l *Log) Project(prof *profile.EffectiveProfile) ModelRequest {
	window, summary := l.activeProjectWindow()
	return trace.ProjectWindowWithBlobStrings(prof, window, summary, l.ReadBlobStringCached)
}

func (l *Log) activeProjectWindow() ([]Entry, string) {
	l.mu.RLock()
	needPrefix := len(l.branchPrefixOffset) > 0 && (l.header.HEAD.RecordID != nil || len(l.branchCompactions[l.header.HEAD.Branch]) == 0)
	if needPrefix {
		l.mu.RUnlock()
		l.mu.Lock()
		l.ensureAllBranchesLoadedLocked()
		l.mu.Unlock()
		l.mu.RLock()
	}
	defer l.mu.RUnlock()
	segs, total := l.walkBranchSegmentsLocked(l.activeLeafID)
	if len(segs) == 0 {
		return nil, ""
	}
	segByBranch := make(map[string]branchSeg, len(segs))
	for _, sg := range segs {
		segByBranch[sg.branch] = sg
	}
	resolveGlobal := func(id string) (int, bool) {
		if id == "" {
			return 0, false
		}
		lloc, ok := l.byID[id]
		if !ok {
			return 0, false
		}
		sg, ok := segByBranch[lloc.branch]
		if !ok || lloc.idx >= len(sg.entries) || sg.entries[lloc.idx].ID != id {
			return 0, false
		}
		return sg.base + lloc.idx, true
	}

	startIdx := 0
	var summary string
	for _, sg := range segs {
		for _, idx := range l.branchCompactions[sg.branch] {
			if idx >= len(sg.entries) {
				break
			}
			trace.ApplyCompactionCut(sg.entries[idx], sg.base+idx, &startIdx, &summary, resolveGlobal)
		}
	}
	windowLen := total - startIdx
	if windowLen <= 0 {
		return nil, summary
	}
	window := make([]Entry, 0, windowLen)
	for _, sg := range segs {
		sgEnd := sg.base + len(sg.entries)
		if sgEnd <= startIdx {
			continue
		}
		from := 0
		if startIdx > sg.base {
			from = startIdx - sg.base
		}
		window = append(window, sg.entries[from:]...)
	}
	return window, summary
}

