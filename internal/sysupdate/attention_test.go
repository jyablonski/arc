package sysupdate

import (
	"bufio"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jyablonski/arc/internal/stats"
	"github.com/stretchr/testify/require"
)

func TestAttention_notifiesOnlyWhenNobodyAnswers(t *testing.T) {
	notified := make(chan string, 4)
	r, w := io.Pipe()
	a := newAttention(r, func(_, body string) { notified <- body })
	a.delay = 20 * time.Millisecond
	reader := bufio.NewReader(a)
	before := stats.Waited()

	go func() {
		// Answer only after the notification, as someone returning would.
		<-notified
		_, _ = io.WriteString(w, "y\n")
	}()
	line, err := reader.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "y\n", line)
	require.GreaterOrEqual(t, stats.Waited()-before, a.delay, "the wait is counted for arc stats")

	quick := newAttention(strings.NewReader("y\n"), func(_, body string) { notified <- body })
	_, err = bufio.NewReader(quick).ReadString('\n')
	require.NoError(t, err)
	require.Empty(t, notified)
}

func TestAttention_finishedOnlyAfterAnUnattendedStretch(t *testing.T) {
	var got []string
	a := newAttention(strings.NewReader(""), func(_, body string) { got = append(got, body) })
	a.finished("quick")
	a.lastSeen.Store(time.Now().Add(-time.Hour).UnixNano())
	a.finished("slow")
	require.Equal(t, []string{"slow"}, got)
}

func TestAttention_keepSudoPausesWhileWaiting(t *testing.T) {
	var renewals atomic.Int32
	d := Deps{RunLogged: func(_ io.Writer, visible bool, name string, args ...string) error {
		if !visible && name+" "+strings.Join(args, " ") == "sudo -n -v" {
			renewals.Add(1)
		}
		return nil
	}}
	a := newAttention(strings.NewReader(""), func(string, string) {})

	a.waiting.Add(1)
	stop := a.keepSudo(d, time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	require.Zero(t, renewals.Load(), "an abandoned prompt must not hold sudo open")

	a.waiting.Add(-1)
	require.Eventually(t, func() bool { return renewals.Load() > 0 }, 5*time.Second, time.Millisecond)
	stop()
	n := renewals.Load()
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, n, renewals.Load(), "renewal ends with the run")
}
