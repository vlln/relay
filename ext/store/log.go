// Package trace implements the AHS v4-aligned multi-branch session directory store
// (manifest.json + records/<branch>.jsonl + blobs/sha256-<hex>), content-addressed
// blob externalization, lossless context projection, and static cross-profile forking.
package store

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

var encodeBufPool = sync.Pool{
	New: func() any { return bytes.NewBuffer(make([]byte, 0, 4096)) },
}

type Log struct {
	mu                 sync.RWMutex
	dir                string
	lockFile           *os.File
	repairOnOpen       bool
	activeFile         *os.File
	activeFileBranch   string
	blobThreshold      int
	blobCache          *blobCache
	header             SessionHeader
	branches           map[string][]Entry // branchName -> linear entries loaded on demand or active chain
	branchLoaded       map[string]bool
	branchCompactions  map[string][]int
	branchPrefixOffset map[string]int64
	byID               map[string]entryLoc
	activeLeafID       string
	branchesFile       *os.File
	nextBranchSeq      int
}

type entryLoc struct {
	branch string
	idx    int
}

func sessionDirFromPath(p string) string {
	base := filepath.Base(p)
	if base == "events.jsonl" || base == "manifest.json" {
		return filepath.Dir(p)
	}
	return p
}

// SetBlobThreshold overrides the externalization threshold in bytes (defaults to 64 KiB).
func (l *Log) SetBlobThreshold(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > 0 {
		l.blobThreshold = n
	}
}

// Dir returns the session directory path.
func (l *Log) Dir() string { return l.dir }

// Close releases the active branch file descriptor and OS-level exclusive session lock.
func (l *Log) Close() error {
	l.mu.Lock()
	f := l.lockFile
	l.lockFile = nil
	af := l.activeFile
	l.activeFile = nil
	l.activeFileBranch = ""
	bf := l.branchesFile
	l.branchesFile = nil
	l.mu.Unlock()
	if af != nil {
		_ = af.Close()
	}
	if bf != nil {
		_ = bf.Close()
	}
	return releaseSessionLock(f)
}

// OpenOrCreate acquires an exclusive OS-level session lock and loads or initializes a
// multi-branch session directory (manifest.json + records/main.jsonl + blobs/).
func OpenOrCreate(path, sessionID, profileFingerprint string) (*Log, error) {
	dir := sessionDirFromPath(path)
	lockFile, err := acquireSessionLock(dir)
	if err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(dir, "manifest.json")
	if _, err := os.Stat(manifestPath); os.IsNotExist(err) {
		now := NowTS()
		hdr := SessionHeader{
			Type:               TypeSession,
			Version:            3,
			ID:                 sessionID,
			TS:                 now,
			ProfileFingerprint: profileFingerprint,
			Branches: map[string]BranchMeta{
				"main": {ParentBranch: nil, ParentRecordID: nil, CreatedAt: now},
			},
			HEAD: HeadPointer{Branch: "main"},
		}
		if err := os.MkdirAll(filepath.Join(dir, "records"), 0o755); err != nil {
			_ = releaseSessionLock(lockFile)
			return nil, fmt.Errorf("create records dir: %w", err)
		}
		if err := writeManifestAtomic(manifestPath, hdr); err != nil {
			_ = releaseSessionLock(lockFile)
			return nil, fmt.Errorf("write manifest.json: %w", err)
		}
		if err := seedBranchesAndHead(dir, hdr.Branches["main"], hdr.HEAD); err != nil {
			_ = releaseSessionLock(lockFile)
			return nil, fmt.Errorf("init branches/HEAD: %w", err)
		}
		return &Log{
			dir:                dir,
			lockFile:           lockFile,
			repairOnOpen:       true,
			blobThreshold:      DefaultBlobThreshold,
			blobCache:          newBlobCache(defaultBlobCacheBytes),
			header:             hdr,
			branches:           map[string][]Entry{"main": nil},
			branchLoaded:       map[string]bool{"main": true},
			branchCompactions:  make(map[string][]int),
			branchPrefixOffset: make(map[string]int64),
			byID:               make(map[string]entryLoc),
		}, nil
	}
	l, err := openInternal(dir, true)
	if err != nil {
		_ = releaseSessionLock(lockFile)
		return nil, err
	}
	if l.header.ProfileFingerprint != profileFingerprint {
		_ = releaseSessionLock(lockFile)
		return nil, fmt.Errorf("%w: session has %s, loaded profile has %s", ErrProfileMismatch,
			l.header.ProfileFingerprint, profileFingerprint)
	}
	l.lockFile = lockFile
	return l, nil
}

// Open loads an existing session directory tear-safely and strictly read-only on disk.
// On cold start it loads ONLY the active branch ancestry chain (skipping dead rewind branches
// and never reading blobs/ from disk).
func Open(path string) (*Log, error) {
	return openInternal(path, false)
}

func openInternal(path string, repairOnOpen bool) (*Log, error) {
	dir := sessionDirFromPath(path)
	manifestBytes, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var hdr SessionHeader
	if err := json.Unmarshal(manifestBytes, &hdr); err != nil || hdr.Type != TypeSession {
		return nil, fmt.Errorf("invalid session manifest in %s", dir)
	}
	hdr.Branches = make(map[string]BranchMeta)
	if err := loadBranchesLog(dir, hdr.Branches, repairOnOpen); err != nil {
		return nil, fmt.Errorf("load branches.jsonl in %s: %w", dir, err)
	}
	if len(hdr.Branches) == 0 {
		return nil, fmt.Errorf("branches.jsonl missing or empty in %s", dir)
	}
	head, err := readHeadFileStrict(dir)
	if err != nil {
		return nil, fmt.Errorf("read HEAD in %s: %w", dir, err)
	}
	hdr.HEAD = head
	if _, ok := hdr.Branches[hdr.HEAD.Branch]; !ok {
		return nil, fmt.Errorf("HEAD branch %q not found in branches.jsonl of %s", hdr.HEAD.Branch, dir)
	}
	nextSeq := maxBranchSeq(hdr.Branches)

	l := &Log{
		dir:                dir,
		repairOnOpen:       repairOnOpen,
		blobThreshold:      DefaultBlobThreshold,
		blobCache:          newBlobCache(defaultBlobCacheBytes),
		header:             hdr,
		branches:           make(map[string][]Entry),
		branchLoaded:       make(map[string]bool),
		branchCompactions:  make(map[string][]int),
		branchPrefixOffset: make(map[string]int64),
		byID:               make(map[string]entryLoc),
		nextBranchSeq:      nextSeq,
	}

	// Load only the active branch ancestry chain on Open() so dead branches are never scanned.
	chain, err := l.branchChainLocked(hdr.HEAD.Branch)
	if err != nil {
		return nil, err
	}
	for _, br := range chain {
		if br == hdr.HEAD.Branch && hdr.HEAD.RecordID == nil {
			if loaded, err := l.tryLoadBranchCompactedTailLocked(br); err != nil {
				return nil, err
			} else if loaded {
				continue
			}
		}
		if err := l.loadBranchLocked(br); err != nil {
			return nil, err
		}
	}
	l.activeLeafID = l.resolveHeadLeafLocked()
	return l, nil
}

func parseBranchLines(p string, data []byte, allowTrailingTear bool) ([]Entry, []int, int, bool, error) {
	approxLines := bytes.Count(data, []byte{'\n'}) + 1
	entries := make([]Entry, 0, approxLines)
	var compactions []int
	lineNum := 0
	offset := 0
	validBytes := 0
	torn := false
	for offset < len(data) {
		rest := data[offset:]
		var line []byte
		var nextOffset int
		if nl := bytes.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			nextOffset = offset + nl + 1
		} else {
			line = rest
			nextOffset = len(data)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			offset = nextOffset
			validBytes = offset
			continue
		}
		lineNum++
		var e Entry
		if err := json.Unmarshal(trimmed, &e); err != nil {
			if allowTrailingTear && len(bytes.TrimSpace(data[nextOffset:])) == 0 {
				torn = true
				break // tear-safe: discard incomplete trailing line
			}
			return nil, nil, 0, false, fmt.Errorf("corrupted JSON at line %d of %s: %w", lineNum, p, err)
		}
		if e.Type == TypeCompaction {
			compactions = append(compactions, len(entries))
		}
		entries = append(entries, e)
		offset = nextOffset
		validBytes = offset
	}
	return entries, compactions, validBytes, torn, nil
}

// remainingIsWhitespace reports whether r contains only ASCII whitespace bytes until EOF.
func remainingIsWhitespace(r *bufio.Reader) (bool, error) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 && len(bytes.TrimSpace(buf[:n])) > 0 {
			return false, nil
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// parseBranchReader streams a branch JSONL file line-by-line without buffering the full file in RAM.
func parseBranchReader(p string, r io.Reader, allowTrailingTear bool) ([]Entry, []int, int64, bool, bool, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var entries []Entry
	var compactions []int
	var offset int64
	var validBytes int64
	var lastValidByte byte
	lineNum := 0
	torn := false

	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			nextOffset := offset + int64(len(line))
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				offset = nextOffset
				validBytes = offset
				lastValidByte = line[len(line)-1]
			} else {
				lineNum++
				var e Entry
				if uerr := json.Unmarshal(trimmed, &e); uerr != nil {
					if allowTrailingTear {
						wsOnly := err == io.EOF
						if !wsOnly {
							var rerr error
							wsOnly, rerr = remainingIsWhitespace(br)
							if rerr != nil {
								return nil, nil, 0, false, false, rerr
							}
						}
						if wsOnly {
							torn = true
							break
						}
					}
					return nil, nil, 0, false, false, fmt.Errorf("corrupted JSON at line %d of %s: %w", lineNum, p, uerr)
				}
				if e.Type == TypeCompaction {
					compactions = append(compactions, len(entries))
				}
				entries = append(entries, e)
				offset = nextOffset
				validBytes = offset
				lastValidByte = line[len(line)-1]
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, 0, false, false, err
		}
	}
	needsNewline := validBytes > 0 && lastValidByte != '\n'
	return entries, compactions, validBytes, torn, needsNewline, nil
}

func (l *Log) repairBranchTailLocked(branch, p string, validBytes int64, torn, needsNewline bool) error {
	if !l.repairOnOpen || (!torn && !needsNewline) {
		return nil
	}
	if l.activeFile != nil && l.activeFileBranch == branch {
		_ = l.activeFile.Close()
		l.activeFile = nil
		l.activeFileBranch = ""
	}
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if torn {
		if err := f.Truncate(validBytes); err != nil {
			_ = f.Close()
			return err
		}
	}
	if needsNewline {
		if _, err := f.Seek(validBytes, io.SeekStart); err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.Write([]byte{'\n'}); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := syncData(f); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (l *Log) loadBranchLocked(branch string) error {
	if l.branchLoaded[branch] {
		return l.loadBranchPrefixLocked(branch)
	}
	p := l.branchPath(branch)
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		l.branches[branch] = nil
		l.branchLoaded[branch] = true
		return nil
	}
	if err != nil {
		return err
	}
	entries, compactions, validBytes, torn, needsNewline, err := parseBranchReader(p, f, true)
	_ = f.Close()
	if err != nil {
		return err
	}
	if err := l.repairBranchTailLocked(branch, p, validBytes, torn, needsNewline); err != nil {
		return err
	}
	for i, e := range entries {
		l.byID[e.ID] = entryLoc{branch: branch, idx: i}
	}
	l.branchCompactions[branch] = compactions
	l.branches[branch] = entries
	l.branchLoaded[branch] = true
	return nil
}

func (l *Log) tryLoadBranchCompactedTailLocked(branch string) (bool, error) {
	p := l.branchPath(branch)
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() <= 64*1024 {
		return false, nil
	}
	const chunkSize = 64 * 1024
	const maxScanBytes = 4 * 1024 * 1024
	size := st.Size()
	end := size
	var carry []byte
	var needID string
	var foundCompaction, foundCut, seenNonEmpty bool
	var cutOff int64
	for end > 0 && size-end < maxScanBytes {
		start := end - chunkSize
		if start < 0 {
			start = 0
		}
		work := make([]byte, int(end-start)+len(carry))
		if _, err := io.ReadFull(io.NewSectionReader(f, start, end-start), work[:int(end-start)]); err != nil {
			return false, nil
		}
		copy(work[int(end-start):], carry)
		pos := len(work)
		for pos > 0 {
			nl := bytes.LastIndexByte(work[:pos], '\n')
			var line []byte
			var lineOffset int64
			if nl >= 0 {
				line = work[nl+1 : pos]
				lineOffset = start + int64(nl+1)
				pos = nl
			} else if start == 0 {
				line = work[:pos]
				lineOffset = 0
				pos = 0
			} else {
				carry = append(carry[:0], work[:pos]...)
				break
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) == 0 {
				continue
			}
			var e Entry
			if err := json.Unmarshal(trimmed, &e); err != nil {
				if !seenNonEmpty {
					seenNonEmpty = true
					continue // tear-safe: ignore incomplete trailing line
				}
				return false, nil
			}
			seenNonEmpty = true
			if !foundCompaction {
				if e.Type == TypeCompaction {
					if e.FirstKeptID != "" {
						foundCompaction = true
						needID = e.FirstKeptID
					} else if strings.TrimSpace(e.Summary) != "" {
						cutOff = lineOffset
						foundCut = true
						break
					}
				}
			} else if e.ID == needID {
				cutOff = lineOffset
				foundCut = true
				break
			}
			if nl < 0 && start == 0 {
				carry = nil
			}
		}
		if foundCut {
			break
		}
		if pos == 0 && start > 0 {
			carry = nil
		}
		end = start
	}
	if !foundCut {
		return false, nil
	}
	tail := make([]byte, size-cutOff)
	if _, err := io.ReadFull(io.NewSectionReader(f, cutOff, size-cutOff), tail); err != nil {
		return false, nil
	}
	entries, compactions, validBytes, torn, err := parseBranchLines(p, tail, true)
	if err != nil || len(entries) == 0 {
		return false, nil
	}
	needsNewline := validBytes > 0 && tail[validBytes-1] != '\n'
	if err := l.repairBranchTailLocked(branch, p, cutOff+int64(validBytes), torn, needsNewline); err != nil {
		return false, err
	}
	for i, e := range entries {
		l.byID[e.ID] = entryLoc{branch: branch, idx: i}
	}
	l.branchCompactions[branch] = compactions
	l.branches[branch] = entries
	l.branchLoaded[branch] = true
	if cutOff > 0 {
		l.branchPrefixOffset[branch] = cutOff
	}
	return true, nil
}

func (l *Log) loadBranchPrefixLocked(branch string) error {
	off := l.branchPrefixOffset[branch]
	if off <= 0 {
		return nil
	}
	p := l.branchPath(branch)
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	prefix, prefixComps, _, _, _, err := parseBranchReader(p, io.LimitReader(f, off), false)
	if err != nil {
		return err
	}
	shift := len(prefix)
	if shift > 0 {
		existing := l.branches[branch]
		for _, e := range existing {
			if loc, ok := l.byID[e.ID]; ok && loc.branch == branch {
				loc.idx += shift
				l.byID[e.ID] = loc
			}
		}
		existingComps := l.branchCompactions[branch]
		for i := range existingComps {
			existingComps[i] += shift
		}
		for i, e := range prefix {
			l.byID[e.ID] = entryLoc{branch: branch, idx: i}
		}
		l.branchCompactions[branch] = append(prefixComps, existingComps...)
		l.branches[branch] = append(prefix, existing...)
	}
	delete(l.branchPrefixOffset, branch)
	return nil
}

func (l *Log) ensureAllBranchesLoadedLocked() {
	for br := range l.header.Branches {
		if !l.branchLoaded[br] || l.branchPrefixOffset[br] > 0 {
			_ = l.loadBranchLocked(br)
		}
	}
}

func (l *Log) Append(entries ...Entry) ([]Entry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	// Build active causal ID set ONLY when validating a compaction entry (keeps normal Append O(1)).
	var activeIDs map[string]bool
	for _, e := range entries {
		if e.Type == TypeCompaction {
			activePath := l.activePathLocked()
			activeIDs = make(map[string]bool, len(activePath)+len(entries))
			for _, ae := range activePath {
				activeIDs[ae.ID] = true
			}
			break
		}
	}

	committed := make([]Entry, 0, len(entries))

	for _, e := range entries {
		if e.ID == "" {
			e.ID = NewID()
		}
		if e.TS == "" {
			e.TS = NowTS()
		}
		if e.Type == TypeObservation && e.Ephemeral == nil {
			e.Ephemeral = BoolPtr(false)
		}
		if e.Type == TypeCompaction {
			if e.FirstKeptID != "" && !activeIDs[e.FirstKeptID] {
				l.ensureAllBranchesLoadedLocked()
				if _, existsElsewhere := l.byID[e.FirstKeptID]; existsElsewhere {
					return nil, fmt.Errorf("compaction first_kept_id %q belongs to a non-active branch", e.FirstKeptID)
				}
			}
		}
		// Externalize large blocks to CAS blobs BEFORE appending records (Invariant 1).
		if len(e.Content) > 0 {
			blocks := make([]Block, len(e.Content))
			copy(blocks, e.Content)
			for i := range blocks {
				if err := l.externalizeBlockLocked(&blocks[i]); err != nil {
					return nil, err
				}
			}
			e.Content = blocks
		}
		if activeIDs != nil {
			activeIDs[e.ID] = true
		}
		committed = append(committed, e)
	}

	// If HEAD points to an interior node or root checkout, mint a new branch BEFORE appending (Invariant 2).
	targetBranch := l.header.HEAD.Branch
	var mintedBranch string
	prevHead := l.header.HEAD
	if l.header.HEAD.RecordID != nil {
		parentRec := *l.header.HEAD.RecordID
		newBranch := l.nextBranchNameLocked()
		var meta BranchMeta
		if parentRec == "" {
			meta = BranchMeta{ParentBranch: nil, ParentRecordID: nil, CreatedAt: NowTS()}
		} else {
			pBranch := l.header.HEAD.Branch
			pRec := parentRec
			meta = BranchMeta{ParentBranch: &pBranch, ParentRecordID: &pRec, CreatedAt: NowTS()}
		}
		if err := l.appendBranchMetaLocked(newBranch, meta); err != nil {
			return nil, fmt.Errorf("register branch %s: %w", newBranch, err)
		}
		l.header.Branches[newBranch] = meta
		l.header.HEAD = HeadPointer{Branch: newBranch, RecordID: nil}
		if err := writeHeadAtomic(l.dir, l.header.HEAD); err != nil {
			l.header.HEAD = prevHead
			return nil, fmt.Errorf("write HEAD for branch %s: %w", newBranch, err)
		}
		l.branches[newBranch] = nil
		l.branchLoaded[newBranch] = true
		targetBranch = newBranch
		mintedBranch = newBranch
	}

	if err := l.appendBranchEntriesLocked(targetBranch, committed); err != nil {
		if mintedBranch != "" {
			delete(l.header.Branches, mintedBranch)
			delete(l.branches, mintedBranch)
			delete(l.branchLoaded, mintedBranch)
			l.header.HEAD = prevHead
			_ = writeHeadAtomic(l.dir, prevHead)
		}
		return nil, err
	}
	for _, e := range committed {
		idx := len(l.branches[targetBranch])
		if e.Type == TypeCompaction {
			l.branchCompactions[targetBranch] = append(l.branchCompactions[targetBranch], idx)
		}
		l.branches[targetBranch] = append(l.branches[targetBranch], e)
		l.byID[e.ID] = entryLoc{branch: targetBranch, idx: idx}
		l.activeLeafID = e.ID
	}
	return committed, nil
}

func (l *Log) appendBranchEntriesLocked(branch string, entries []Entry) error {
	if l.activeFile == nil || l.activeFileBranch != branch {
		if l.activeFile != nil {
			_ = l.activeFile.Close()
			l.activeFile = nil
			l.activeFileBranch = ""
		}
		p := l.branchPath(branch)
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			if os.IsNotExist(err) {
				if mkErr := os.MkdirAll(filepath.Dir(p), 0o755); mkErr != nil {
					return mkErr
				}
				f, err = os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			}
			if err != nil {
				return err
			}
		}
		l.activeFile = f
		l.activeFileBranch = branch
	}

	buf := encodeBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1024*1024 {
			encodeBufPool.Put(buf)
		}
	}()
	if err := encodeEntries(buf, entries); err != nil {
		return err
	}
	if _, err := l.activeFile.Write(buf.Bytes()); err != nil {
		return err
	}
	return syncData(l.activeFile)
}

type branchLogRecord struct {
	Name           string  `json:"name"`
	ParentBranch   *string `json:"parent_branch"`
	ParentRecordID *string `json:"parent_record_id"`
	CreatedAt      string  `json:"created_at"`
}

func headFilePath(dir string) string    { return filepath.Join(dir, "HEAD") }
func branchesLogPath(dir string) string { return filepath.Join(dir, "branches.jsonl") }

func readHeadFileStrict(dir string) (HeadPointer, error) {
	data, err := os.ReadFile(headFilePath(dir))
	if err != nil {
		return HeadPointer{}, err
	}
	var h HeadPointer
	if err := json.Unmarshal(bytes.TrimSpace(data), &h); err != nil || h.Branch == "" {
		return HeadPointer{}, fmt.Errorf("invalid HEAD file")
	}
	return h, nil
}

func seedBranchesAndHead(dir string, mainMeta BranchMeta, head HeadPointer) error {
	rec := branchLogRecord{
		Name:           "main",
		ParentBranch:   mainMeta.ParentBranch,
		ParentRecordID: mainMeta.ParentRecordID,
		CreatedAt:      mainMeta.CreatedAt,
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := writeAtomicFile(branchesLogPath(dir), func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}); err != nil {
		return err
	}
	return writeHeadAtomic(dir, head)
}

func writeHeadAtomic(dir string, h HeadPointer) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomicFile(headFilePath(dir), func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func loadBranchesLog(dir string, dst map[string]BranchMeta, repair bool) error {
	path := branchesLogPath(dir)
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var validEnd int64
	var off int64
	var torn bool
	var needsNewline bool
	for off < int64(len(data)) {
		nl := bytes.IndexByte(data[off:], '\n')
		var line []byte
		var nextOff int64
		if nl < 0 {
			line = data[off:]
			nextOff = int64(len(data))
		} else {
			line = data[off : off+int64(nl)]
			nextOff = off + int64(nl) + 1
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			off = nextOff
			validEnd = nextOff
			needsNewline = nl < 0 && validEnd > 0
			continue
		}
		var rec branchLogRecord
		if err := json.Unmarshal(trimmed, &rec); err != nil || rec.Name == "" {
			if len(bytes.TrimSpace(data[nextOff:])) == 0 {
				// Torn trailing line: discard in memory, and truncate on disk only when repair==true.
				torn = true
				break
			}
			if err != nil {
				return fmt.Errorf("corrupted branch record in %s: %w", path, err)
			}
			return fmt.Errorf("empty branch name in %s", path)
		}
		dst[rec.Name] = BranchMeta{
			ParentBranch:   rec.ParentBranch,
			ParentRecordID: rec.ParentRecordID,
			CreatedAt:      rec.CreatedAt,
		}
		off = nextOff
		validEnd = nextOff
		needsNewline = nl < 0
	}
	if repair && (torn || needsNewline) {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		if torn {
			if err := f.Truncate(validEnd); err != nil {
				_ = f.Close()
				return err
			}
		}
		if needsNewline {
			if _, err := f.Seek(validEnd, io.SeekStart); err != nil {
				_ = f.Close()
				return err
			}
			if _, err := f.Write([]byte{'\n'}); err != nil {
				_ = f.Close()
				return err
			}
		}
		if err := syncData(f); err != nil {
			_ = f.Close()
			return err
		}
		return f.Close()
	}
	return nil
}

func (l *Log) appendBranchMetaLocked(name string, meta BranchMeta) error {
	if l.branchesFile == nil {
		f, err := os.OpenFile(branchesLogPath(l.dir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		l.branchesFile = f
	}
	rec := branchLogRecord{
		Name:           name,
		ParentBranch:   meta.ParentBranch,
		ParentRecordID: meta.ParentRecordID,
		CreatedAt:      meta.CreatedAt,
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err = l.branchesFile.Write(data); err != nil {
		return err
	}
	return syncData(l.branchesFile)
}

func maxBranchSeq(branches map[string]BranchMeta) int {
	maxSeq := 0
	for name := range branches {
		if strings.HasPrefix(name, "b") && len(name) > 1 {
			if n, err := strconv.Atoi(name[1:]); err == nil && n > maxSeq {
				maxSeq = n
			}
		}
	}
	return maxSeq
}

type immutableManifest struct {
	Type                     string  `json:"type"`
	Version                  int     `json:"version"`
	ID                       string  `json:"id"`
	TS                       string  `json:"ts"`
	ProfileFingerprint       string  `json:"profile_fingerprint"`
	ParentSession            *string `json:"parent_session,omitempty"`
	ParentProfileFingerprint *string `json:"parent_profile_fingerprint,omitempty"`
	ForkedFrom               *string `json:"forked_from,omitempty"`
	ForkBoundary             *string `json:"fork_boundary,omitempty"`
}

func writeManifestAtomic(path string, hdr SessionHeader) error {
	imm := immutableManifest{
		Type:                     hdr.Type,
		Version:                  hdr.Version,
		ID:                       hdr.ID,
		TS:                       hdr.TS,
		ProfileFingerprint:       hdr.ProfileFingerprint,
		ParentSession:            hdr.ParentSession,
		ParentProfileFingerprint: hdr.ParentProfileFingerprint,
		ForkedFrom:               hdr.ForkedFrom,
		ForkBoundary:             hdr.ForkBoundary,
	}
	data, err := json.Marshal(imm)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomicFile(path, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func encodeEntries(w io.Writer, entries []Entry) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for i := range entries {
		if err := enc.Encode(&entries[i]); err != nil {
			return err
		}
	}
	return nil
}
