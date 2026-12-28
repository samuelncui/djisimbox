package simbox

import (
	"context"
	"slices"
	"sync"
	"time"
)

// keepEnded is how long a Live remembers a call that is over, for those who ask late.
const keepEnded = 10 * time.Minute

// Live has the latest state of a Box, for those who look something up in it or wait for a call to change. Its zero
// value has no state yet.
type Live struct {
	mu    sync.Mutex
	state State
	known bool
	// calls are all those seen lately, and over is when those that ended did.
	calls map[string]Call
	over  map[string]time.Time
	// changed closes when the next state comes.
	changed chan struct{}
}

// Set takes the next state. A call that is no longer in it is over.
func (l *Live) Set(s State) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.calls == nil {
		l.calls, l.over = map[string]Call{}, map[string]time.Time{}
	}
	l.state, l.known = s, true
	for id, call := range l.calls {
		if !slices.ContainsFunc(s.Calls, func(c Call) bool { return c.ID == id }) {
			call.State = Ended
			l.calls[id] = call
		}
	}
	for _, call := range s.Calls {
		l.calls[call.ID] = call
	}

	// Forget those that have been over for long.
	now := time.Now()
	for id, call := range l.calls {
		since, ended := l.over[id]
		switch {
		case call.State == Ended && !ended:
			l.over[id] = now
		case ended && now.Sub(since) > keepEnded && !slices.ContainsFunc(s.Calls, func(c Call) bool { return c.ID == id }):
			delete(l.calls, id)
			delete(l.over, id)
		}
	}
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

// State returns the latest state; false before there is any.
func (l *Live) State() (State, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state, l.known
}

// SIM finds a SIM in the latest state; false when it is not in a modem.
func (l *Live) SIM(iccid string) (SIM, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.IndexFunc(l.state.SIMs, func(s SIM) bool { return s.ICCID == iccid })
	if i < 0 {
		return SIM{}, false
	}
	return l.state.SIMs[i], true
}

// Call returns the latest version of a call; its zero value when it was never seen.
func (l *Live) Call(id string) Call {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls[id]
}

// Wait returns a call once it has reached one of the phases, or with the error of ctx once that ends. A call that was
// just placed may not be known yet, which is not taken for its end.
func (l *Live) Wait(ctx context.Context, id string, phases ...Phase) (Call, error) {
	for {
		l.mu.Lock()
		call := l.calls[id]
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		changed := l.changed
		l.mu.Unlock()
		if slices.Contains(phases, call.State) {
			return call, nil
		}
		select {
		case <-ctx.Done():
			return call, ctx.Err()
		case <-changed:
		}
	}
}
