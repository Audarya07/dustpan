package report_test

import (
	"bytes"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Audarya07/dustpan/internal/item"
	"github.com/Audarya07/dustpan/internal/report"
	"github.com/Audarya07/dustpan/internal/scan"
	"github.com/Audarya07/dustpan/internal/secrets"
)

var update = flag.Bool("update", false, "rewrite golden files")

var fixedTime = time.Date(2026, 11, 19, 10, 30, 0, 0, time.UTC)

const fakeAWS = "AKIAIOSFODNN7EXAMPLE"

func TestMain(m *testing.M) {
	flag.Parse()
	report.HomeDir = "/home/u"
	os.Exit(m.Run())
}

func golden(t *testing.T, name string, render func(io.Writer)) {
	t.Helper()
	var buf bytes.Buffer
	render(&buf)
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if buf.String() != string(want) {
		t.Errorf("%s mismatch\n--- got ---\n%s--- want ---\n%s", name, buf.String(), want)
	}
}

func offer(cat item.Category, path string, size int64) item.Item {
	return item.Item{
		ID: item.MakeID(cat, path), Category: cat, Path: path, Size: size, Newest: fixedTime.Add(-40 * 24 * time.Hour),
		Evidence: item.Evidence{Strong: true, SessionName: "cleanup", Agent: "claude"},
		Decision: item.Decision{Class: item.Offer},
	}
}

// specExample mirrors the §8 example: four dead groups (1.6 GB, 1.0 GB,
// 318 MB, 180 MB), secret findings, two worktrees left alone.
func specExample() scan.Result {
	wt1 := offer(item.Worktree, "/home/u/repo/.claude/worktrees/x", 900_000_000)
	wt1.Secrets = []secrets.Finding{
		{Path: ".env", Line: 1, RuleID: "generic-api-key", Masked: "sk…aaaa"},
		{Path: ".env", Line: 2, RuleID: "generic-api-key", Masked: "sk…bbbb"},
		{Path: ".env", Line: 3, RuleID: "generic-api-key", Masked: "sk…cccc"},
	}
	wt1.DeadReason = "merged"
	wt2 := offer(item.Worktree, "/home/u/repo/.claude/worktrees/y", 700_000_000)
	wt2.DeadReason = "no new commits"
	tr := offer(item.Transcript, "/home/u/.claude/projects/p/a.jsonl", 1_000_000_000)
	tr.DeadReason = "older than 40d"
	items := []item.Item{wt1, wt2, tr}
	for i, d := range []string{"7f3a91c2", "2", "3", "4"} {
		j := offer(item.Job, "/home/u/.claude/jobs/"+d, 79_500_000)
		j.DeadReason = "done"
		if i == 0 {
			j.Secrets = []secrets.Finding{{Path: "tmp/acct_prod.json", Line: 4, RuleID: "aws-access-token", Masked: "AKIA…7Q2X"}}
		}
		items = append(items, j)
	}
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		sc := offer(item.Scratch, "/tmp/"+n, 22_500_000)
		sc.DeadReason = "its session ended"
		items = append(items, sc)
	}
	for _, n := range []string{"live1", "live2"} {
		it := offer(item.Worktree, "/home/u/repo/.claude/worktrees/"+n, 50_000_000)
		it.Branch = "feature-1234"
		it.Decision = item.Decision{Class: item.LeftAlone, Reasons: []string{"session active 4 min ago"}}
		items = append(items, it)
	}
	hidden := offer(item.Worktree, "/home/u/repo/.claude/worktrees/zz", 5)
	hidden.Decision = item.Decision{Class: item.LeftAlone, DetailsOnly: true, Reasons: []string{"only weak evidence an agent made this"}}
	items = append(items, hidden)
	return scan.Result{GeneratedAt: fixedTime, Items: items}
}

func TestHumanSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 999: "999 B", 96_000: "96 KB", 318_000_000: "318 MB", 3_100_000_000: "3.1 GB", 1_600_000_000: "1.6 GB", 9_960_000: "10 MB", 999_600: "1.0 MB"} {
		if got := report.HumanSize(n); got != want {
			t.Errorf("%d: got %q want %q", n, got, want)
		}
	}
}

func TestCompactGolden(t *testing.T) {
	golden(t, "compact.golden", func(w io.Writer) { report.RenderCompact(w, specExample(), false) })
}

func TestEmptyGolden(t *testing.T) {
	golden(t, "empty.golden", func(w io.Writer) { report.RenderCompact(w, scan.Result{GeneratedAt: fixedTime}, false) })
}

func TestCompactColorOnlyWhenAsked(t *testing.T) {
	var plain, col bytes.Buffer
	report.RenderCompact(&plain, specExample(), false)
	report.RenderCompact(&col, specExample(), true)
	if strings.Contains(plain.String(), "\x1b") {
		t.Error("escapes in plain output")
	}
	for _, code := range []string{"\x1b[31m", "\x1b[33m", "\x1b[32m", "\x1b[36m"} {
		if !strings.Contains(col.String(), code) {
			t.Errorf("missing %q", code)
		}
	}
}

func TestIncompleteLine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reading bool
		stage   scan.Stage
		want    []string
	}{
		{"still reading", true, "", []string{"Still reading your past sessions (first run), so this report may be incomplete. Run it again in a minute."}},
		{"reading and out of time", true, scan.StageSecrets, []string{
			"Still reading your past sessions (first run), so this report may be incomplete. Run it again in a minute.",
			"Ran out of time scanning for secrets: 2 items were only partly scanned (marked * in report --details).",
		}},
		{"looking", false, scan.StageLooking, []string{"Ran out of time while looking for leftovers, so some may be missing from this report."}},
		{"checking", false, scan.StageChecking, []string{"Ran out of time: 1 item was left alone without being checked (report --details lists them)."}},
		{"secrets", false, scan.StageSecrets, []string{"Ran out of time scanning for secrets: 2 items were only partly scanned (marked * in report --details)."}},
		{"old cache", false, "", []string{"Ran out of time before checking everything, so this report may be incomplete. Run it again, or see report --details."}},
	} {
		r := specExample()
		r.Incomplete, r.StillReading = true, tc.reading
		r.TimedOut, r.TimedOutWhile = tc.stage != "" || !tc.reading, tc.stage
		r.NotScanned = 2
		r.Items[len(r.Items)-1].Unchecked = true
		for _, render := range []func(io.Writer, scan.Result, bool){report.RenderCompact, report.RenderDetails} {
			var buf bytes.Buffer
			render(&buf, r, false)
			lines := strings.Split(buf.String(), "\n")
			if got := lines[1 : 1+len(tc.want)]; strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
			}
			if l := lines[1+len(tc.want)]; l != "" {
				t.Errorf("%s: extra headline %q", tc.name, l)
			}
		}
	}
}

func TestSecretLinesNameSeveralFindings(t *testing.T) {
	r := specExample()
	r.Items[0].Secrets = []secrets.Finding{
		{Path: "a.js", Line: 1, RuleID: "generic-api-key", Masked: "x"},
		{Path: "a.js", Line: 2, RuleID: "aws-access-token", Masked: "y"},
	}
	var buf bytes.Buffer
	report.RenderCompact(&buf, r, false)
	if !regexp.MustCompile(`a\.js ×2 +secrets `).MatchString(buf.String()) {
		t.Errorf("mixed rules should read 'secrets':\n%s", buf.String())
	}
	if strings.Contains(buf.String(), " values ") {
		t.Errorf("'values' label is gone:\n%s", buf.String())
	}
}

func TestDetails(t *testing.T) {
	r := specExample()
	r.Items[0].SecretsPartial = true
	var buf bytes.Buffer
	report.RenderDetails(&buf, r, false)
	out := buf.String()
	if first := strings.SplitN(out, "\n", 2)[0]; first != "18 items: 15 ready to clean (3.1 GB), 3 left alone, 2 with secrets" {
		t.Errorf("headline %q", first)
	}
	// Sections in order: what needs the person, what clean removes, what it leaves.
	needs := strings.Index(out, "Needs you: rotate these secrets")
	readyAt := strings.Index(out, "Ready to clean (15, 3.1 GB)")
	left := strings.Index(out, "Left alone (3)")
	if needs < 0 || readyAt < needs || left < readyAt {
		t.Fatalf("sections out of order or missing:\n%s", out)
	}
	for _, want := range []string{
		"sk…aaaa    API key  ~/repo/.claude/worktrees/x/.env:1",
		"AKIA…7Q2X  AWS key  ~/.claude/jobs/7f3a91c2/tmp/acct_prod.json:4",
		"merged*", "older than 40d", "only weak evidence an agent made this",
		"session active 4 min ago", "Deleting a transcript means you can't resume that session.",
		"* only partly scanned for secrets, more may exist",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("details missing %q:\n%s", want, out)
		}
	}
	// One line per item: every item's path appears exactly once outside the secrets.
	body := out[readyAt:]
	for _, it := range r.Items {
		if n := strings.Count(body, report.Tilde(it.Path)+"\n"); n != 1 {
			t.Errorf("%s listed %d times", it.Path, n)
		}
	}
	// Reasons an item counts as finished never show on items left alone.
	r.Items[len(r.Items)-2].DeadReason = "no new commits"
	buf.Reset()
	report.RenderDetails(&buf, r, false)
	if strings.Contains(buf.String()[strings.Index(buf.String(), "Left alone (3)"):], "no new commits") {
		t.Error("left-alone item shows a reason it is finished")
	}
}

// The compact view lists the largest few items per category, with size,
// reason and path, and counts the rest.
func TestCompactListsLargestFewPerCategory(t *testing.T) {
	var items []item.Item
	for i, n := range []string{"a", "b", "c", "d", "e"} {
		it := offer(item.Scratch, "/tmp/"+n, int64(1000*(i+1)))
		it.DeadReason = "its session ended"
		items = append(items, it)
	}
	var buf bytes.Buffer
	report.RenderCompact(&buf, scan.Result{GeneratedAt: fixedTime, Items: items}, false)
	out := buf.String()
	for _, want := range []string{"Scratch files in /tmp (5)", "5.0 KB  its session ended  /tmp/e\n", "4.0 KB  its session ended  /tmp/d\n", "3.0 KB  its session ended  /tmp/c\n", "… and 2 more"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "/tmp/a") || strings.Contains(out, "/tmp/b") {
		t.Errorf("only the largest 3 should be listed:\n%s", out)
	}
}

func TestJSONHasNoRawSecret(t *testing.T) {
	r := scan.Result{GeneratedAt: fixedTime, Items: []item.Item{offer(item.Job, "/home/u/.claude/jobs/1", 10)}}
	r.Items[0].Secrets = []secrets.Finding{{Path: "a.json", Line: 1, RuleID: "aws-access-token", Masked: secrets.Mask(fakeAWS)}}
	var buf bytes.Buffer
	if err := report.WriteJSON(&buf, r); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), fakeAWS) || !strings.Contains(buf.String(), "aws-access-token") {
		t.Errorf("json: %s", buf.String())
	}
	var comp, det bytes.Buffer
	report.RenderCompact(&comp, r, false)
	report.RenderDetails(&det, r, false)
	if strings.Contains(comp.String()+det.String(), fakeAWS) {
		t.Error("raw secret rendered")
	}
}

func TestCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	r := specExample()
	if err := report.SaveCache(dir, r); err != nil {
		t.Fatal(err)
	}
	got, err := report.LoadCache(dir)
	if err != nil || len(got.Items) != len(r.Items) || !got.GeneratedAt.Equal(r.GeneratedAt) {
		t.Fatalf("%v %+v", err, got)
	}
	fi, _ := os.Stat(filepath.Join(dir, "last-report.json"))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestCompactNoOffers(t *testing.T) {
	left := offer(item.Worktree, "/home/u/repo/.claude/worktrees/live", 5)
	left.Decision = item.Decision{Class: item.LeftAlone, Reasons: []string{"session active 4 min ago"}}
	left.Secrets = []secrets.Finding{{Path: ".env", Line: 1, RuleID: "github-pat", Masked: "ghp…1234"}}
	var buf bytes.Buffer
	report.RenderCompact(&buf, scan.Result{GeneratedAt: fixedTime, Items: []item.Item{left}}, false)
	out := buf.String()
	if !strings.HasPrefix(out, "Nothing to clean up right now.  1 contains secrets.\n") {
		t.Errorf("headline: %q", out)
	}
	for _, want := range []string{"ghp…1234  GitHub token", "Left alone: 1 item that may still be in use or hold unsaved work (report --details says why)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "Ready to clean") || strings.Contains(out, "session active") {
		t.Errorf("no ready section without offers, and no per-item left-alone lines:\n%s", out)
	}
}

// A secret found in a single-file item has an empty Path: every view must
// print the item's own path instead.
func TestSingleFileSecretShowsItemPath(t *testing.T) {
	it := offer(item.Scratch, "/tmp/notes.txt", 10)
	it.Secrets = []secrets.Finding{{Path: "", Line: 3, RuleID: "aws-access-token", Masked: "AKIA…7Q2X"}}
	r := scan.Result{GeneratedAt: fixedTime, Items: []item.Item{it}}
	var comp, det bytes.Buffer
	report.RenderCompact(&comp, r, false)
	report.RenderDetails(&det, r, false)
	if !strings.Contains(comp.String(), "AKIA…7Q2X  AWS key  /tmp/notes.txt\n") {
		t.Errorf("compact:\n%s", comp.String())
	}
	if !strings.Contains(det.String(), "AWS key  /tmp/notes.txt:3") {
		t.Errorf("details:\n%s", det.String())
	}
}

// Details-only items never reach the compact view, secrets included.
func TestCompactSkipsDetailsOnlySecrets(t *testing.T) {
	weak := offer(item.Scratch, "/tmp/maybe.json", 10)
	weak.Evidence = item.Evidence{Source: "snapshot", Weak: []string{"s1"}}
	weak.Decision = item.Decision{Class: item.LeftAlone, DetailsOnly: true, Reasons: []string{"only weak evidence an agent made this"}}
	weak.Secrets = []secrets.Finding{{Line: 1, RuleID: "aws-access-token", Masked: "AKIA…7Q2X"}}
	var buf bytes.Buffer
	report.RenderCompact(&buf, scan.Result{GeneratedAt: fixedTime, Items: []item.Item{weak}}, false)
	if !strings.HasPrefix(buf.String(), "Nothing left behind.") {
		t.Fatalf("compact:\n%s", buf.String())
	}
}

func TestHeadlineSecretGrammar(t *testing.T) {
	one := item.Item{ID: "a", Category: item.Job, Path: "/x/a", Size: 10, Decision: item.Decision{Class: item.Offer},
		Secrets: []secrets.Finding{{Path: "k", Line: 1, RuleID: "aws-access-token", Masked: "AKIA…QQQQ"}}}
	two := one
	two.ID, two.Path = "b", "/x/b"
	for _, c := range []struct {
		items []item.Item
		want  string
	}{{[]item.Item{one}, "1 contains secrets."}, {[]item.Item{one, two}, "2 contain secrets."}} {
		var buf bytes.Buffer
		report.RenderCompact(&buf, scan.Result{GeneratedAt: fixedTime, Items: c.items}, false)
		if first := strings.SplitN(buf.String(), "\n", 2)[0]; !strings.HasSuffix(first, c.want) {
			t.Errorf("headline %q, want suffix %q", first, c.want)
		}
	}
	if got := report.SecretLabel(""); got != "secret" {
		t.Errorf("SecretLabel(\"\") = %q", got)
	}
}
