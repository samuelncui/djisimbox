package tgcalls

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/go-faster/errors"
)

// tgcalls JSON signaling message types (the "@type" discriminator).
const (
	typeInitialSetup      = "InitialSetup"
	typeCandidates        = "Candidates"
	typeMediaState        = "MediaState"
	typeNegotiateChannels = "NegotiateChannels"
)

type sigFingerprint struct {
	Hash        string `json:"hash"`
	Setup       string `json:"setup"`
	Fingerprint string `json:"fingerprint"`
}

type sigFeedback struct {
	Type string `json:"type"`
	// Subtype must always be serialized (even empty): tgcalls' FeedbackType
	// parser rejects the whole message if the "subtype" key is missing, which
	// would make the peer ignore our channel negotiation entirely.
	Subtype string `json:"subtype"`
}

type sigPayloadType struct {
	ID            int               `json:"id"`
	Name          string            `json:"name"`
	Clockrate     int               `json:"clockrate"`
	Channels      int               `json:"channels,omitempty"`
	FeedbackTypes []sigFeedback     `json:"feedbackTypes,omitempty"`
	Parameters    map[string]string `json:"parameters,omitempty"`
}

type sigSsrcGroup struct {
	Semantics string   `json:"semantics"`
	Ssrcs     []string `json:"ssrcs"`
}

type sigExtension struct {
	ID  int    `json:"id"`
	URI string `json:"uri"`
}

// initialSetupMessage carries the local ICE credentials and DTLS fingerprint.
type initialSetupMessage struct {
	Type         string           `json:"@type"`
	Ufrag        string           `json:"ufrag"`
	Pwd          string           `json:"pwd"`
	Renomination bool             `json:"renomination"`
	Fingerprints []sigFingerprint `json:"fingerprints"`
}

type candidateDescription struct {
	SdpString string `json:"sdpString"`
}

// candidatesMessage carries trickled ICE candidates.
type candidatesMessage struct {
	Type       string                 `json:"@type"`
	Candidates []candidateDescription `json:"candidates"`
}

// mediaStateMessage reports mute/video state to the peer.
type mediaStateMessage struct {
	Type            string `json:"@type"`
	Muted           bool   `json:"muted"`
	LowBattery      bool   `json:"lowBattery"`
	VideoState      string `json:"videoState"`
	VideoRotation   int    `json:"videoRotation"`
	ScreencastState string `json:"screencastState"`
}

type mediaContent struct {
	Type          string           `json:"type"`
	Ssrc          string           `json:"ssrc"`
	SsrcGroups    []sigSsrcGroup   `json:"ssrcGroups,omitempty"`
	PayloadTypes  []sigPayloadType `json:"payloadTypes"`
	RtpExtensions []sigExtension   `json:"rtpExtensions,omitempty"`
}

// negotiateChannelsMessage exchanges SSRCs and codec parameters for the media tracks.
type negotiateChannelsMessage struct {
	Type       string         `json:"@type"`
	ExchangeID string         `json:"exchangeId"`
	Contents   []mediaContent `json:"contents"`
}

// envelope is used to peek at the message type before full decoding.
type envelope struct {
	Type string `json:"@type"`
}

// signalingType extracts the "@type" of a raw JSON control message.
func signalingType(data []byte) (string, error) {
	var e envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return "", errors.Wrap(err, "decode envelope")
	}
	if e.Type == "" {
		return "", errors.New("signaling message missing @type")
	}
	return e.Type, nil
}

// contentNegotiation tracks the NegotiateChannels handshake and the peer's
// SSRCs, mirroring tgcalls' ContentNegotiationContext (v2/ContentNegotiation.cpp):
//
//   - an offer lists the sender's outgoing contents with its own SSRCs;
//   - the answer echoes the offered contents, keeping the offerer's SSRCs, and the
//     offerer only enables outgoing channels whose SSRC comes back in the answer;
//   - when both sides offer at once, the call initiator wins: the callee drops its
//     offer, answers the initiator's and offers again afterwards.
type contentNegotiation struct {
	isOutgoing bool

	// pendingExchangeID is our offer awaiting its answer; empty when none is pending.
	pendingExchangeID string
	// answered: the peer answered our offer, so our outgoing channels are agreed.
	answered bool
	// incoming: we answered the peer's offer, so its SSRCs are known.
	incoming bool
	// settled holds exchanges already completed in either direction. tgcalls
	// treats an unsolicited answer as a new offer, so handling one twice would
	// make both sides answer each other forever.
	settled map[string]bool

	peerAudio uint32
	peerVideo uint32
}

func newContentNegotiation(isOutgoing bool) *contentNegotiation {
	return &contentNegotiation{isOutgoing: isOutgoing, settled: map[string]bool{}}
}

func (n *contentNegotiation) peerAudioSSRC() uint32 { return n.peerAudio }
func (n *contentNegotiation) peerVideoSSRC() uint32 { return n.peerVideo }

// proposeChannels builds our NegotiateChannels offer unless one is pending or
// already answered.
func (n *contentNegotiation) proposeChannels(audioSSRC, videoSSRC uint32) *negotiateChannelsMessage {
	if n.pendingExchangeID != "" || n.answered {
		return nil
	}
	n.pendingExchangeID = randomExchangeID()
	return &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: n.pendingExchangeID,
		Contents:   []mediaContent{audioContent(audioSSRC), videoContent(videoSSRC)},
	}
}

// applyRemoteChannels processes a peer NegotiateChannels message and returns the
// answer to send, nil when the message needs none.
func (n *contentNegotiation) applyRemoteChannels(msg *negotiateChannelsMessage) *negotiateChannelsMessage {
	if n.settled[msg.ExchangeID] {
		return nil
	}
	if n.pendingExchangeID != "" {
		if msg.ExchangeID == n.pendingExchangeID {
			// The answer echoes our own SSRCs; it says nothing about the peer's.
			n.settled[msg.ExchangeID] = true
			n.pendingExchangeID = ""
			n.answered = true
			return nil
		}
		if n.isOutgoing {
			return nil // Offer race: the initiator wins and the peer offers again.
		}
		n.pendingExchangeID = ""
	}
	answer := &negotiateChannelsMessage{Type: typeNegotiateChannels, ExchangeID: msg.ExchangeID}
	for _, c := range msg.Contents {
		accepted, ok := acceptContent(c)
		if !ok {
			continue
		}
		answer.Contents = append(answer.Contents, accepted)
		switch c.Type {
		case "audio":
			n.peerAudio = parseSSRC(c.Ssrc)
		case "video":
			n.peerVideo = parseSSRC(c.Ssrc)
		}
	}
	n.incoming = true
	n.settled[msg.ExchangeID] = true
	return answer
}

// acceptContent answers one offered content: same SSRCs, only the codec we decode.
// Only audio is accepted, so the peer never starts video and no unexpected SSRC
// reaches the transport.
func acceptContent(c mediaContent) (mediaContent, bool) {
	codec := map[string]string{"audio": "opus"}[c.Type]
	if codec == "" || parseSSRC(c.Ssrc) == 0 {
		return mediaContent{}, false
	}
	var types []sigPayloadType
	for _, pt := range c.PayloadTypes {
		if strings.EqualFold(pt.Name, codec) {
			types = append(types, pt)
		}
	}
	if len(types) == 0 {
		return mediaContent{}, false
	}
	known := map[string]bool{}
	for _, e := range rtpExtensions() {
		known[e.URI] = true
	}
	var extensions []sigExtension
	for _, e := range c.RtpExtensions {
		if known[e.URI] {
			extensions = append(extensions, e)
		}
	}
	return mediaContent{
		Type:          c.Type,
		Ssrc:          c.Ssrc,
		SsrcGroups:    c.SsrcGroups,
		PayloadTypes:  types,
		RtpExtensions: extensions,
	}, true
}

func audioContent(ssrc uint32) mediaContent {
	return mediaContent{
		Type: "audio",
		Ssrc: ssrcString(ssrc),
		PayloadTypes: []sigPayloadType{{
			ID: 111, Name: "opus", Clockrate: 48000, Channels: 2,
			FeedbackTypes: []sigFeedback{{Type: "transport-cc"}},
			Parameters:    map[string]string{"minptime": "10", "useinbandfec": "1"},
		}},
		RtpExtensions: rtpExtensions(),
	}
}

func videoContent(ssrc uint32) mediaContent {
	return mediaContent{
		Type: "video",
		Ssrc: ssrcString(ssrc),
		SsrcGroups: []sigSsrcGroup{{
			Semantics: "FID",
			Ssrcs:     []string{ssrcString(ssrc), ssrcString(ssrc + 1)},
		}},
		PayloadTypes: []sigPayloadType{{
			ID: 100, Name: "VP8", Clockrate: 90000,
			FeedbackTypes: []sigFeedback{
				{Type: "goog-remb"}, {Type: "transport-cc"},
				{Type: "ccm", Subtype: "fir"},
				{Type: "nack"}, {Type: "nack", Subtype: "pli"},
			},
		}},
		RtpExtensions: rtpExtensions(),
	}
}

func rtpExtensions() []sigExtension {
	return []sigExtension{
		{ID: 2, URI: "http://www.webrtc.org/experiments/rtp-hdrext/abs-send-time"},
		{ID: 3, URI: "http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01"},
	}
}

func ssrcString(ssrc uint32) string { return strconv.FormatUint(uint64(ssrc), 10) }

func parseSSRC(s string) uint32 {
	v, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(v)
}

func randomExchangeID() string {
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	id := binary.BigEndian.Uint32(buf[:]) & 0x7fffffff
	if id == 0 {
		id = 1
	}
	return strconv.FormatUint(uint64(id), 10)
}
