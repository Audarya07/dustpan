// Package report renders scan results for people (compact and details) and
// scripts (JSON), and caches the last result for the hooks.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Audarya07/dustpan/internal/item"
	"github.com/Audarya07/dustpan/internal/scan"
	"github.com/Audarya07/dustpan/internal/secrets"
)

// HomeDir is abbreviated to "~" in printed paths. Tests override it.
var HomeDir = func() string { h, _ := os.UserHomeDir(); return h }()

const (
	headlineStillReading = "Still reading your past sessions (first run), so this report may be incomplete. Run it again in a minute."
	headlineTimedOut     = "Ran out of time before checking everything, so this report may be incomplete. Run it again, or see report --details."
	headlineLooking      = "Ran out of time while looking for leftovers, so some may be missing from this report."
	headlineChecking     = "Ran out of time: %s left alone without being checked (report --details lists them)."
	headlineSecrets      = "Ran out of time scanning for secrets: %s only partly scanned (marked * in report --details)."
	rotateNote           = "Deleting the file doesn't undo a leak. Rotate the key."
	maxSecretLines       = 10
)

// HumanSize formats decimal units like Finder: 0 B, 96 KB, 318 MB, 3.1 GB.
func HumanSize(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	for _, u := range []string{"KB", "MB", "GB", "TB"} {
		v /= 1000
		if v < 999.5 || u == "TB" {
			if v < 9.95 {
				return fmt.Sprintf("%.1f %s", v, u)
			}
			return fmt.Sprintf("%.0f %s", v, u)
		}
	}
	return ""
}

type painter bool

func (p painter) wrap(code, s string) string {
	if !p {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}
func (p painter) red(s string) string    { return p.wrap("31", s) }
func (p painter) yellow(s string) string { return p.wrap("33", s) }
func (p painter) green(s string) string  { return p.wrap("32", s) }
func (p painter) cyan(s string) string   { return p.wrap("36", s) }
func (p painter) dim(s string) string    { return p.wrap("2", s) }

// Tilde shortens a path under the home folder to "~/...".
func Tilde(path string) string {
	if HomeDir != "" && (path == HomeDir || strings.HasPrefix(path, HomeDir+"/")) {
		return "~" + strings.TrimPrefix(path, HomeDir)
	}
	return path
}

// SecretLabel maps a gitleaks rule ID to a short human label.
func SecretLabel(rule string) string {
	switch {
	case rule == "":
		return "secret"
	case rule == "aws-access-token":
		return "AWS key"
	case rule == "generic-api-key":
		return "API key"
	case rule == "private-key":
		return "private key"
	case strings.HasPrefix(rule, "github-"):
		return "GitHub token"
	case strings.HasPrefix(rule, "slack-"):
		return "Slack token"
	case strings.HasPrefix(rule, "gcp-"):
		return "GCP key"
	case rule == "jwt":
		return "JWT"
	}
	return rule
}

// labelMany names several findings in one file: the shared label made
// plural ("API keys"), or "secrets" when they differ.
func labelMany(fs []secrets.Finding) string {
	label := SecretLabel(fs[0].RuleID)
	for _, f := range fs[1:] {
		if SecretLabel(f.RuleID) != label {
			return "secrets"
		}
	}
	switch {
	case label == "JWT":
		return "JWTs"
	case strings.HasSuffix(label, "key"), strings.HasSuffix(label, "token"), label == "secret":
		return label + "s"
	}
	return label
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func pad(s string, w int) string {
	if n := len([]rune(s)); n < w {
		return s + strings.Repeat(" ", w-n)
	}
	return s
}

func padLeft(s string, w int) string {
	if n := len([]rune(s)); n < w {
		return strings.Repeat(" ", w-n) + s
	}
	return s
}

// writeIncomplete says why a report may be missing things, if it may: one
// line per reason, naming what exactly was cut short.
func writeIncomplete(w io.Writer, r scan.Result) {
	if r.StillReading {
		fmt.Fprintln(w, headlineStillReading)
	}
	if !r.TimedOut && (r.StillReading || !r.Incomplete) {
		return
	}
	switch r.TimedOutWhile {
	case scan.StageLooking:
		fmt.Fprintln(w, headlineLooking)
	case scan.StageChecking:
		n := 0
		for _, it := range r.Items {
			if it.Unchecked {
				n++
			}
		}
		fmt.Fprintf(w, headlineChecking+"\n", plural(n, "item was", "items were"))
	case scan.StageSecrets:
		fmt.Fprintf(w, headlineSecrets+"\n", plural(r.NotScanned, "item was", "items were"))
	default: // a result cached by an older version
		fmt.Fprintln(w, headlineTimedOut)
	}
}

// secretLine is one rendered line of the secrets section.
type secretLine struct{ a, b, c string }

func secretLines(items []item.Item) []secretLine {
	var out []secretLine
	for _, it := range items {
		byFile := map[string][]secrets.Finding{}
		var files []string
		for _, f := range it.Secrets {
			if _, ok := byFile[f.Path]; !ok {
				files = append(files, f.Path)
			}
			byFile[f.Path] = append(byFile[f.Path], f)
		}
		sort.Strings(files)
		for _, file := range files {
			fs := byFile[file]
			full := Tilde(filepath.Join(it.Path, file))
			if len(fs) == 1 {
				out = append(out, secretLine{fs[0].Masked, SecretLabel(fs[0].RuleID), full})
			} else {
				out = append(out, secretLine{fmt.Sprintf("%s ×%d", filepath.Base(file), len(fs)), labelMany(fs), full})
			}
		}
	}
	return out
}

func hasSecrets(it item.Item) bool { return len(it.Secrets) > 0 }

// SecretPath is where a finding sits as printed in item-scoped lines: the
// path relative to the item, or the item's own path when the item is the
// scanned file itself (Finding.Path is empty then).
func SecretPath(it item.Item, f secrets.Finding) string {
	if f.Path == "" {
		return Tilde(it.Path)
	}
	return f.Path
}

var categoryLabels = map[item.Category]string{
	item.Worktree:   "Abandoned worktrees",
	item.Transcript: "Old transcripts & logs",
	item.Job:        "Finished / stale agent jobs",
	item.Scratch:    "Scratch files in /tmp",
}

const (
	maxPerCategory = 3 // items listed per category in the compact view
	maxWhyWidth    = 40
	leftAloneNote  = "may still be in use or hold unsaved work"
	partialNote    = "* only partly scanned for secrets, more may exist"
	resumeNote     = "Deleting a transcript means you can't resume that session."
)

// ready reports whether clean offers the item.
func ready(it item.Item) bool { return it.Decision.Class == item.Offer && !it.Decision.DetailsOnly }

// catGroup is the items of one category, largest first.
type catGroup struct {
	cat   item.Category
	size  int64
	items []item.Item
}

// byCategory groups items by category: the largest groups first, and the
// largest items first within a group.
func byCategory(items []item.Item) []catGroup {
	idx := map[item.Category]int{}
	var gs []catGroup
	for _, it := range items {
		i, ok := idx[it.Category]
		if !ok {
			i = len(gs)
			idx[it.Category] = i
			gs = append(gs, catGroup{cat: it.Category})
		}
		gs[i].size += it.Size
		gs[i].items = append(gs[i].items, it)
	}
	for _, g := range gs {
		sort.SliceStable(g.items, func(a, b int) bool {
			if g.items[a].Size != g.items[b].Size {
				return g.items[a].Size > g.items[b].Size
			}
			return g.items[a].Path < g.items[b].Path
		})
	}
	sort.SliceStable(gs, func(i, j int) bool {
		if gs[i].size != gs[j].size {
			return gs[i].size > gs[j].size
		}
		return gs[i].cat < gs[j].cat
	})
	return gs
}

func totalSize(items []item.Item) int64 {
	var n int64
	for _, it := range items {
		n += it.Size
	}
	return n
}

// whyDead is the short reason an offered item counts as left behind.
func whyDead(it item.Item) string {
	if it.DeadReason != "" {
		return it.DeadReason
	}
	return "finished"
}

// whyKept is the reason an item is left alone.
func whyKept(it item.Item) string {
	if len(it.Decision.Reasons) == 0 {
		return "kept for safety"
	}
	return strings.Join(it.Decision.Reasons, "; ")
}

// whyWidth is the column width for a list of reasons, capped so one long
// reason doesn't push every path far right.
func whyWidth(whys []string) int {
	w := 0
	for _, s := range whys {
		if n := len([]rune(s)); n <= maxWhyWidth {
			w = max(w, n)
		}
	}
	return w
}

// writeSecrets prints the rotate-these-first section of the compact view.
func writeSecrets(w io.Writer, p painter, items []item.Item) {
	fmt.Fprintf(w, "\n%s Secrets in leftovers (rotate these first)\n", p.red("■"))
	lines := secretLines(items)
	shown := lines
	if len(shown) > maxSecretLines {
		shown = shown[:maxSecretLines]
	}
	wa, wb := 0, 0
	for _, l := range shown {
		wa = max(wa, len([]rune(l.a)))
		wb = max(wb, len([]rune(l.b)))
	}
	for _, l := range shown {
		fmt.Fprintf(w, "  %s  %s  %s\n", pad(l.a, wa), pad(l.b, wb), l.c)
	}
	if extra := len(lines) - len(shown); extra > 0 {
		fmt.Fprintf(w, "  … and %d more (see %s)\n", extra, p.cyan("report --details"))
	}
	fmt.Fprintf(w, "  %s\n", rotateNote)
}

// RenderCompact prints the everyday report: secrets to rotate, what is
// ready to clean (the largest few per category, with size, reason and
// path) and one line counting what is left alone.
func RenderCompact(w io.Writer, r scan.Result, color bool) {
	p := painter(color)
	var offers, left, secret []item.Item
	for _, it := range r.Items {
		if it.Decision.DetailsOnly { // --details only, secrets included
			continue
		}
		switch it.Decision.Class {
		case item.Offer:
			offers = append(offers, it)
		case item.LeftAlone:
			left = append(left, it)
		}
		if hasSecrets(it) && (it.Decision.Class == item.Offer || it.Decision.Class == item.LeftAlone) {
			secret = append(secret, it)
		}
	}
	if len(offers) == 0 && len(left) == 0 && len(secret) == 0 {
		fmt.Fprintf(w, "Nothing left behind. Last checked %s.\n", r.GeneratedAt.Format("2006-01-02 15:04"))
		writeIncomplete(w, r)
		return
	}

	total := totalSize(offers)
	if len(offers) > 0 {
		fmt.Fprintf(w, "Your agents left %s behind in %s.", HumanSize(total), plural(len(offers), "place", "places"))
	} else {
		fmt.Fprint(w, "Nothing to clean up right now.")
	}
	if len(secret) > 0 {
		fmt.Fprintf(w, "  %s.", plural(len(secret), "contains secrets", "contain secrets"))
	}
	fmt.Fprintln(w)
	writeIncomplete(w, r)

	if len(secret) > 0 {
		writeSecrets(w, p, secret)
	}

	if len(offers) > 0 {
		groups := byCategory(offers)
		heads := make([]string, len(groups))
		var whys []string
		hw := len("Ready to clean")
		for i, g := range groups {
			heads[i] = fmt.Sprintf("%s (%d)", labelFor(g.cat), len(g.items))
			hw = max(hw, len([]rune(heads[i]))+2)
			for j, it := range g.items {
				if j < maxPerCategory {
					whys = append(whys, whyDead(it))
				}
			}
		}
		ww := whyWidth(whys)
		fmt.Fprintf(w, "\n%s %s %s\n", p.yellow("■"), pad("Ready to clean", hw), padLeft(HumanSize(total), 6))
		for i, g := range groups {
			fmt.Fprintf(w, "  %s %s\n", pad(heads[i], hw), padLeft(HumanSize(g.size), 6))
			for j, it := range g.items {
				if j == maxPerCategory {
					fmt.Fprintf(w, "    … and %d more\n", len(g.items)-maxPerCategory)
					break
				}
				fmt.Fprintf(w, "    %s  %s  %s\n", padLeft(HumanSize(it.Size), 6), pad(whyDead(it), ww), Tilde(it.Path))
			}
		}
	}

	if len(left) > 0 {
		fmt.Fprintf(w, "\n%s Left alone: %s that %s (%s says why)\n", p.green("■"),
			plural(len(left), "item", "items"), leftAloneNote, p.cyan("report --details"))
	}

	fmt.Fprintf(w, "\n→ %s   → %s\n", p.cyan("clean"), p.cyan("report --details"))
}

func labelFor(c item.Category) string {
	if l, ok := categoryLabels[c]; ok {
		return l
	}
	return string(c)
}

// age renders the time since t as 5m, 3h or 12d; "?" for a zero time.
func age(now, t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// itemLines prints one line per item: id, category, size, age, reason, path.
// Items only partly scanned for secrets get a "*" after the reason. It
// returns whether any did.
func itemLines(w io.Writer, p painter, now time.Time, items []item.Item, why func(item.Item) string) bool {
	cw, ww := 0, 0
	var whys []string
	for _, it := range items {
		cw = max(cw, len(it.Category))
		whys = append(whys, why(it))
	}
	ww = whyWidth(whys)
	marked := false
	for i, it := range items {
		y := whys[i]
		if it.SecretsPartial && !it.Unchecked {
			y += "*"
			marked = true
		}
		fmt.Fprintf(w, "  %s  %s  %s  %s  %s  %s\n", p.cyan(it.ID), pad(string(it.Category), cw),
			padLeft(HumanSize(it.Size), 6), padLeft(age(now, it.Newest), 4), pad(y, ww+1), Tilde(it.Path))
	}
	return marked
}

// RenderDetails prints every item, one line each, in three sections: what
// needs the person (secrets to rotate), what clean would remove, and what
// it leaves alone.
func RenderDetails(w io.Writer, r scan.Result, color bool) {
	p := painter(color)
	if len(r.Items) == 0 {
		fmt.Fprintf(w, "Nothing left behind. Last checked %s.\n", r.GeneratedAt.Format("2006-01-02 15:04"))
		writeIncomplete(w, r)
		return
	}
	var offers, left, secret []item.Item
	for _, it := range r.Items {
		if ready(it) {
			offers = append(offers, it)
		} else {
			left = append(left, it)
		}
		if hasSecrets(it) {
			secret = append(secret, it)
		}
	}
	fmt.Fprintf(w, "%s: %d ready to clean (%s), %d left alone", plural(len(r.Items), "item", "items"),
		len(offers), HumanSize(totalSize(offers)), len(left))
	if len(secret) > 0 {
		fmt.Fprintf(w, ", %d with secrets", len(secret))
	}
	fmt.Fprintln(w)
	writeIncomplete(w, r)

	if len(secret) > 0 {
		fmt.Fprintf(w, "\n%s Needs you: rotate these secrets\n", p.red("■"))
		type row struct{ id, masked, label, where string }
		var rows []row
		for _, it := range secret {
			for _, f := range it.Secrets {
				where := Tilde(filepath.Join(it.Path, f.Path)) // f.Path is "" for a single-file item
				rows = append(rows, row{it.ID, f.Masked, SecretLabel(f.RuleID), fmt.Sprintf("%s:%d", where, f.Line)})
			}
		}
		wm, wl := 0, 0
		for _, r := range rows {
			wm = max(wm, len([]rune(r.masked)))
			wl = max(wl, len([]rune(r.label)))
		}
		for _, r := range rows {
			fmt.Fprintf(w, "  %s  %s  %s  %s\n", p.cyan(r.id), pad(r.masked, wm), pad(r.label, wl), r.where)
		}
		fmt.Fprintf(w, "  %s\n", rotateNote)
	}

	marked := false
	if len(offers) > 0 {
		fmt.Fprintf(w, "\n%s Ready to clean (%d, %s)\n", p.yellow("■"), len(offers), HumanSize(totalSize(offers)))
		var sorted []item.Item
		for _, g := range byCategory(offers) {
			sorted = append(sorted, g.items...)
		}
		marked = itemLines(w, p, r.GeneratedAt, sorted, whyDead)
		for _, it := range offers {
			if it.Category == item.Transcript {
				fmt.Fprintf(w, "  %s\n", resumeNote)
				break
			}
		}
	}
	if len(left) > 0 {
		fmt.Fprintf(w, "\n%s Left alone (%d)\n", p.green("■"), len(left))
		var sorted []item.Item
		for _, g := range byCategory(left) {
			sorted = append(sorted, g.items...)
		}
		if itemLines(w, p, r.GeneratedAt, sorted, whyKept) {
			marked = true
		}
	}
	if marked {
		fmt.Fprintf(w, "\n%s\n", partialNote)
	}
}

// WriteJSON writes the result as indented JSON. Secrets in it are already
// masked: findings never carry a raw value.
func WriteJSON(w io.Writer, r scan.Result) error {
	if r.Items == nil {
		r.Items = []item.Item{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
