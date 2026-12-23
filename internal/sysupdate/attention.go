package sysupdate

import (
	"context"
	"io"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/jyablonski/arc/internal/stats"
)

const (
	// attentionDelay is how long a prompt may sit unanswered, or a run go
	// without input, before arc assumes nobody is watching the terminal.
	attentionDelay = 30 * time.Second
	// sudoKeepAlive renews credentials well inside sudo's 5 minute default.
	sudoKeepAlive = time.Minute
	// realWait separates a person answering from a call that returned at once,
	// such as sudo -v with cached credentials.
	realWait = 200 * time.Millisecond

	notifyTitle = "arc update system"
)

// attention tracks when a run is blocked on the person: it counts that time
// for arc stats, sends a desktop notification when nobody answers, and holds
// off sudo renewal so an abandoned prompt does not keep root access alive.
//
// It is also the reader every prompt goes through, so no gate can miss it.
type attention struct {
	in     io.Reader
	notify func(title, body string)
	delay  time.Duration

	waiting  atomic.Int32
	lastSeen atomic.Int64
}

func newAttention(in io.Reader, notify func(title, body string)) *attention {
	a := &attention{in: in, notify: notify, delay: attentionDelay}
	a.lastSeen.Store(time.Now().UnixNano())
	return a
}

// Read blocks on the person. Prompts share one bufio.Reader over it, which
// only calls Read when it has no typed-ahead line to serve.
func (a *attention) Read(p []byte) (n int, err error) {
	_ = a.during("waiting for your answer", func() error {
		n, err = a.in.Read(p)
		return err
	})
	return n, err
}

func (a *attention) during(reason string, fn func() error) error {
	start := time.Now()
	a.waiting.Add(1)
	timer := time.AfterFunc(a.delay, func() { a.notify(notifyTitle, reason) })
	defer func() {
		timer.Stop()
		a.waiting.Add(-1)
		waited := time.Since(start)
		stats.AddWait(waited)
		if waited >= realWait {
			a.lastSeen.Store(time.Now().UnixNano())
		}
	}()
	return fn()
}

// finished announces the result of a run nobody has touched for a while.
func (a *attention) finished(body string) {
	if time.Since(time.Unix(0, a.lastSeen.Load())) >= a.delay {
		a.notify(notifyTitle, body)
	}
}

// keepSudo renews sudo until the returned function is called, so a long build
// does not end at a password prompt. -n makes a lapsed credential fail
// quietly instead of prompting from the background.
func (a *attention) keepSudo(d Deps, every time.Duration) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if a.waiting.Load() == 0 {
					_ = d.RunLogged(io.Discard, false, "sudo", "-n", "-v")
				}
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

// desktopNotify is best-effort: without notify-send or a desktop session the
// terminal output is all there is.
func desktopNotify(title, body string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, "notify-send", "--app-name=arc", title, body).Run()
}
