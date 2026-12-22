package tgcalls

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

// testPrime is a public 2048-bit safe prime for generator 3, as Telegram serves one.
const testPrime = "C71CAEB9C6B1C9048E6C522F70F13F73980D40238E3E21C14934D037563D930F48198A0AA7C14058229493D22530F4DBFA336F6E0AC925139543AED44CCE7C3720FD51F69458705AC68CD4FE6B6B13ABDC9746512969328454F18FAF8C595F642477FE96BB2A941D5BCD1D4AC8CC49880708FA9B378E3C4F3A9060BEE67CF9A4A4A695811051907E162753B56B0F6B410DBA74D8A84B2A14B3144E0EF1284754FD17ED950D5965B4B9DD46582DB1178D169C6BC465B0D6FF9CA3928FEF5B9AE4E418FC15E83EBEA0F87FA9FF5EED70050DED2849F47BF959D956850CE929851F0D8115F635B105EE2E4E15D04B2454BF6F4FADF034B10403119CD8E3B92FCC5B"

// fakeServer answers the phone methods a call uses and records what it was asked.
type fakeServer struct {
	mu        sync.Mutex
	discarded []tg.InputPhoneCall
	signaled  []tg.InputPhoneCall
	// request, accept and confirm answer the methods of the same name.
	request func() (tg.PhoneCallClass, error)
	accept  func() error
	confirm func(*tg.PhoneConfirmCallRequest) (tg.PhoneCallClass, error)
}

func (s *fakeServer) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	var response bin.Encoder
	switch request := input.(type) {
	case *tg.MessagesGetDhConfigRequest:
		prime, err := hex.DecodeString(testPrime)
		if err != nil {
			return err
		}
		response = &tg.MessagesDhConfig{G: 3, P: prime, Random: make([]byte, keySize)}
	case *tg.PhoneRequestCallRequest:
		call, err := s.request()
		if err != nil {
			return err
		}
		response = &tg.PhonePhoneCall{PhoneCall: call}
	case *tg.PhoneAcceptCallRequest:
		if err := s.accept(); err != nil {
			return err
		}
		response = &tg.PhonePhoneCall{PhoneCall: &tg.PhoneCallWaiting{ID: request.Peer.ID}}
	case *tg.PhoneConfirmCallRequest:
		call, err := s.confirm(request)
		if err != nil {
			return err
		}
		response = &tg.PhonePhoneCall{PhoneCall: call}
	case *tg.PhoneDiscardCallRequest:
		s.mu.Lock()
		s.discarded = append(s.discarded, request.Peer)
		s.mu.Unlock()
		response = &tg.Updates{}
	case *tg.PhoneSendSignalingDataRequest:
		s.mu.Lock()
		s.signaled = append(s.signaled, request.Peer)
		s.mu.Unlock()
		response = &tg.BoolTrue{}
	default:
		return errors.New("unexpected request")
	}
	buf := &bin.Buffer{}
	if err := response.Encode(buf); err != nil {
		return err
	}
	return output.Decode(buf)
}

// ended lists the calls the client discarded on the server.
func (s *fakeServer) ended() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int64
	for _, call := range s.discarded {
		ids = append(ids, call.ID)
	}
	return ids
}

func newTestClient(server *fakeServer) *Client { return NewClient(tg.NewClient(server), Options{}) }

func update(t *testing.T, c *Client, call tg.PhoneCallClass) {
	t.Helper()
	if err := c.Handle(context.Background(), &tg.UpdatePhoneCall{PhoneCall: call}); err != nil {
		t.Fatal(err)
	}
}

func TestRejectLeavesTheCallInProgress(t *testing.T) {
	// A first call is in progress, with its signaling channel up.
	server := &fakeServer{}
	c := newTestClient(server)
	key := bytes.Repeat([]byte{7}, keySize)
	first := newCallState(true)
	first.input = tg.InputPhoneCall{ID: 1, AccessHash: 10}
	first.sig = newSignalingEncryption(key, true)
	first.conn = newConn(true, c.log)
	c.setActive(first)

	// A second call arrives and is rejected; only that one is discarded.
	second := &IncomingCall{client: c, req: &tg.PhoneCallRequested{ID: 2, AccessHash: 20}}
	if err := second.Reject(context.Background()); err != nil {
		t.Fatal(err)
	}
	update(t, c, &tg.PhoneCallDiscarded{ID: 2})
	if ids := server.ended(); len(ids) != 1 || ids[0] != 2 || len(first.discarded) != 0 {
		t.Fatalf("discarded %v, first call told %d", ids, len(first.discarded))
	}

	// Signaling still reaches the first call, which acknowledges it.
	packet, err := newSignalingEncryption(key, false).encryptMessage([]byte(`{"@type":"MediaState"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.HandleSignalingData(context.Background(), &tg.UpdatePhoneCallSignalingData{PhoneCallID: 1, Data: packet}); err != nil {
		t.Fatal(err)
	}
	if len(server.signaled) != 1 || server.signaled[0].ID != 1 {
		t.Fatalf("acks went to %v", server.signaled)
	}

	// So do the peer's hang-up and our own.
	update(t, c, &tg.PhoneCallDiscarded{ID: 1})
	if len(first.discarded) != 1 {
		t.Fatal("the peer's hang-up was lost")
	}
	if err := c.Discard(context.Background(), DiscardHangup); err != nil {
		t.Fatal(err)
	}
	if ids := server.ended(); len(ids) != 2 || ids[1] != 1 {
		t.Fatalf("discarded %v", ids)
	}
}

func TestRequestKeepsEarlyUpdatesOfItsOwnCallOnly(t *testing.T) {
	// Updates arrive before phone.requestCall returns the call's ID: another call's
	// hang-up, then the answer to this one.
	server := &fakeServer{}
	c := newTestClient(server)
	answered := make([]byte, keySize)
	answered[0] = 0x40
	server.request = func() (tg.PhoneCallClass, error) {
		update(t, c, &tg.PhoneCallDiscarded{ID: 2, Reason: &tg.PhoneCallDiscardReasonHangup{}})
		update(t, c, &tg.PhoneCallAccepted{ID: 1, AccessHash: 10, GB: answered})
		return &tg.PhoneCallWaiting{ID: 1, AccessHash: 10}, nil
	}
	confirmed := false
	server.confirm = func(*tg.PhoneConfirmCallRequest) (tg.PhoneCallClass, error) {
		confirmed = true
		return nil, errors.New("confirm failed")
	}

	// The answer is used, and the failure that follows it ends the call on the server.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Request(ctx, &tg.InputUser{UserID: 700000001})
	if err == nil || !confirmed {
		t.Fatalf("confirmed=%v, err %v", confirmed, err)
	}
	if ids := server.ended(); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("discarded %v", ids)
	}
}

func TestRequestEndsACallThatFailsAfterTheAnswer(t *testing.T) {
	server := &fakeServer{}
	c := newTestClient(server)
	answered := make([]byte, keySize)
	answered[0] = 0x40
	server.request = func() (tg.PhoneCallClass, error) {
		return &tg.PhoneCallWaiting{ID: 1, AccessHash: 10}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	server.confirm = func(*tg.PhoneConfirmCallRequest) (tg.PhoneCallClass, error) {
		cancel() // The caller gives up while the answered call is being confirmed.
		return nil, context.Canceled
	}
	go func() {
		for c.inputID() != 1 {
			time.Sleep(time.Millisecond)
		}
		_ = c.Handle(context.Background(), &tg.UpdatePhoneCall{PhoneCall: &tg.PhoneCallAccepted{ID: 1, AccessHash: 10, GB: answered}})
	}()
	if _, err := c.Request(ctx, &tg.InputUser{UserID: 700000001}); err == nil {
		t.Fatal("want an error")
	}
	if ids := server.ended(); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("discarded %v", ids)
	}
}

// inputID is the active call's ID, zero while there is none.
func (c *Client) inputID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.call == nil {
		return 0
	}
	return c.call.input.ID
}

func TestAcceptEndsTheCallOnEveryFailure(t *testing.T) {
	gA := make([]byte, keySize)
	gA[0] = 0x40
	hash := sha256.Sum256(gA)
	for name, test := range map[string]func(c *Client, cancel func()) error{
		"accept refused": func(*Client, func()) error { return errors.New("refused") },
		"gave up before confirmation": func(_ *Client, cancel func()) error {
			cancel()
			return nil
		},
		"wrong commitment": func(c *Client, _ func()) error {
			return c.Handle(context.Background(), &tg.UpdatePhoneCall{PhoneCall: &tg.PhoneCall{ID: 1, GAOrB: make([]byte, keySize)}})
		},
		"wrong fingerprint": func(c *Client, _ func()) error {
			return c.Handle(context.Background(), &tg.UpdatePhoneCall{PhoneCall: &tg.PhoneCall{ID: 1, GAOrB: gA, KeyFingerprint: 1}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := &fakeServer{}
			c := newTestClient(server)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server.accept = func() error { return test(c, cancel) }
			in := &IncomingCall{client: c, req: &tg.PhoneCallRequested{ID: 1, AccessHash: 10, GAHash: hash[:]}}
			if _, err := in.Accept(ctx); err == nil {
				t.Fatal("want an error")
			}
			if ids := server.ended(); len(ids) != 1 || ids[0] != 1 {
				t.Fatalf("discarded %v", ids)
			}
		})
	}
}

func TestPeerHangUpClosesTheConnection(t *testing.T) {
	c := newTestClient(&fakeServer{})
	cl := newCallState(true)
	cl.input = tg.InputPhoneCall{ID: 1}
	cl.conn = newConn(true, c.log)
	c.setActive(cl)

	// The connection remembers why, also for a listener registered afterwards.
	update(t, c, &tg.PhoneCallDiscarded{ID: 1, Reason: &tg.PhoneCallDiscardReasonHangup{}})
	lost := false
	cl.conn.OnDisconnected(func() { lost = true })
	var ended *DiscardedError
	if !lost || !errors.As(cl.conn.PeerDiscarded(), &ended) || ended.Reason != DiscardHangup {
		t.Fatalf("lost=%v, reason %v", lost, cl.conn.PeerDiscarded())
	}
}

func TestConnDiscardEndsItsOwnCallOnly(t *testing.T) {
	// The connection's call has been replaced by another one.
	server := &fakeServer{}
	c := newTestClient(server)
	first := newCallState(true)
	first.input = tg.InputPhoneCall{ID: 1}
	c.setActive(first)
	conn := newConn(true, c.log)
	conn.discard = func(ctx context.Context, reason DiscardReason) error { return c.end(ctx, first, reason) }
	second := newCallState(true)
	second.input = tg.InputPhoneCall{ID: 2}
	c.setActive(second)

	if err := conn.Discard(context.Background(), DiscardHangup); err != nil {
		t.Fatal(err)
	}
	if ids := server.ended(); len(ids) != 1 || ids[0] != 1 || c.inputID() != 2 {
		t.Fatalf("discarded %v, active %d", ids, c.inputID())
	}
}

func TestHangUpBeforeTheConnectionExists(t *testing.T) {
	// The callee hangs up while the answered call is being confirmed.
	server := &fakeServer{}
	c := newTestClient(server)
	answered := make([]byte, keySize)
	answered[0] = 0x40
	server.request = func() (tg.PhoneCallClass, error) {
		update(t, c, &tg.PhoneCallAccepted{ID: 1, AccessHash: 10, GB: answered})
		return &tg.PhoneCallWaiting{ID: 1, AccessHash: 10}, nil
	}
	server.confirm = func(*tg.PhoneConfirmCallRequest) (tg.PhoneCallClass, error) {
		update(t, c, &tg.PhoneCallDiscarded{ID: 1, Reason: &tg.PhoneCallDiscardReasonHangup{}})
		return &tg.PhoneCall{ID: 1, AccessHash: 10}, nil
	}

	_, err := c.Request(context.Background(), &tg.InputUser{UserID: 700000001})
	var ended *DiscardedError
	if !errors.As(err, &ended) || ended.Reason != DiscardHangup {
		t.Fatalf("err %v", err)
	}
	if ids := server.ended(); len(ids) != 0 || c.inputID() != 0 {
		t.Fatalf("discarded %v, active %d", ids, c.inputID())
	}
}

func TestDiscardWakesACallBeingSetUp(t *testing.T) {
	// The other side's next step never comes, and the caller set no deadline.
	hash := make([]byte, 32)
	for name, start := range map[string]func(c *Client, server *fakeServer, waiting chan struct{}) error{
		"answering": func(c *Client, server *fakeServer, waiting chan struct{}) error {
			server.accept = func() error { close(waiting); return nil }
			in := &IncomingCall{client: c, req: &tg.PhoneCallRequested{ID: 1, AccessHash: 10, GAHash: hash}}
			_, err := in.Accept(context.Background())
			return err
		},
		"calling": func(c *Client, server *fakeServer, waiting chan struct{}) error {
			server.request = func() (tg.PhoneCallClass, error) {
				close(waiting)
				return &tg.PhoneCallWaiting{ID: 1, AccessHash: 10}, nil
			}
			_, err := c.Request(context.Background(), &tg.InputUser{UserID: 700000001})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := &fakeServer{}
			c := newTestClient(server)
			waiting, done := make(chan struct{}), make(chan error, 1)
			go func() { done <- start(c, server, waiting) }()
			<-waiting
			if err := c.Discard(context.Background(), DiscardDisconnect); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, ErrEnded) {
					t.Fatalf("err %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still waiting for a call that has ended")
			}
		})
	}
}

func TestSignalingBeforeTheTransportIsLeftToAResend(t *testing.T) {
	// The peer's first message overtakes the setup of the transport.
	server := &fakeServer{}
	c := newTestClient(server)
	key := bytes.Repeat([]byte{7}, keySize)
	cl := newCallState(false)
	cl.input = tg.InputPhoneCall{ID: 1}
	c.setActive(cl)
	packet, err := newSignalingEncryption(key, true).encryptMessage([]byte(`{"@type":"InitialSetup"}`))
	if err != nil {
		t.Fatal(err)
	}

	// It is dropped without an acknowledgement, which would keep the peer from sending it again.
	if err := c.HandleSignalingData(context.Background(), &tg.UpdatePhoneCallSignalingData{PhoneCallID: 1, Data: packet}); err != nil {
		t.Fatal(err)
	}
	if len(server.signaled) != 0 {
		t.Fatal("a message nobody handled was acknowledged")
	}
}
