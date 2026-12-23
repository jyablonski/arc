package stats

import (
	"sync/atomic"
	"time"
)

var waited atomic.Int64

// AddWait records time this process spent blocked on the person, so the
// invocation's record can tell idle time from work.
func AddWait(d time.Duration) { waited.Add(int64(d)) }

// Waited is the total recorded by AddWait.
func Waited() time.Duration { return time.Duration(waited.Load()) }
