package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/term"

	"github.com/Audarya07/dustpan/internal/env"
)

const (
	progressDelay    = 400 * time.Millisecond // quick runs show nothing
	progressInterval = 100 * time.Millisecond
)

// progress draws one status line on a terminal, redrawn in place and erased
// by clear. A nil *progress (stderr is not a terminal) does nothing, so
// output that is piped or captured never contains it.
type progress struct {
	w       io.Writer
	started time.Time
	now     func() time.Time
	last    time.Time
	stage   string
	drawn   bool
}

func newProgress(w io.Writer) *progress {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return nil
	}
	return &progress{w: w, started: time.Now(), now: time.Now}
}

// update shows stage, with "done/total" when total > 0.
func (p *progress) update(stage string, done, total int) {
	if p == nil {
		return
	}
	t := p.now()
	if t.Sub(p.started) < progressDelay || (stage == p.stage && t.Sub(p.last) < progressInterval) {
		p.stage = stage
		return
	}
	p.stage, p.last = stage, t
	msg := env.AppName + ": " + stage
	if total > 0 {
		msg += fmt.Sprintf(" (%d/%d)", done, total)
	}
	fmt.Fprint(p.w, "\r\033[K"+msg+"…")
	p.drawn = true
}

// clear erases the status line, if one was drawn.
func (p *progress) clear() {
	if p == nil || !p.drawn {
		return
	}
	fmt.Fprint(p.w, "\r\033[K")
	p.drawn = false
}
