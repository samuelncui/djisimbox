package tgcalls

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-faster/errors"
	pion "github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/transport/v4"
	"github.com/pion/webrtc/v4"

	"github.com/gotd/log"

	"github.com/gotd/td/tg"
)

// Conn is the media transport of an established call. It bridges the Telegram
// signaling channel to a pion/webrtc ICE/DTLS/SRTP connection.
//
// Calls carry audio only: outgoing Opus is written to AudioTrack and incoming
// media is delivered to the OnTrack callback.
type Conn struct {
	log        log.Helper
	isOutgoing bool

	// emit sends an encoded JSON signaling message to the peer.
	emit func(payload []byte)

	// discard ends the call this connection belongs to.
	discard func(context.Context, DiscardReason) error

	// net, when set, routes ICE/DTLS over a custom transport instead of the
	// host network and disables the public STUN fallback. Used by tests to run
	// a full handshake over a pion virtual network; nil in production.
	net transport.Net

	api      *webrtc.API
	gatherer *webrtc.ICEGatherer
	ice      *webrtc.ICETransport
	dtls     *webrtc.DTLSTransport

	audioTrack *webrtc.TrackLocalStaticRTP
	audioSSRC  uint32

	// closeTimeout bounds stopping DTLS and SRTP; tests shorten it.
	closeTimeout time.Duration
	// signaling ends when the connection closes, and with it the requests emit makes.
	signaling     context.Context
	stopSignaling context.CancelFunc

	mu              sync.Mutex
	neg             *contentNegotiation
	remoteReady     bool
	dtlsStarted     bool
	sendCreated     bool
	recvCreated     bool
	emitted         int
	pendingRemote   []candidateDescription
	pendingOffers   []*negotiateChannelsMessage
	iceConnected    bool
	dtlsConnected   bool
	firedConnect    bool
	firedDisconnect bool
	peerDiscarded   error
	state           string

	onConnected    func()
	onDisconnected func()
	onStateChange  func(state string)
	onTrack        func(*webrtc.TrackRemote, *webrtc.RTPReceiver)
}

func newConn(isOutgoing bool, logger log.Helper) *Conn {
	c := &Conn{isOutgoing: isOutgoing, log: logger, closeTimeout: 5 * time.Second}
	c.signaling, c.stopSignaling = context.WithCancel(context.Background())
	return c
}

// AudioTrack returns the local audio track; write Opus RTP packets to it.
func (c *Conn) AudioTrack() *webrtc.TrackLocalStaticRTP { return c.audioTrack }

// AudioSSRC returns the SSRC chosen for the local audio track.
func (c *Conn) AudioSSRC() uint32 { return c.audioSSRC }

// OnTrack registers a callback invoked for each remote media track.
func (c *Conn) OnTrack(fn func(*webrtc.TrackRemote, *webrtc.RTPReceiver)) { c.onTrack = fn }

// OnConnected registers a callback invoked once the call's media transport is
// connected. If the connection is already up, fn is called immediately.
func (c *Conn) OnConnected(fn func()) {
	c.mu.Lock()
	c.onConnected = fn
	already := c.firedConnect
	c.mu.Unlock()
	if already && fn != nil {
		fn()
	}
}

// OnDisconnected registers a callback invoked when the transport is lost. If it
// is already lost, fn is called immediately.
func (c *Conn) OnDisconnected(fn func()) {
	c.mu.Lock()
	c.onDisconnected = fn
	already := c.firedDisconnect
	c.mu.Unlock()
	if already && fn != nil {
		fn()
	}
}

// Discard ends this connection's call on the server and closes it. It touches no
// other call.
func (c *Conn) Discard(ctx context.Context, reason DiscardReason) error {
	return c.discard(ctx, reason)
}

// PeerDiscarded reports, as a *DiscardedError, why the other side or the server
// ended the call; nil while neither has.
func (c *Conn) PeerDiscarded() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peerDiscarded
}

// endByPeer closes a connection whose call the other side or the server ended.
func (c *Conn) endByPeer(reason error) {
	c.mu.Lock()
	c.peerDiscarded = reason
	c.mu.Unlock()
	c.fireDisconnected()
	_ = c.Close()
}

// OnStateChange registers a callback invoked on aggregate state changes.
func (c *Conn) OnStateChange(fn func(state string)) {
	c.mu.Lock()
	c.onStateChange = fn
	c.mu.Unlock()
}

// Route reports the media's network path as the selected ICE candidate types,
// local/remote (host, srflx, prflx or relay), and the latest round-trip time
// measured on it; ok is false while no pair is selected.
func (c *Conn) Route() (path string, rtt time.Duration, ok bool) {
	if c.ice == nil {
		return "", 0, false
	}
	pair, err := c.ice.GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return "", 0, false
	}
	stats, _ := c.ice.GetSelectedCandidatePairStats()
	return pair.Local.Typ.String() + "/" + pair.Remote.Typ.String(),
		time.Duration(stats.CurrentRoundTripTime * float64(time.Second)), true
}

// State returns the current aggregate connection state.
func (c *Conn) State() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == "" {
		return "new"
	}
	return c.state
}

// open builds the pion transport stack from the call's reflector endpoints and
// starts ICE candidate gathering.
func (c *Conn) open(conns []tg.PhoneConnectionClass) error {
	me, err := buildMediaEngine()
	if err != nil {
		return err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(me, ir); err != nil {
		return errors.Wrap(err, "register interceptors")
	}

	se := buildSettingEngine()
	servers := iceServers(conns)
	if c.net != nil {
		// Test transport: route over the virtual network and gather only its
		// host candidates (no reachable STUN).
		se.SetNet(c.net)
		servers = nil
	}

	c.api = webrtc.NewAPI(
		webrtc.WithMediaEngine(me),
		webrtc.WithInterceptorRegistry(ir),
		webrtc.WithSettingEngine(se),
	)

	c.gatherer, err = c.api.NewICEGatherer(webrtc.ICEGatherOptions{ICEServers: servers})
	if err != nil {
		return errors.Wrap(err, "new ice gatherer")
	}
	c.ice = c.api.NewICETransport(c.gatherer)

	sk, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return errors.Wrap(err, "generate key")
	}
	cert, err := webrtc.GenerateCertificate(sk)
	if err != nil {
		return errors.Wrap(err, "generate certificate")
	}
	c.dtls, err = c.api.NewDTLSTransport(c.ice, []webrtc.Certificate{*cert})
	if err != nil {
		return errors.Wrap(err, "new dtls transport")
	}

	c.gatherer.OnLocalCandidate(func(cand *webrtc.ICECandidate) {
		if cand == nil {
			return // Gathering complete.
		}
		c.sendCandidate(cand)
	})
	c.ice.OnConnectionStateChange(func(s webrtc.ICETransportState) {
		c.log.Debug(context.Background(), "ICE state", log.Stringer("state", s))
		c.mu.Lock()
		c.iceConnected = s == webrtc.ICETransportStateConnected || s == webrtc.ICETransportStateCompleted
		c.mu.Unlock()
		c.updateState()
		if s == webrtc.ICETransportStateFailed || s == webrtc.ICETransportStateClosed {
			c.fireDisconnected()
		}
	})
	c.dtls.OnStateChange(func(s webrtc.DTLSTransportState) {
		c.log.Debug(context.Background(), "DTLS state", log.Stringer("state", s))
		c.mu.Lock()
		c.dtlsConnected = s == webrtc.DTLSTransportStateConnected
		c.mu.Unlock()
		c.updateState()
		if s == webrtc.DTLSTransportStateFailed || s == webrtc.DTLSTransportStateClosed {
			c.fireDisconnected()
		}
	})

	c.neg = newContentNegotiation(c.isOutgoing)
	c.addTrack()

	if err := c.gatherer.Gather(); err != nil {
		return errors.Wrap(err, "gather")
	}
	return nil
}

func (c *Conn) addTrack() {
	c.audioSSRC = randomSSRC()
	c.audioTrack, _ = webrtc.NewTrackLocalStaticRTP(audioCodec(), "audio", "gotd-audio")
}

// start begins the handshake. The caller (offerer) sends the first
// InitialSetup; the callee waits for the peer's.
func (c *Conn) start() error {
	if c.isOutgoing {
		return c.sendInitialSetup("actpass")
	}
	return nil
}

func (c *Conn) sendInitialSetup(setup string) error {
	iceParams, err := c.gatherer.GetLocalParameters()
	if err != nil {
		return errors.Wrap(err, "local ice params")
	}
	dtlsParams, err := c.dtls.GetLocalParameters()
	if err != nil {
		return errors.Wrap(err, "local dtls params")
	}
	var fps []sigFingerprint
	if len(dtlsParams.Fingerprints) > 0 {
		fps = append(fps, sigFingerprint{
			Hash:        dtlsParams.Fingerprints[0].Algorithm,
			Fingerprint: dtlsParams.Fingerprints[0].Value,
			Setup:       setup,
		})
	}
	c.emitJSON(initialSetupMessage{
		Type:         typeInitialSetup,
		Ufrag:        iceParams.UsernameFragment,
		Pwd:          iceParams.Password,
		Fingerprints: fps,
	})
	return nil
}

// onSignal dispatches a decrypted JSON control message.
func (c *Conn) onSignal(data []byte) error {
	typ, err := signalingType(data)
	if err != nil {
		return err
	}
	c.log.Debug(context.Background(), "Signal in", log.String("type", typ))
	switch typ {
	case typeInitialSetup:
		return c.handleInitialSetup(data)
	case typeCandidates:
		return c.handleCandidates(data)
	case typeNegotiateChannels:
		return c.handleNegotiate(data)
	case typeMediaState:
		return nil
	default:
		c.log.Debug(context.Background(), "Ignoring signaling type", log.String("type", typ))
		return nil
	}
}

func (c *Conn) handleInitialSetup(data []byte) error {
	var msg initialSetupMessage
	if err := jsonUnmarshal(data, &msg); err != nil {
		return errors.Wrap(err, "decode InitialSetup")
	}

	c.mu.Lock()
	if c.remoteReady {
		c.mu.Unlock()
		return nil
	}
	c.remoteReady = true
	pending := c.pendingRemote
	c.pendingRemote = nil
	c.mu.Unlock()
	for _, ic := range pending {
		c.addRemoteCandidate(ic)
	}

	// pion's DTLSTransport.Start takes the remote peer's parameters and derives
	// our own role as the inverse, so we pass the peer's role here.
	remoteRole := remoteDTLSRole(peerSetup(&msg), c.isOutgoing)
	iceRole := webrtc.ICERoleControlled
	if c.isOutgoing {
		iceRole = webrtc.ICERoleControlling
	}
	remoteICE := webrtc.ICEParameters{UsernameFragment: msg.Ufrag, Password: msg.Pwd}
	var fps []webrtc.DTLSFingerprint
	if len(msg.Fingerprints) > 0 {
		fps = append(fps, webrtc.DTLSFingerprint{
			Algorithm: msg.Fingerprints[0].Hash,
			Value:     msg.Fingerprints[0].Fingerprint,
		})
	}

	go func() {
		if err := c.ice.Start(c.gatherer, remoteICE, &iceRole); err != nil {
			c.log.Warn(context.Background(), "ICE start", log.Error(err))
			return
		}
		if err := c.dtls.Start(webrtc.DTLSParameters{Role: remoteRole, Fingerprints: fps}); err != nil {
			c.log.Warn(context.Background(), "DTLS start", log.Error(err))
			return
		}
		c.onDTLSStarted()
	}()

	if !c.isOutgoing {
		return c.sendInitialSetup("passive")
	}
	return nil
}

func (c *Conn) onDTLSStarted() {
	// Take the offers that came before the transport was up.
	c.mu.Lock()
	c.dtlsStarted = true
	offers := c.pendingOffers
	c.pendingOffers = nil
	c.mu.Unlock()
	for _, msg := range offers {
		c.negotiate(msg)
	}

	// Offer our own audio, unless that went out with an answer.
	c.mu.Lock()
	offer := c.neg.proposeChannels(c.audioSSRC)
	c.mu.Unlock()
	if offer != nil {
		c.emitJSON(offer)
	}
}

func (c *Conn) handleCandidates(data []byte) error {
	var msg candidatesMessage
	if err := jsonUnmarshal(data, &msg); err != nil {
		return errors.Wrap(err, "decode Candidates")
	}
	c.mu.Lock()
	ready := c.remoteReady
	if !ready {
		c.pendingRemote = append(c.pendingRemote, msg.Candidates...)
	}
	c.mu.Unlock()
	if !ready {
		return nil
	}
	for _, ic := range msg.Candidates {
		c.addRemoteCandidate(ic)
	}
	return nil
}

// addRemoteCandidate parses and adds an SDP candidate line. The caller must not hold c.mu:
// pion waits here for a transport being closed, whose state callback takes c.mu.
func (c *Conn) addRemoteCandidate(ic candidateDescription) {
	// Telegram advertises relay candidates as "reflector-<id>-<tag>.reflector"
	// hostnames served by its custom reflector protocol (tgcalls ReflectorPort),
	// which is not RFC TURN and which pion cannot use. Skip any non-IP candidate
	// quietly; connectivity then relies on the direct host/srflx candidates.
	if addr := candidateAddress(ic.SdpString); addr != "" && net.ParseIP(addr) == nil {
		c.log.Debug(context.Background(), "Skipping non-IP relay (reflector) candidate", log.String("address", addr))
		return
	}
	cand, err := parseCandidate(ic.SdpString)
	if err != nil {
		c.log.Debug(context.Background(), "Skip remote candidate", log.Error(err))
		return
	}
	if err := c.ice.AddRemoteCandidate(cand); err != nil {
		c.log.Debug(context.Background(), "Add remote candidate", log.Error(err))
	}
}

// candidateAddress returns the connection-address field of an SDP candidate
// line, or "" if it cannot be located.
func candidateAddress(line string) string {
	s := strings.TrimPrefix(strings.TrimSpace(line), "a=")
	s = strings.TrimPrefix(s, "candidate:")
	// foundation component transport priority address port typ ...
	if f := strings.Fields(s); len(f) >= 5 {
		return f[4]
	}
	return ""
}

func (c *Conn) handleNegotiate(data []byte) error {
	var msg negotiateChannelsMessage
	if err := jsonUnmarshal(data, &msg); err != nil {
		return errors.Wrap(err, "decode NegotiateChannels")
	}
	c.mu.Lock()
	ready := c.dtlsStarted
	if !ready {
		c.pendingOffers = append(c.pendingOffers, &msg)
	}
	c.mu.Unlock()
	if ready {
		c.negotiate(&msg)
	}
	return nil
}

// negotiate applies a peer's offer or answer; the transport must be up. The peer sends audio
// as soon as it has our answer, so the receiver comes first: a packet of a stream without
// one stops pion from reading any more audio, and from closing the transport.
func (c *Conn) negotiate(msg *negotiateChannelsMessage) {
	c.mu.Lock()
	answer := c.neg.applyRemoteChannels(msg)
	// A callee that dropped its offer in a race offers again after answering.
	offer := c.neg.proposeChannels(c.audioSSRC)
	c.mu.Unlock()
	c.createChannels()
	if answer != nil {
		c.emitJSON(answer)
	}
	if offer != nil {
		c.emitJSON(offer)
	}
}

// createChannels wires up the RTP receiver once we accepted the peer's offer, and the
// sender once the peer answered ours.
func (c *Conn) createChannels() {
	c.mu.Lock()
	send := c.neg.answered && !c.sendCreated
	recv := c.neg.incoming && !c.recvCreated
	c.sendCreated = c.sendCreated || send
	c.recvCreated = c.recvCreated || recv
	peerAudio := c.neg.peerAudioSSRC()
	c.mu.Unlock()

	if recv {
		c.recvTrack(webrtc.RTPCodecTypeAudio, peerAudio)
	}
	if send {
		c.sendTrack(c.audioTrack, c.audioSSRC, 111)
		c.sendMediaState()
	}
}

func (c *Conn) sendTrack(track *webrtc.TrackLocalStaticRTP, ssrc uint32, pt webrtc.PayloadType) {
	sender, err := c.api.NewRTPSender(track, c.dtls)
	if err != nil {
		c.log.Warn(context.Background(), "New RTP sender", log.Error(err))
		return
	}
	if err := sender.Send(webrtc.RTPSendParameters{
		Encodings: []webrtc.RTPEncodingParameters{{
			RTPCodingParameters: webrtc.RTPCodingParameters{SSRC: webrtc.SSRC(ssrc), PayloadType: pt},
		}},
	}); err != nil {
		c.log.Warn(context.Background(), "RTP sender send", log.Error(err))
		return
	}
	go drainSenderRTCP(sender)
}

func (c *Conn) recvTrack(kind webrtc.RTPCodecType, ssrc uint32) {
	if ssrc == 0 {
		return
	}
	receiver, err := c.api.NewRTPReceiver(kind, c.dtls)
	if err != nil {
		c.log.Warn(context.Background(), "New RTP receiver", log.Error(err))
		return
	}
	if err := receiver.Receive(webrtc.RTPReceiveParameters{
		Encodings: []webrtc.RTPDecodingParameters{{
			RTPCodingParameters: webrtc.RTPCodingParameters{SSRC: webrtc.SSRC(ssrc)},
		}},
	}); err != nil {
		c.log.Warn(context.Background(), "RTP receiver receive", log.Error(err))
		return
	}
	go drainReceiverRTCP(receiver)
	if c.onTrack != nil {
		c.onTrack(receiver.Track(), receiver)
	}
}

func (c *Conn) sendMediaState() {
	c.emitJSON(mediaStateMessage{
		Type:            typeMediaState,
		VideoState:      "inactive",
		ScreencastState: "inactive",
	})
}

func (c *Conn) sendCandidate(cand *webrtc.ICECandidate) {
	line := cand.ToJSON().Candidate
	if line == "" {
		return
	}
	c.emitJSON(candidatesMessage{
		Type:       typeCandidates,
		Candidates: []candidateDescription{{SdpString: line}},
	})
}

// maxSignalingMessages bounds what one call may send. A normal call needs a few
// dozen messages; a runaway exchange would otherwise flood Telegram's API.
const maxSignalingMessages = 200

func (c *Conn) emitJSON(v any) {
	data, err := jsonMarshal(v)
	if err != nil {
		c.log.Warn(context.Background(), "Encode signaling", log.Error(err))
		return
	}
	c.mu.Lock()
	c.emitted++
	n := c.emitted
	c.mu.Unlock()
	if n > maxSignalingMessages {
		if n == maxSignalingMessages+1 {
			c.log.Error(context.Background(), "Signaling limit reached, dropping further messages")
		}
		return
	}
	if typ, err := signalingType(data); err == nil {
		c.log.Debug(context.Background(), "Signal out", log.String("type", typ), log.Int("n", n))
	}
	if c.emit != nil {
		c.emit(data)
	}
}

func (c *Conn) updateState() {
	c.mu.Lock()
	connected := c.iceConnected && c.dtlsConnected && !c.firedConnect
	if connected {
		c.firedConnect = true
		c.state = "connected"
	}
	onConnected, onState := c.onConnected, c.onStateChange
	c.mu.Unlock()

	if connected {
		if onState != nil {
			onState("connected")
		}
		if onConnected != nil {
			onConnected()
		}
	}
}

func (c *Conn) fireDisconnected() {
	c.mu.Lock()
	if c.firedDisconnect {
		c.mu.Unlock()
		return
	}
	c.firedDisconnect = true
	c.state = "closed"
	fn := c.onDisconnected
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// Close tears down the transport.
//
// It uses pion's graceful shutdown variants, which block until the ICE agent's
// asynchronous state-change notifier goroutines have drained. Otherwise the
// queued "closed" callback could fire (and log) after the caller — e.g. a test
// — has already returned.
//
// Stopping SRTP is bounded: pion's session never stops after a packet of a stream that was
// not announced, because only PeerConnection, which calls do not use, takes such streams
// (srtp SessionSRTP.AcceptStream). The bound can go when pion's ORTC API takes or drops them.
func (c *Conn) Close() error {
	c.mu.Lock()
	dtls, ice, gatherer := c.dtls, c.ice, c.gatherer
	c.mu.Unlock()

	// pion's candidate callback sends to Telegram, and closing waits for the callback.
	c.stopSignaling()

	// Stop DTLS and SRTP while the network path still carries the goodbye.
	if dtls != nil {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			_ = dtls.Stop()
		}()
		select {
		case <-stopped:
		case <-time.After(c.closeTimeout):
			c.log.Warn(context.Background(), "Media transport did not stop; closing its network path")
		}
	}

	// Close the network path.
	if ice != nil {
		_ = ice.GracefulStop()
	}
	if gatherer != nil {
		_ = gatherer.GracefulClose()
	}
	return nil
}

func drainSenderRTCP(s *webrtc.RTPSender) {
	for {
		if _, _, err := s.ReadRTCP(); err != nil {
			return
		}
	}
}

func drainReceiverRTCP(r *webrtc.RTPReceiver) {
	for {
		if _, _, err := r.ReadRTCP(); err != nil {
			return
		}
	}
}

// remoteDTLSRole returns the peer's DTLS role to hand to pion's
// DTLSTransport.Start, which then takes the inverse for us. tgcalls advertises
// setup=actpass for the caller (which becomes the DTLS client) and
// setup=passive for the callee (the DTLS server). So: a "passive" peer is the
// server (we become client); an "active" peer is the client (we become
// server); and for an undecided "actpass" peer we fall back to call direction —
// the caller is the client, hence the remote callee is the server.
func remoteDTLSRole(peerSetup string, isOutgoing bool) webrtc.DTLSRole {
	switch peerSetup {
	case "active":
		return webrtc.DTLSRoleClient
	case "passive":
		return webrtc.DTLSRoleServer
	default: // actpass
		if isOutgoing {
			return webrtc.DTLSRoleServer
		}
		return webrtc.DTLSRoleClient
	}
}

func peerSetup(msg *initialSetupMessage) string {
	if len(msg.Fingerprints) > 0 && msg.Fingerprints[0].Setup != "" {
		return msg.Fingerprints[0].Setup
	}
	return "actpass"
}

// parseCandidate converts a tgcalls SDP candidate line into a pion ICE
// candidate. pion does not export a constructor from an SDP string, so we
// parse via the ice package and map the fields onto webrtc.ICECandidate.
func parseCandidate(line string) (*webrtc.ICECandidate, error) {
	raw := strings.TrimPrefix(strings.TrimSpace(line), "a=")
	ic, err := pion.UnmarshalCandidate(raw)
	if err != nil {
		return nil, errors.Wrap(err, "unmarshal candidate")
	}
	typ, err := candidateType(ic.Type())
	if err != nil {
		return nil, err
	}
	proto, err := webrtc.NewICEProtocol(ic.NetworkType().NetworkShort())
	if err != nil {
		return nil, errors.Wrap(err, "ice protocol")
	}
	out := &webrtc.ICECandidate{
		Foundation: ic.Foundation(),
		Priority:   ic.Priority(),
		Address:    ic.Address(),
		Protocol:   proto,
		Port:       uint16(ic.Port()),
		Component:  ic.Component(),
		Typ:        typ,
		TCPType:    ic.TCPType().String(),
	}
	if ra := ic.RelatedAddress(); ra != nil {
		out.RelatedAddress = ra.Address
		out.RelatedPort = uint16(ra.Port)
	}
	return out, nil
}

func candidateType(t pion.CandidateType) (webrtc.ICECandidateType, error) {
	switch t {
	case pion.CandidateTypeHost:
		return webrtc.ICECandidateTypeHost, nil
	case pion.CandidateTypeServerReflexive:
		return webrtc.ICECandidateTypeSrflx, nil
	case pion.CandidateTypePeerReflexive:
		return webrtc.ICECandidateTypePrflx, nil
	case pion.CandidateTypeRelay:
		return webrtc.ICECandidateTypeRelay, nil
	default:
		return webrtc.ICECandidateType(0), errors.Errorf("unknown candidate type %q", t)
	}
}

// iceServers builds the STUN/TURN server list from the call's reflector
// endpoints, plus public STUN fallbacks.
func iceServers(conns []tg.PhoneConnectionClass) []webrtc.ICEServer {
	var servers []webrtc.ICEServer
	for _, conn := range conns {
		w, ok := conn.(*tg.PhoneConnectionWebrtc)
		if !ok {
			continue
		}
		var hosts []string
		if w.IP != "" {
			hosts = append(hosts, w.IP)
		}
		if w.Ipv6 != "" {
			hosts = append(hosts, "["+w.Ipv6+"]")
		}
		for _, host := range hosts {
			addr := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(w.Port))
			if w.Turn {
				servers = append(servers, webrtc.ICEServer{
					URLs:       []string{"turn:" + addr + "?transport=udp"},
					Username:   w.Username,
					Credential: w.Password,
				})
			}
			if w.Stun {
				servers = append(servers, webrtc.ICEServer{URLs: []string{"stun:" + addr}})
			}
		}
	}
	servers = append(servers,
		webrtc.ICEServer{URLs: []string{"stun:stun.l.google.com:19302"}},
		webrtc.ICEServer{URLs: []string{"stun:stun1.l.google.com:19302"}},
	)
	return servers
}

func randomSSRC() uint32 {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	ssrc := uint32(buf[0])<<24 | uint32(buf[1])<<16 | uint32(buf[2])<<8 | uint32(buf[3])
	ssrc &= 0x7fffffff
	if ssrc == 0 {
		ssrc = 1
	}
	return ssrc
}
