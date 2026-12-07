package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/Audarya07/dustpan/internal/hook"
	"github.com/Audarya07/dustpan/internal/refreshlock"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"os/exec"
	"sort"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/Audarya07/dustpan/internal/env"
	"github.com/Audarya07/dustpan/internal/item"
	"github.com/Audarya07/dustpan/internal/receipts"
	"github.com/Audarya07/dustpan/internal/report"
	"github.com/Audarya07/dustpan/internal/scan"
	"github.com/Audarya07/dustpan/internal/stats"
	"github.com/Audarya07/dustpan/internal/transcripts"
)

// The two budgets together keep a first run to about a minute; later runs
// take seconds because reading sessions resumes where it stopped.
const (
	reconstructBudget = 25 * time.Second
	scanBudget        = 35 * time.Second // from the start of the scan
)

// useColor reports whether stdout is a terminal and NO_COLOR is unset.
func useColor(w io.Writer) bool {
	if _, set := os.LookupEnv("NO_COLOR"); set {
		return false
	}
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// lowerPriority renices this process for background work (refresh and the
// detached reconstruct). Tests replace it.
var lowerPriority = func() { _ = unix.Setpriority(unix.PRIO_PROCESS, 0, 10) }

// startDetachedReconstruct continues day-one reconstruction in a new
// session, stdio on /dev/null. It never waits for it.
func startDetachedReconstruct() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(exe, "reconstruct")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

// collect runs the shared report/refresh pipeline: reconstruct (bounded),
// scan, cache and stats. progress, if non-nil, is told what it is doing.
func collect(e env.Env, shown bool, progress func(stage string, done, total int)) (scan.Result, error) {
	started := time.Now()
	if err := e.EnsureStateDir(); err != nil {
		return scan.Result{}, err
	}
	if progress != nil {
		progress("Reading past sessions", 0, 0)
	}
	rctx, cancel := context.WithTimeout(context.Background(), reconstructBudget)
	done, rerr := transcripts.Reconstruct(rctx, e, receipts.Open(e.StateDir))
	cancel()
	if !done {
		startDetachedReconstruct()
	}
	if rerr != nil {
		done = false // a failed reconstruction only makes the report less complete
	}

	sctx, cancel := context.WithTimeout(context.Background(), scanBudget)
	defer cancel()
	c, err := scan.NewContext(sctx, e)
	if err != nil {
		return scan.Result{}, err
	}
	c.Progress = progress
	res, err := scan.Run(sctx, c)
	if err != nil {
		return scan.Result{}, err
	}
	if !done {
		res.StillReading, res.Incomplete = true, true
	}
	if err := report.SaveCache(e.StateDir, res); err != nil {
		return res, fmt.Errorf("save cache: %w", err)
	}
	millis := time.Since(started).Milliseconds()
	err = stats.Update(e.StateDir, func(s *stats.Stats) { recordScan(s, res, e.Now(), millis, shown) })
	if err != nil {
		return res, fmt.Errorf("update stats: %w", err)
	}
	return res, nil
}

func recordScan(s *stats.Stats, res scan.Result, now time.Time, millis int64, shown bool) {
	if s.FirstRun.IsZero() {
		s.FirstRun = now
	}
	if shown {
		recordShown(s, now, millis)
	}
	recordFindings(s, res)
}

// recordShown counts a report the user actually saw. A background refresh
// must never call it: it would corrupt "reports opened after a nudge".
func recordShown(s *stats.Stats, now time.Time, millis int64) {
	// A nudge in the last 24 h that no report has followed yet counts as followed.
	if !s.LastNudge.IsZero() && now.Sub(s.LastNudge) <= 24*time.Hour && s.LastReport.Before(s.LastNudge) {
		s.NudgesFollowed++
	}
	s.ReportsRun++
	s.LastReport = now
	if s.FirstReportMillis == 0 {
		s.FirstReportMillis = millis
	}
}

func recordFindings(s *stats.Stats, res scan.Result) {
	offered := 0
	keys := map[string]bool{}
	for _, k := range s.SecretKeys {
		keys[k] = true
	}
	for _, it := range res.Items {
		if it.Decision.Class == item.Offer {
			offered++
		}
		if len(it.Secrets) > 0 {
			keys[it.ID] = true
		}
	}
	s.ItemsOffered = offered
	s.SecretKeys = s.SecretKeys[:0]
	for k := range keys {
		s.SecretKeys = append(s.SecretKeys, k)
	}
	sort.Strings(s.SecretKeys)
}

func runReport(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	details := fs.Bool("details", false, "list every item with its checks")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *details && *asJSON {
		fmt.Fprintf(stderr, "%s: report: --details and --json are mutually exclusive\n", env.AppName)
		return 2
	}
	e := env.FromOS()
	if err := checkEnv(e); err != nil {
		fmt.Fprintf(stderr, "%s: report: %v\n", env.AppName, err)
		return 2
	}
	prog := newProgress(stderr)
	res, err := collect(e, true, prog.update)
	prog.clear()
	if err != nil && res.GeneratedAt.IsZero() {
		fmt.Fprintf(stderr, "%s: report: %v\n", env.AppName, err)
		return 1
	}
	switch {
	case *asJSON:
		if werr := report.WriteJSON(stdout, res); werr != nil {
			fmt.Fprintf(stderr, "%s: report: %v\n", env.AppName, werr)
			return 1
		}
	case *details:
		report.RenderDetails(stdout, res, useColor(stdout))
	default:
		report.RenderCompact(stdout, res, useColor(stdout))
	}
	if err != nil { // cache/stats trouble: the report itself was printed
		fmt.Fprintf(stderr, "%s: warning: %v\n", env.AppName, err)
	}
	return 0
}

// runRefresh updates the cache and stats without printing a report; the
// SessionEnd hook uses it.
func runRefresh(stderr io.Writer) int {
	lowerPriority() // detached, low priority
	e := env.FromOS()
	if err := checkEnv(e); err != nil {
		fmt.Fprintf(stderr, "%s: refresh: %v\n", env.AppName, err)
		return 2
	}
	release, ok := refreshlock.TryAcquire(e.StateDir)
	if !ok {
		return 0 // another refresh is running
	}
	defer release()
	hook.PruneSnapshots(e.StateDir, 7*24*time.Hour, time.Now())
	if _, err := collect(e, false, nil); err != nil {
		fmt.Fprintf(stderr, "%s: refresh: %v\n", env.AppName, err)
		return 1
	}
	return 0
}
