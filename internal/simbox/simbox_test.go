package simbox

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestLiveTellsWhenACallChanges(t *testing.T) {
	// A call that was just placed is not known yet, which is not its end.
	var l Live
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, known := l.State(); known {
		t.Error("a state before there is any")
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	l.Set(State{SIMs: []SIM{{ICCID: "a", Number: "+1"}}})
	if _, err := l.Wait(short, "x", Active, Ended); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v", err)
	}

	// Whoever waits learns the first of the phases that comes, and the failure.
	got := make(chan Call, 1)
	go func() { c, _ := l.Wait(ctx, "x", Active, Ended); got <- c }()
	l.Set(State{Calls: []Call{{ID: "x", State: Dialing}}})
	l.Set(State{Calls: []Call{{ID: "x", State: Ended, Failure: "no sound"}}})
	if c := <-got; c.State != Ended || c.Failure != "no sound" {
		t.Errorf("call %+v", c)
	}

	// One that is not told of any more is over, and stays so for those who ask late.
	l.Set(State{Calls: []Call{{ID: "y", State: Active}}})
	l.Set(State{})
	if c, err := l.Wait(ctx, "y", Ended); err != nil || c.State != Ended {
		t.Errorf("call %+v, error %v", c, err)
	}
	if l.Call("x").Failure != "no sound" || l.Call("never") != (Call{}) {
		t.Errorf("calls %+v, %+v", l.Call("x"), l.Call("never"))
	}
	if _, found := l.SIM("a"); found {
		t.Error("found a SIM that is gone")
	}
}

func TestLiveForgetsOldCalls(t *testing.T) {
	var l Live
	l.Set(State{Calls: []Call{{ID: "old", State: Active}, {ID: "still", State: Active}}})
	l.Set(State{Calls: []Call{{ID: "still", State: Active}}})
	l.over["old"] = time.Now().Add(-2 * keepEnded)
	l.Set(State{Calls: []Call{{ID: "still", State: Active}}})
	if len(l.calls) != 1 || len(l.over) != 0 {
		t.Errorf("calls %v, over %v", l.calls, l.over)
	}
}

// taker takes what it is offered, or refuses it.
type taker struct {
	mu      sync.Mutex
	offered []string
	refuse  map[string]bool
}

func (t *taker) offer(_ context.Context, value string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.offered = append(t.offered, value)
	if t.refuse[value] {
		return errors.New("not now")
	}
	return nil
}

func (t *taker) allow(value string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.refuse, value)
}

func (t *taker) wants(tb testing.TB, want ...string) {
	tb.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		t.mu.Lock()
		got := slices.Clone(t.offered)
		t.mu.Unlock()
		if slices.Equal(got, want) {
			return
		}
		if len(got) > len(want) || time.Now().After(deadline) {
			tb.Fatalf("offered %q, want %q", got, want)
		}
	}
}

func TestOutboxOffersUntilTaken(t *testing.T) {
	// Things are offered in order; one that is refused does not hold up the next.
	who, refused := &taker{refuse: map[string]bool{"a": true}}, make(chan string, 9)
	o := Outbox[string]{Offer: who.offer, Refused: func(value string, _ error) { refused <- value }}
	o.Put("1", "a")
	o.Put("2", "b")
	o.Put("2", "again")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); o.Run(ctx) }()
	who.wants(t, "a", "b")

	// It is offered again when that may help, and then no more. The refusal is told once.
	o.Retry()
	who.wants(t, "a", "b", "a")
	who.mu.Lock()
	who.offered = who.offered[:2]
	who.mu.Unlock()
	who.allow("a")
	o.Retry()
	who.wants(t, "a", "b", "a")
	o.Retry()
	o.Put("3", "c")
	who.wants(t, "a", "b", "a", "c")

	// What is removed is not offered to a taker who has forgotten everything.
	o.Remove("2")
	o.Again()
	who.wants(t, "a", "b", "a", "c", "a", "c")
	if len(refused) != 1 || <-refused != "a" {
		t.Error("the refusal was not told once")
	}
	if !o.Has("1") || o.Has("2") {
		t.Error("the wrong things are left")
	}
	cancel()
	<-done
}

func TestOutboxOffersAgainWhatWasJustBeingTaken(t *testing.T) {
	// The taker is started again while it takes something: whether it still knows of it cannot be told.
	taking, taken := make(chan struct{}), make(chan struct{}, 2)
	o := Outbox[string]{Offer: func(context.Context, string) error {
		taken <- struct{}{}
		<-taking
		return nil
	}}
	o.Put("1", "a")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); o.Run(ctx) }()
	<-taken
	o.Again()
	close(taking)
	select {
	case <-taken:
	case <-time.After(2 * time.Second):
		t.Error("not offered again")
	}
	cancel()
	<-done
}
