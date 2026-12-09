// Package scan runs the collectors, applies the safety engine and fills in
// sizes and secrets.
package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Audarya07/dustpan/internal/config"
	"github.com/Audarya07/dustpan/internal/env"
	"github.com/Audarya07/dustpan/internal/gitwt"
	"github.com/Audarya07/dustpan/internal/item"
	"github.com/Audarya07/dustpan/internal/proc"
	"github.com/Audarya07/dustpan/internal/receipts"
	"github.com/Audarya07/dustpan/internal/safety"
	"github.com/Audarya07/dustpan/internal/secrets"
	"github.com/Audarya07/dustpan/internal/trash"
)

// Context is everything a scan needs. Proc and ProcErr come from the caller;
// collectors never take a process snapshot themselves.
type Context struct {
	Env     env.Env
	Config  config.Config
	Index   *receipts.Index
	Proc    *proc.Snapshot
	ProcErr error
	Trash   trash.Trash
	Secrets *secrets.Scanner
	// Progress, if set, is told what the scan is doing: a stage name and,
	// for stages that go item by item, done of total (both 0 otherwise).
	Progress func(stage string, done, total int)
}

func (c Context) progress(stage string, done, total int) {
	if c.Progress != nil {
		c.Progress(stage, done, total)
	}
}

// Result is the outcome of one scan. Hidden items are dropped.
type Result struct {
	GeneratedAt time.Time
	Items       []item.Item
	// Incomplete is true when either reason below applies.
	Incomplete bool
	// StillReading: reading past session transcripts didn't finish (first run).
	StillReading bool `json:",omitempty"`
	// TimedOut: the scan ran out of time before checking everything.
	TimedOut bool `json:",omitempty"`
	// TimedOutWhile is the stage the scan was in when time ran out.
	TimedOutWhile Stage `json:",omitempty"`
	// NotScanned counts items whose secret scan was cut short by time.
	NotScanned int `json:",omitempty"`
}

// Stage is a part of a scan that can run out of time.
type Stage string

const (
	StageLooking  Stage = "looking"  // some leftovers may not have been found
	StageChecking Stage = "checking" // some items were left alone unchecked
	StageSecrets  Stage = "secrets"  // some items were only partly scanned
)

// timeUp records that the scan ran out of time in stage s; the first stage wins.
func (r *Result) timeUp(s Stage) {
	r.TimedOut = true
	if r.TimedOutWhile == "" {
		r.TimedOutWhile = s
	}
}

// candidate is an item proposed by a collector, with the git state the safety
// engine needs (worktrees only).
type candidate struct {
	it     item.Item
	git    *gitwt.State
	gitErr error
	keep   string // when set, the item is left alone for this reason
	isLink bool   // the item path is a symlink: never resolved to its target
}

// runState is shared by the collectors and the evaluation of one run.
type runState struct {
	mainCheckouts []string // canonical main checkout of every repo discovered
	seenMain      map[string]bool
	worktrees     []string // canonical path of every linked worktree listed
}

// addWorktree records a linked worktree: never touched by other categories.
func (s *runState) addWorktree(path string) {
	for _, w := range s.worktrees {
		if w == path {
			return
		}
	}
	s.worktrees = append(s.worktrees, path)
}

// checkoutsFor returns the checkouts that are never-touch for items of cat:
// main checkouts for worktrees, and every discovered worktree as well for
// anything else.
func (s *runState) checkoutsFor(cat item.Category) []string {
	if cat == item.Worktree {
		return s.mainCheckouts
	}
	out := append([]string(nil), s.mainCheckouts...)
	return append(out, s.worktrees...)
}

func (s *runState) addMain(path string) {
	if s.seenMain == nil {
		s.seenMain = map[string]bool{}
	}
	if !s.seenMain[path] {
		s.seenMain[path] = true
		s.mainCheckouts = append(s.mainCheckouts, path)
	}
}

// collector proposes candidates. Scratch runs after worktrees so it knows the
// main checkouts.
type collector func(ctx context.Context, c Context, st *runState) []candidate

var collectors = []collector{
	collectWorktreeCandidates, collectJobCandidates, collectScratchCandidates, collectTranscriptCandidates,
}

// Run collects, evaluates and enriches every item. It works in three passes
// so that a slow secret scan can never push items out of the report:
// collect every candidate, run the safety rules on each, then scan for
// secrets while time remains (cleanable items first). If ctx runs out,
// unevaluated candidates are still listed, left alone, and items not scanned
// are marked SecretsPartial; TimedOut and Incomplete are set.
func Run(ctx context.Context, c Context) (Result, error) {
	res := Result{GeneratedAt: c.Env.Now()}
	st := &runState{}
	var cands []candidate
	c.progress("Looking for leftovers", 0, 0)
	for _, col := range collectors {
		if ctx.Err() != nil {
			res.timeUp(StageLooking)
			break
		}
		cands = append(cands, col(ctx, c, st)...)
	}
	alive := SessionAliveFunc(c)
	type pending struct {
		it   item.Item
		head string
	}
	var ps []pending
	for i, cand := range cands {
		c.progress("Checking items", i+1, len(cands))
		var it item.Item
		if ctx.Err() != nil {
			it = unchecked(c, st, cand)
			res.timeUp(StageChecking)
		} else {
			it = evaluate(c, st, alive, cand)
		}
		if it.Decision.Class == item.Hidden {
			continue
		}
		head := ""
		if cand.git != nil {
			head = cand.git.HeadSHA
		}
		ps = append(ps, pending{it, head})
	}

	var order []int
	for _, rank := range []func(item.Decision) bool{
		func(d item.Decision) bool { return d.Class == item.Offer && !d.DetailsOnly },
		func(d item.Decision) bool { return !(d.Class == item.Offer && !d.DetailsOnly) && !d.DetailsOnly },
		func(d item.Decision) bool { return d.DetailsOnly },
	} {
		for i := range ps {
			if rank(ps[i].it.Decision) {
				order = append(order, i)
			}
		}
	}
	for n, i := range order {
		it := &ps[i].it
		if it.Unregister || c.Secrets == nil || it.Unchecked {
			continue
		}
		c.progress("Checking for secrets", n+1, len(order))
		if ctx.Err() != nil {
			it.SecretsPartial = true
			res.timeUp(StageSecrets)
			res.NotScanned++
			continue
		}
		if !scanSecrets(ctx, c, it) && ctx.Err() != nil {
			res.timeUp(StageSecrets)
			res.NotScanned++
		}
	}
	for _, p := range ps {
		p.it.Fingerprint = item.Fingerprint(p.it.Size, p.it.Newest, p.head)
		res.Items = append(res.Items, p.it)
	}
	if res.TimedOut {
		res.Incomplete = true
	}
	sort.SliceStable(res.Items, func(i, j int) bool {
		a, b := res.Items[i], res.Items[j]
		if a.Category != b.Category {
			return a.Category < b.Category
		}
		return a.Path < b.Path
	})
	return res, nil
}

// scanSecrets fills in it.Secrets. It returns false when the scan failed
// (it.SecretsPartial is then set).
func scanSecrets(ctx context.Context, c Context, it *item.Item) bool {
	var skip func(string, fs.DirEntry) bool
	if it.Category == item.Worktree {
		skip = worktreeSkip(ctx, it.Path)
	}
	found, partial, err := c.Secrets.Scan(ctx, it.Path, skip)
	it.Secrets, it.SecretsPartial = found, partial
	if err != nil {
		it.SecretsPartial = true
		return false
	}
	return true
}

// finish fully checks one candidate: safety rules, secrets and fingerprint.
func finish(ctx context.Context, c Context, st *runState, alive func(string) (bool, time.Time), cand candidate) item.Item {
	it := evaluate(c, st, alive, cand)
	if it.Decision.Class != item.Hidden && !it.Unregister && c.Secrets != nil {
		scanSecrets(ctx, c, &it)
	}
	head := ""
	if cand.git != nil {
		head = cand.git.HeadSHA
	}
	it.Fingerprint = item.Fingerprint(it.Size, it.Newest, head)
	return it
}

// canonItem canonicalizes a candidate's paths and sets its ID.
func canonItem(c Context, cand candidate) item.Item {
	it := cand.it
	if it.Category == item.Worktree && !cand.isLink {
		it.Path = c.Env.Canon(it.Path)
	} else {
		// Never dereference the item itself: a symlink is measured and moved
		// as the link, not its target.
		it.Path = c.Env.CanonParent(it.Path)
	}
	if it.Repo != "" {
		it.Repo = c.Env.Canon(it.Repo)
	}
	it.ID = item.MakeID(it.Category, it.Path)
	return it
}

// unchecked lists a candidate the scan ran out of time for: no disk, git or
// process checks, so it is never offered.
func unchecked(c Context, st *runState, cand candidate) item.Item {
	it := canonItem(c, cand)
	it.Unchecked = true
	it.Decision = safety.Unchecked(it, c.Env, st.checkoutsFor(it.Category), c.Config.ExtraNeverTouch,
		"not checked: the scan ran out of time")
	return it
}

// evaluate measures a candidate and runs the safety rules on it.
func evaluate(c Context, st *runState, alive func(string) (bool, time.Time), cand candidate) item.Item {
	it := canonItem(c, cand)
	if !it.Unregister {
		it.Size, it.Newest = Measure(it.Path)
	}
	in := safety.Inputs{
		Item: it, Env: c.Env, Proc: c.Proc, ProcErr: c.ProcErr,
		Git: cand.git, GitErr: cand.gitErr,
		SessionAlive:    alive,
		TrashAvailable:  c.Trash.Available,
		MainCheckouts:   st.checkoutsFor(it.Category),
		ExtraNeverTouch: c.Config.ExtraNeverTouch,
	}
	if it.Category != item.Worktree {
		in.GitCheckout = gitCheckoutFunc(c, it.Category)
	}
	it.Decision = safety.Evaluate(in)
	if cand.keep != "" && it.Decision.Class != item.Hidden {
		it.Decision = item.Decision{Class: item.LeftAlone, Reasons: []string{cand.keep}}
	}
	return it
}

// worktreeSkip skips git-tracked files (and .git) so only untracked and
// ignored files are scanned. If the tracked set can't be read, nothing but
// .git is skipped: scanning more is the safe direction.
func worktreeSkip(ctx context.Context, path string) func(string, fs.DirEntry) bool {
	tracked, err := gitwt.TrackedFiles(ctx, path)
	if err != nil {
		tracked = nil
	}
	return func(rel string, d fs.DirEntry) bool {
		if rel == ".git" {
			return true
		}
		return !d.IsDir() && tracked[filepath.ToSlash(rel)]
	}
}

// Measure returns the total size of regular files under path and the newest
// modification time of anything in it, never following symlinks.
func Measure(path string) (size int64, newest time.Time) {
	walkFailed := false
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if !(p == path && os.IsNotExist(err)) {
				walkFailed = true
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			walkFailed = true
			return nil
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		if info.Mode().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	if walkFailed {
		// Partial data: report "unknown" so the 24 h rule keeps the item.
		newest = time.Time{}
	}
	return size, newest
}

// CanonReceipts returns a copy of rs with Path (parent resolved, the final
// component left as written) and Cwd canonicalized, so
// receipts written with symlinked paths (e.g. /tmp on macOS) still match
// the canonical paths git and lsof report.
func CanonReceipts(e env.Env, rs []receipts.Receipt) []receipts.Receipt {
	out := make([]receipts.Receipt, len(rs))
	for i, r := range rs {
		if r.Path != "" {
			r.Path = e.CanonParent(r.Path)
		}
		if r.Cwd != "" {
			r.Cwd = e.Canon(r.Cwd)
		}
		out[i] = r
	}
	return out
}

// Recheck re-collects the single item at it.Path and returns it freshly
// evaluated. It wraps os.ErrNotExist when the item is gone.
func Recheck(ctx context.Context, c Context, it item.Item) (item.Item, error) {
	st := &runState{}
	var (
		cand candidate
		err  error
	)
	switch it.Category {
	case item.Worktree:
		cand, err = recheckWorktree(ctx, c, st, it)
	case item.Job, item.Scratch, item.Transcript:
		cand, err = recheckByCollecting(ctx, c, st, it)
	default:
		return item.Item{}, fmt.Errorf("recheck %s: unsupported category %q", it.Path, it.Category)
	}
	if err != nil {
		return item.Item{}, err
	}
	fresh := finish(ctx, c, st, SessionAliveFunc(c), cand)
	return fresh, nil
}

// recheckByCollecting re-runs the item's category collector and picks out the
// one path. Not being proposed any more (deleted, resumed, changed) counts as
// gone.
func recheckByCollecting(ctx context.Context, c Context, st *runState, it item.Item) (candidate, error) {
	var col collector
	switch it.Category {
	case item.Job:
		col = collectJobCandidates
	case item.Scratch:
		col = collectScratchCandidates
	default:
		col = collectTranscriptCandidates
	}
	discoverCheckouts(ctx, c, st) // the never-touch checkouts, as in Run
	// CanonParent, not Canon: a link item is identified by the link itself.
	path := c.Env.CanonParent(it.Path)
	for _, cand := range col(ctx, c, st) {
		if c.Env.CanonParent(cand.it.Path) == path {
			return cand, nil
		}
	}
	return candidate{}, fmt.Errorf("%s %s: %w", it.Category, it.Path, os.ErrNotExist)
}

// SessionAliveFunc returns a function reporting whether a session still looks
// active, and when it was last seen. A session is alive if its process is
// running, a Claude job for it is "working" and recently updated, or its
// transcript changed in the last 24 hours.
func SessionAliveFunc(c Context) func(string) (bool, time.Time) {
	var (
		jobs   map[string]time.Time
		loaded bool
	)
	return func(id string) (bool, time.Time) {
		now := c.Env.Now()
		var alive bool
		var last time.Time
		mark := func(t time.Time) {
			alive = true
			if t.After(last) {
				last = t
			}
		}
		var s receipts.Session
		if c.Index != nil {
			s = c.Index.Sessions()[id]
		}
		if s.PID != 0 && c.Proc != nil && c.Proc.Alive(s.PID, s.PIDStart) {
			mark(now)
		}
		if !loaded {
			jobs, loaded = workingJobs(c), true
		}
		if t, ok := jobs[id]; ok {
			mark(t)
		}
		if t, ok := transcriptTime(c, s, id); ok && now.Sub(t) < safety.RecentWindow {
			mark(t)
		}
		return alive, last
	}
}

// workingJobs maps session id to updatedAt for Claude jobs whose state is
// "working" and that were updated within the stale-job window.
func workingJobs(c Context) map[string]time.Time {
	days := c.Config.StaleJobDays
	if days <= 0 {
		days = 14
	}
	window := time.Duration(days) * 24 * time.Hour
	out := map[string]time.Time{}
	files, _ := filepath.Glob(filepath.Join(c.Env.Claude(), "jobs", "*", "state.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var js struct {
			SessionID string          `json:"sessionId"`
			State     string          `json:"state"`
			UpdatedAt json.RawMessage `json:"updatedAt"`
		}
		if json.Unmarshal(data, &js) != nil || js.SessionID == "" || js.State != "working" {
			continue
		}
		t, ok := parseTime(js.UpdatedAt)
		if !ok || c.Env.Now().Sub(t) >= window {
			continue
		}
		if t.After(out[js.SessionID]) {
			out[js.SessionID] = t
		}
	}
	return out
}

// parseTime accepts an RFC 3339 string or a Unix timestamp (seconds or ms).
func parseTime(raw json.RawMessage) (time.Time, bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		t, err := time.Parse(time.RFC3339, s)
		return t, err == nil
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil && n > 0 {
		if n > 1e11 {
			return time.UnixMilli(int64(n)), true
		}
		return time.Unix(int64(n), 0), true
	}
	return time.Time{}, false
}

// transcriptTime returns the transcript's modification time, looking at the
// recorded path first and then <claude dir>/projects/*/<id>.jsonl.
func transcriptTime(c Context, s receipts.Session, id string) (time.Time, bool) {
	paths := []string{}
	if s.TranscriptPath != "" {
		paths = append(paths, s.TranscriptPath)
	}
	if id != "" && !strings.ContainsAny(id, "/*?[\\") {
		m, _ := filepath.Glob(filepath.Join(c.Env.Claude(), "projects", "*", id+".jsonl"))
		paths = append(paths, m...)
	}
	var newest time.Time
	for _, p := range paths {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest, !newest.IsZero()
}
