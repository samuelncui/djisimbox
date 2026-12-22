package tgcalls

import (
	"context"
	"fmt"
	"io"
	"math/big"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"github.com/gotd/log"

	"github.com/gotd/td/tg"
)

// Client places and answers Telegram 1:1 phone calls. It manages a single
// active call at a time and routes the relevant updates into it.
//
// Wire it to the update dispatcher with Register (or forward updates manually
// via Handle and HandleSignalingData).
type Client struct {
	api  *tg.Client
	log  log.Helper
	rand io.Reader

	onIncoming func(*IncomingCall)

	mu   sync.Mutex
	call *call // current call, if any
}

// call holds the mutable state of a single in-progress call.
type call struct {
	dh       *dhConfig
	secret   *big.Int
	gAHash   []byte
	input    tg.InputPhoneCall
	sig      *signalingEncryption
	conn     *Conn
	isCaller bool

	accepted  chan *tg.PhoneCallAccepted
	confirmed chan *tg.PhoneCall
	discarded chan *tg.PhoneCallDiscarded
	// ended is closed when this side ends the call, so that nobody waits on it any longer.
	ended   chan struct{}
	endOnce sync.Once
	// early holds the updates that arrived while the call's ID was still unknown.
	early []tg.PhoneCallClass
}

// ErrEnded means Client.Discard ended the call while it was still being set up.
var ErrEnded = errors.New("call ended during its setup")

// ErrNotPlaced marks a failure before the server had taken an outgoing call, so nobody was rung.
var ErrNotPlaced = errors.New("call not placed")

// NewClient returns a Client bound to the given invoker.
func NewClient(api *tg.Client, opts Options) *Client {
	opts.setDefaults()
	return &Client{
		api:  api,
		log:  log.For(opts.Logger),
		rand: opts.Random,
	}
}

// OnIncoming registers a callback invoked when a peer requests a call.
func (c *Client) OnIncoming(fn func(*IncomingCall)) { c.onIncoming = fn }

// Register installs the call update handlers on the dispatcher.
func (c *Client) Register(d tg.UpdateDispatcher) {
	d.OnPhoneCall(func(ctx context.Context, _ tg.Entities, u *tg.UpdatePhoneCall) error {
		return c.Handle(ctx, u)
	})
	d.OnPhoneCallSignalingData(func(ctx context.Context, _ tg.Entities, u *tg.UpdatePhoneCallSignalingData) error {
		return c.HandleSignalingData(ctx, u)
	})
}

// Handle routes an updatePhoneCall into the active call.
func (c *Client) Handle(ctx context.Context, u *tg.UpdatePhoneCall) error {
	switch p := u.PhoneCall.(type) {
	case *tg.PhoneCallRequested:
		if c.onIncoming != nil {
			c.onIncoming(&IncomingCall{client: c, req: p})
		}
	case *tg.PhoneCallAccepted, *tg.PhoneCall, *tg.PhoneCallDiscarded:
		c.route(u.PhoneCall)
	case *tg.PhoneCallWaiting:
		c.log.Debug(ctx, "Call waiting", log.Int64("id", p.ID))
	default:
		c.log.Debug(ctx, "Unhandled phone call update", log.String("type", u.PhoneCall.TypeName()))
	}
	return nil
}

// HandleSignalingData decrypts an incoming signaling packet and feeds it to the
// active call's media connection, then acknowledges it.
func (c *Client) HandleSignalingData(ctx context.Context, u *tg.UpdatePhoneCallSignalingData) error {
	// Take the call's parts under the lock that guards them; another call's data is dropped.
	c.mu.Lock()
	cl := c.call
	matches := cl != nil && cl.sig != nil && cl.conn != nil && cl.input.ID == u.PhoneCallID
	var sig *signalingEncryption
	var conn *Conn
	if matches {
		sig, conn = cl.sig, cl.conn
	}
	c.mu.Unlock()
	if !matches {
		c.log.Debug(ctx, "Dropping signaling data: no matching call")
		return nil
	}

	// Feed the messages to the transport and acknowledge them.
	msgs, err := sig.decryptMessages(u.Data)
	if err != nil {
		c.log.Debug(ctx, "Drop signaling", log.Error(err))
		return nil
	}
	for _, plain := range msgs {
		if err := conn.onSignal(plain); err != nil {
			c.log.Warn(ctx, "Handle signaling", log.Error(err))
		}
	}
	c.flushAcks(ctx, cl)
	return nil
}

// route hands an update to the active call when it is about that call. An outgoing
// call learns its ID only from phone.requestCall's result, so what arrives before
// that is kept until setInput names the call.
func (c *Client) route(update tg.PhoneCallClass) {
	// Deliver under lock, so startCall sees either the hang-up or no connection yet.
	c.mu.Lock()
	var conn *Conn
	var ended error
	switch cl := c.call; {
	case cl == nil:
	case cl.input.ID == 0:
		cl.early = append(cl.early, update)
	default:
		conn, ended = cl.take(update)
	}
	c.mu.Unlock()

	// Closing blocks until the transport stops, so it happens outside the lock.
	if conn != nil {
		conn.endByPeer(ended)
	}
}

// take delivers an update about this call, ignoring other calls'. When the update
// ends a call that has a connection, it returns the connection and why. The caller
// holds Client.mu.
func (cl *call) take(update tg.PhoneCallClass) (*Conn, error) {
	if update.GetID() != cl.input.ID {
		return nil, nil
	}
	switch p := update.(type) {
	case *tg.PhoneCallAccepted:
		trySend(cl.accepted, p)
	case *tg.PhoneCall:
		trySend(cl.confirmed, p)
	case *tg.PhoneCallDiscarded:
		trySend(cl.discarded, p)
		return cl.conn, discardedError(p)
	}
	return nil, nil
}

func (c *Client) flushAcks(ctx context.Context, cl *call) {
	seqs := cl.sig.drainAcks()
	if len(seqs) == 0 {
		return
	}
	ct, err := cl.sig.encryptAcks(seqs)
	if err != nil || ct == nil {
		return
	}
	if _, err := c.api.PhoneSendSignalingData(ctx, &tg.PhoneSendSignalingDataRequest{
		Peer: c.inputOf(cl),
		Data: ct,
	}); err != nil {
		c.log.Debug(ctx, "Send acks", log.Error(err))
	}
}

// inputOf returns the call's input peer under lock.
func (c *Client) inputOf(cl *call) tg.InputPhoneCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cl.input
}

// Request places an outgoing call to user. It performs the DH exchange and
// returns the media connection once the signaling handshake completes; the
// connection becomes usable when its OnConnected callback fires.
func (c *Client) Request(ctx context.Context, user tg.InputUserClass) (_ *Conn, err error) {
	dh, serverRandom, err := getDHConfig(ctx, c.api)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotPlaced, err)
	}
	a, gAInt, err := dh.randomExp(c.rand, serverRandom)
	if err != nil {
		return nil, err
	}
	gA := pad(gAInt)
	hash := gAHash(gA)

	cl := newCallState(true)
	cl.dh = dh
	cl.secret = a
	cl.gAHash = hash
	c.setActive(cl)

	res, err := c.api.PhoneRequestCall(ctx, &tg.PhoneRequestCallRequest{
		UserID:   user,
		RandomID: int(randInt32()),
		GAHash:   hash,
		Protocol: callProtocol(),
	})
	if err != nil {
		c.clearActive(cl)
		return nil, fmt.Errorf("%w: %w", ErrNotPlaced, err)
	}
	waiting, ok := res.PhoneCall.(*tg.PhoneCallWaiting)
	if !ok {
		c.clearActive(cl)
		return nil, errors.Errorf("unexpected request-call response %T", res.PhoneCall)
	}
	c.setInput(cl, tg.InputPhoneCall{ID: waiting.ID, AccessHash: waiting.AccessHash})

	// From here on the call exists on the server: every failure ends it there.
	reason := DiscardDisconnect
	defer func() {
		if err != nil {
			c.abandon(ctx, cl, reason, err)
		}
	}()

	var accepted *tg.PhoneCallAccepted
	select {
	case accepted = <-cl.accepted:
	case d := <-cl.discarded:
		return nil, discardedError(d)
	case <-cl.ended:
		return nil, ErrEnded
	case <-ctx.Done():
		// Withdraw the ringing call; otherwise the callee keeps ringing until the server times out.
		reason = DiscardMissed
		return nil, ctx.Err()
	}

	key, fingerprint, err := dh.computeKey(accepted.GB, a)
	if err != nil {
		return nil, err
	}
	c.setInput(cl, tg.InputPhoneCall{ID: accepted.ID, AccessHash: accepted.AccessHash})

	confirm, err := c.api.PhoneConfirmCall(ctx, &tg.PhoneConfirmCallRequest{
		Peer:           cl.input,
		GA:             gA,
		KeyFingerprint: fingerprint,
		Protocol:       callProtocol(),
	})
	if err != nil {
		return nil, errors.Wrap(err, "confirm call")
	}
	obj, ok := confirm.PhoneCall.(*tg.PhoneCall)
	if !ok {
		return nil, errors.Errorf("unexpected confirm-call response %T", confirm.PhoneCall)
	}

	return c.startCall(cl, key, obj.Connections)
}

// startCall sets up the media connection and signaling, opens the transport and
// starts the handshake.
func (c *Client) startCall(cl *call, key []byte, conns []tg.PhoneConnectionClass) (*Conn, error) {
	ctx := context.Background()
	conn := newConn(cl.isCaller, c.log)
	sig := newSignalingEncryption(key, cl.isCaller)

	conn.emit = func(payload []byte) {
		ct, err := sig.encryptMessage(payload)
		if err != nil {
			c.log.Warn(ctx, "Encrypt signaling", log.Error(err))
			return
		}
		c.mu.Lock()
		input := cl.input
		c.mu.Unlock()
		if _, err := c.api.PhoneSendSignalingData(conn.signaling, &tg.PhoneSendSignalingDataRequest{
			Peer: input,
			Data: ct,
		}); err != nil && conn.signaling.Err() == nil {
			c.log.Warn(ctx, "Send signaling", log.Error(err))
		}
	}

	conn.discard = func(ctx context.Context, reason DiscardReason) error { return c.end(ctx, cl, reason) }

	// Build the transport before anyone else can see it. Signaling that arrives earlier is dropped without an
	// acknowledgement, so the peer sends it again.
	if err := conn.open(conns); err != nil {
		_ = conn.Close()
		return nil, errors.Wrap(err, "open transport")
	}
	c.mu.Lock()
	cl.conn = conn
	cl.sig = sig
	c.mu.Unlock()

	// A hang-up that arrived before there was a connection to close ends the call here.
	select {
	case d := <-cl.discarded:
		return nil, discardedError(d)
	case <-cl.ended:
		return nil, ErrEnded
	default:
	}

	if err := conn.start(); err != nil {
		return nil, errors.Wrap(err, "start transport")
	}
	return conn, nil
}

// Discard ends the active call with the given reason.
func (c *Client) Discard(ctx context.Context, reason DiscardReason) error {
	c.mu.Lock()
	cl := c.call
	c.mu.Unlock()
	if cl == nil {
		return nil
	}
	return c.end(ctx, cl, reason)
}

// end discards cl on the server and releases it. It touches no other call.
func (c *Client) end(ctx context.Context, cl *call, reason DiscardReason) error {
	// Free the active slot first, so no further update reaches the call, and wake whoever waits on it.
	cl.endOnce.Do(func() { close(cl.ended) })
	c.mu.Lock()
	if c.call == cl {
		c.call = nil
	}
	input, conn := cl.input, cl.conn
	c.mu.Unlock()

	var firstErr error
	if input.ID != 0 {
		firstErr = c.discard(ctx, input, reason)
	}
	if conn != nil {
		if err := conn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// discardTimeout bounds ending a call on the server.
const discardTimeout = 10 * time.Second

// discard ends a call on the server. The context is detached from the caller's,
// because a call is often ended exactly when that one is canceled.
func (c *Client) discard(ctx context.Context, input tg.InputPhoneCall, reason DiscardReason) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	if _, err := c.api.PhoneDiscardCall(ctx, &tg.PhoneDiscardCallRequest{Peer: input, Reason: reason.tl()}); err != nil {
		return errors.Wrap(err, "discard call")
	}
	return nil
}

// abandon releases a call that failed to connect and ends it on the server, unless
// the failure says the server has already ended it.
func (c *Client) abandon(ctx context.Context, cl *call, reason DiscardReason, cause error) {
	var ended *DiscardedError
	if errors.As(cause, &ended) {
		c.clearActive(cl)
		return
	}
	if err := c.end(ctx, cl, reason); err != nil {
		c.log.Warn(ctx, "Discard failed call", log.Error(err))
	}
}

func (c *Client) setActive(cl *call) {
	c.mu.Lock()
	c.call = cl
	c.mu.Unlock()
}

func (c *Client) clearActive(cl *call) {
	c.mu.Lock()
	if c.call == cl {
		c.call = nil
	}
	conn := cl.conn
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// setInput names the call and delivers the updates that were waiting for its ID.
func (c *Client) setInput(cl *call, in tg.InputPhoneCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cl.input = in
	for _, update := range cl.early {
		cl.take(update) // There is no connection to close before the ID is known.
	}
	cl.early = nil
}

func newCallState(isCaller bool) *call {
	return &call{
		isCaller:  isCaller,
		accepted:  make(chan *tg.PhoneCallAccepted, 1),
		confirmed: make(chan *tg.PhoneCall, 1),
		discarded: make(chan *tg.PhoneCallDiscarded, 1),
		ended:     make(chan struct{}),
	}
}

func trySend[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}
