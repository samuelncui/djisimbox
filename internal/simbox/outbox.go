package simbox

import (
	"context"
	"sync"
	"time"
)

// retryAfter is the pause before something that was not taken is offered again.
const retryAfter = 5 * time.Second

// Outbox hands things to someone who may not be able to take them now: in the order they were put, and again until
// they do. What was taken stays known until it is removed, so that it is not put twice.
type Outbox[T any] struct {
	// Offer hands over one thing; nil means that it was taken.
	Offer func(context.Context, T) error
	// Refused, if set, is told once when something is not taken at the first attempt.
	Refused func(T, error)

	mu    sync.Mutex
	items []*item[T]
	// round counts the calls of Again: what was being offered then has to be offered once more as well.
	round int
	wake  chan struct{}
}

type item[T any] struct {
	id    string
	value T
	taken bool
	// told is set once Refused was.
	told bool
}

// Put adds something, unless it is there already.
func (o *Outbox[T]) Put(id string, value T) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.find(id) < 0 {
		o.items = append(o.items, &item[T]{id: id, value: value})
		o.poke()
	}
}

// Has reports whether something is there, taken or not.
func (o *Outbox[T]) Has(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.find(id) >= 0
}

// Remove forgets something.
func (o *Outbox[T]) Remove(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if i := o.find(id); i >= 0 {
		o.items = append(o.items[:i:i], o.items[i+1:]...)
	}
}

// Again offers everything once more, because whoever took it does not know of it any more.
func (o *Outbox[T]) Again() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.round++
	for _, one := range o.items {
		one.taken = false
	}
	o.poke()
}

// Retry offers at once what was not taken, because it may be possible now.
func (o *Outbox[T]) Retry() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.poke()
}

// Run offers what there is until ctx ends.
func (o *Outbox[T]) Run(ctx context.Context) {
	for {
		o.mu.Lock()
		wake, round := o.signal(), o.round
		select {
		case <-wake: // Whatever that was for is seen now.
		default:
		}
		waiting := make([]*item[T], 0, len(o.items))
		for _, one := range o.items {
			if !one.taken {
				waiting = append(waiting, one)
			}
		}
		o.mu.Unlock()

		// One that is not taken does not hold up the others.
		again := false
		for _, one := range waiting {
			err := o.Offer(ctx, one.value)
			if ctx.Err() != nil {
				return
			}
			if err != nil && !one.told && o.Refused != nil {
				o.Refused(one.value, err)
			}
			o.mu.Lock()
			one.taken = err == nil && round == o.round
			o.mu.Unlock()
			one.told = one.told || err != nil
			again = again || err != nil
		}

		// Wait for more, or to try again.
		var retry <-chan time.Time
		if again {
			retry = time.After(retryAfter)
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-retry:
		}
	}
}

func (o *Outbox[T]) find(id string) int {
	for i, one := range o.items {
		if one.id == id {
			return i
		}
	}
	return -1
}

// signal returns the channel that wakes Run; o.mu is held, as it is for poke.
func (o *Outbox[T]) signal() chan struct{} {
	if o.wake == nil {
		o.wake = make(chan struct{}, 1)
	}
	return o.wake
}

func (o *Outbox[T]) poke() {
	select {
	case o.signal() <- struct{}{}:
	default:
	}
}
