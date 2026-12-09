package scan_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Audarya07/dustpan/internal/item"
	"github.com/Audarya07/dustpan/internal/scan"
	"github.com/Audarya07/dustpan/internal/secrets"
)

// Running out of time while checking items must never drop the rest: they
// are listed, left alone and marked unchecked, and the result says it timed
// out (not that it is still reading sessions).
func TestRunOutOfTimeKeepsRemainingItems(t *testing.T) {
	h := newFixtureHome(t)
	var paths []string
	for _, n := range []string{"a", "b", "c"} {
		p := h.mkdir(h.tmpPath("scratch-" + n))
		h.write(p, "f", "x")
		paths = append(paths, p)
	}
	c := h.context(h.index(created(paths[0], true, "s1"), created(paths[1], true, "s1"), created(paths[2], true, "s1")))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Progress = func(stage string, done, _ int) {
		if stage == "Checking items" && done == 2 {
			cancel() // the first item was checked; time is up for the rest
		}
	}
	res, err := scan.Run(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || !res.Incomplete || res.StillReading {
		t.Fatalf("TimedOut=%v Incomplete=%v StillReading=%v", res.TimedOut, res.Incomplete, res.StillReading)
	}
	if res.TimedOutWhile != scan.StageChecking {
		t.Fatalf("TimedOutWhile = %q, want %q", res.TimedOutWhile, scan.StageChecking)
	}
	if len(res.Items) != 3 {
		t.Fatalf("want all 3 items listed, got %d: %+v", len(res.Items), res.Items)
	}
	offers, unchecked := 0, 0
	for _, it := range res.Items {
		switch {
		case it.Decision.Class == item.Offer:
			offers++
		case it.Unchecked && it.Decision.Class == item.LeftAlone &&
			strings.Contains(strings.Join(it.Decision.Reasons, ";"), "ran out of time"):
			unchecked++
		default:
			t.Errorf("unexpected item %s: %+v", it.Path, it.Decision)
		}
	}
	if offers != 1 || unchecked != 2 {
		t.Fatalf("offers=%d unchecked=%d, want 1 and 2", offers, unchecked)
	}
}

// The secret pass runs after every item is evaluated; items it has no time
// for keep their decision and are marked partially scanned.
func TestRunOutOfTimeDuringSecretScan(t *testing.T) {
	h := newFixtureHome(t)
	a := h.mkdir(h.tmpPath("scratch-a"))
	b := h.mkdir(h.tmpPath("scratch-b"))
	h.write(a, "f", "x")
	h.write(b, "f", "x")
	c := h.context(h.index(created(a, true, "s1"), created(b, true, "s1")))
	sc, err := secrets.New()
	if err != nil {
		t.Fatal(err)
	}
	c.Secrets = sc
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Progress = func(stage string, done, _ int) {
		if stage == "Checking for secrets" && done == 2 {
			cancel()
		}
	}
	res, err := scan.Run(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.TimedOutWhile != scan.StageSecrets || res.NotScanned != 1 {
		t.Fatalf("TimedOut=%v TimedOutWhile=%q NotScanned=%d, want true, %q, 1", res.TimedOut, res.TimedOutWhile, res.NotScanned, scan.StageSecrets)
	}
	partial := 0
	for _, it := range res.Items {
		if it.Decision.Class != item.Offer {
			t.Errorf("%s: decision must survive a secret-scan timeout, got %+v", it.Path, it.Decision)
		}
		if it.SecretsPartial {
			partial++
		}
	}
	if len(res.Items) != 2 || partial != 1 {
		t.Fatalf("items=%d partial=%d, want 2 and 1", len(res.Items), partial)
	}
}
