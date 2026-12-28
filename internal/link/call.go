package link

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Error is a failure that the other end reported. Code tells it apart where that matters.
type Error struct {
	Code string `json:"code,omitempty"`
	Text string `json:"text"`
}

func (e *Error) Error() string { return e.Text }

// codeForgotten answers a call so old that nobody knows any more whether it ran.
const codeForgotten = "forgotten"

type request struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type response struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// call is one that this end waits for.
type call struct {
	// taken closes when the other end has begun, and answer receives how it ended.
	taken  chan struct{}
	begun  bool
	answer chan response
}

// service is a call of the other end.
type service struct {
	cancel context.CancelFunc
	// response is what it ended with, sealed messages being made of it as often as it is asked for; nil until then.
	response []byte
	ended    time.Time
}

// Call runs a method at the other end and stores its result, unless that is nil. The method runs once at most,
// however often the call has to be sent. The error is ErrDown when it did not run, wraps ErrLost when nobody can
// tell, is an *Error when the method failed, and ctx's when ctx ended first.
func (p *Peer) Call(ctx context.Context, method string, params, result any) error {
	// Without a connection it is not even begun, so the caller knows that nothing happens later on.
	s, _ := p.current()
	if s == nil || len(p.best(s)) == 0 {
		return ErrDown
	}
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	c := &call{taken: make(chan struct{}), answer: make(chan response, 1)}
	s.mu.Lock()
	s.next++
	id := s.next
	s.calls[id] = c
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.calls, id)
	}()
	message, err := json.Marshal(request{ID: id, Method: method, Params: body})
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	message = append([]byte{kindRequest}, message...)

	// Send it, and again on the next connection when nobody takes it. Once it is taken, sending it again only
	// fetches a result that got lost, so that is done less and less often.
	taken, asked := c.taken, p.times.resend
	for attempt := 0; ; attempt++ {
		_, joined := p.current()
		wait := p.times.resendMax
		if conns := p.best(s); len(conns) > 0 {
			joined = nil
			chosen := conns[attempt%len(conns)]
			chosen.send(message)
			wait = asked
			if taken != nil {
				trip := min(chosen.score(time.Now()), p.times.resendMax)
				wait = min(max(p.times.resend, 2*trip)<<min(attempt/len(conns), 4), p.times.resendMax)
			}
		}
		timer := time.NewTimer(wait)
		for again := false; !again; {
			select {
			case answer := <-c.answer:
				timer.Stop()
				return finish(method, answer, result)
			case <-taken:
				taken = nil
				timer.Reset(asked)
			case <-timer.C:
				again = true
				if taken == nil {
					asked = min(2*asked, p.times.resendMax)
				}
			case <-joined:
				again = true
			case <-s.ctx.Done():
				return fmt.Errorf("%s: %w", method, ErrLost)
			case <-ctx.Done():
				s.abandon(id)
				return ctx.Err()
			}
		}
		timer.Stop()
	}
}

func finish(method string, r response, result any) error {
	if r.Error != nil && r.Error.Code == codeForgotten {
		return fmt.Errorf("%s: %w", method, ErrLost)
	}
	if r.Error != nil {
		return r.Error
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(r.Result, result); err != nil {
		return fmt.Errorf("%s: read the result: %w", method, err)
	}
	return nil
}

// abandon tells the other end that nobody waits for a call any more.
func (s *session) abandon(id uint64) {
	for _, c := range s.peer.best(s) {
		if c.send(binary.BigEndian.AppendUint64([]byte{kindCancel}, id)) {
			return
		}
	}
}

func (s *session) taken(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.calls[id]; c != nil && !c.begun {
		c.begun = true
		close(c.taken)
	}
}

func (s *session) response(body []byte) {
	var r response
	if err := json.Unmarshal(body, &r); err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.calls[r.ID]; c != nil {
		select {
		case c.answer <- r:
		default: // It came already, on another connection.
		}
	}
}

// request begins a call of the other end, or answers again when it was sent again.
func (s *session) request(c *conn, body []byte) {
	var r request
	if err := json.Unmarshal(body, &r); err != nil {
		return
	}

	// Once it has ended, only the result is sent again; before that, only that it was taken.
	s.mu.Lock()
	defer s.mu.Unlock()
	if known := s.served[r.ID]; known != nil {
		if known.response != nil {
			c.send(known.response)
		} else {
			c.send(binary.BigEndian.AppendUint64([]byte{kindTaken}, r.ID))
		}
		return
	}
	if r.ID <= s.floor {
		body, _ := json.Marshal(response{ID: r.ID, Error: &Error{Code: codeForgotten, Text: "the call is too old"}})
		c.send(append([]byte{kindResponse}, body...))
		return
	}
	s.forget(time.Now())

	ctx, cancel := context.WithCancel(s.ctx)
	served := &service{cancel: cancel}
	s.served[r.ID] = served
	c.send(binary.BigEndian.AppendUint64([]byte{kindTaken}, r.ID))
	go s.run(ctx, r, served)
}

func (s *session) run(ctx context.Context, r request, served *service) {
	defer served.cancel()
	answer := response{ID: r.ID}
	s.peer.mu.Lock()
	handler := s.peer.handlers[r.Method]
	s.peer.mu.Unlock()
	if handler == nil {
		answer.Error = &Error{Code: "no-method", Text: "the other end does not know " + r.Method}
	} else if result, err := handler(ctx, r.Params); err != nil {
		if !errors.As(err, &answer.Error) {
			answer.Error = &Error{Text: err.Error()}
		}
	} else if answer.Result, err = json.Marshal(result); err != nil {
		answer.Error = &Error{Text: err.Error()}
	}
	body, err := json.Marshal(answer)
	if err != nil {
		body, _ = json.Marshal(response{ID: r.ID, Error: &Error{Text: err.Error()}})
	}

	// Keep it for a caller who asks again, and send it on two connections, so that a stall of one does not matter.
	s.mu.Lock()
	served.response, served.ended = append([]byte{kindResponse}, body...), time.Now()
	s.mu.Unlock()
	for i, c := range s.peer.best(s) {
		if i == copies {
			break
		}
		c.send(served.response)
	}
}

// forget drops the results that nobody asks for any more: all before the first call that still runs or has ended
// lately. floor then tells the forgotten calls from new ones. s.mu is held.
func (s *session) forget(now time.Time) {
	keep := uint64(0)
	for id, served := range s.served {
		if served.response == nil || now.Sub(served.ended) < s.peer.times.remember {
			if keep == 0 || id < keep {
				keep = id
			}
		}
	}
	for id := range s.served {
		if keep == 0 || id < keep {
			s.floor = max(s.floor, id)
			delete(s.served, id)
		}
	}
}

func (s *session) cancel(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if served := s.served[id]; served != nil {
		served.cancel()
	}
}
