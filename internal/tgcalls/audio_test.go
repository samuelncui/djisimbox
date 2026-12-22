package tgcalls

import (
	"context"
	"testing"
	"time"

	"github.com/gotd/log"
	"github.com/pion/logging"
	"github.com/pion/rtp"
	"github.com/pion/transport/v4/vnet"
	"github.com/pion/webrtc/v4"
)

func TestOnlyAudioIsProposed(t *testing.T) {
	offer := newContentNegotiation(true).proposeChannels(10)
	if len(offer.Contents) != 1 || offer.Contents[0].Type != "audio" || offer.Contents[0].Ssrc != "10" {
		t.Fatalf("offer %+v", offer.Contents)
	}
	var state mediaStateMessage
	c := newConn(true, log.For(log.Nop))
	c.emit = func(payload []byte) {
		if err := jsonUnmarshal(payload, &state); err != nil {
			t.Fatal(err)
		}
	}
	c.sendMediaState()
	if state.VideoState != "inactive" {
		t.Fatalf("video state %q", state.VideoState)
	}
}

// virtualCall returns both ends of a call on a virtual network, and a function that delivers
// one end's signaling to the other, in order, after edit has changed it.
func virtualCall(t *testing.T) (caller, callee *Conn, link func(from, to *Conn, edit func([]byte) []byte)) {
	t.Helper()
	router, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "192.0.2.0/24", LoggerFactory: logging.NewDefaultLoggerFactory()})
	if err != nil {
		t.Fatal(err)
	}
	newPeer := func(isOutgoing bool, ip string) *Conn {
		net, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{ip}})
		if err != nil {
			t.Fatal(err)
		}
		if err := router.AddNet(net); err != nil {
			t.Fatal(err)
		}
		c := newConn(isOutgoing, log.For(log.Nop))
		c.net = net
		return c
	}
	caller, callee = newPeer(true, "192.0.2.1"), newPeer(false, "192.0.2.2")
	if err := router.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = router.Stop() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return caller, callee, func(from, to *Conn, edit func([]byte) []byte) {
		queue := make(chan []byte, maxSignalingMessages)
		from.emit = func(payload []byte) { queue <- edit(payload) }
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case payload := <-queue:
					if err := to.onSignal(payload); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
}

// TestCallConnectsWithAPeerThatOffersVideo runs both ends over a virtual network:
// the callee's offers also carry video, at first and again during the call.
func TestCallConnectsWithAPeerThatOffersVideo(t *testing.T) {
	caller, callee, link := virtualCall(t)
	video := mediaContent{Type: "video", Ssrc: "2000", PayloadTypes: []sigPayloadType{{ID: 100, Name: "VP8", Clockrate: 90000}}}
	addVideo := func(payload []byte) []byte {
		var msg negotiateChannelsMessage
		if typ, _ := signalingType(payload); typ != typeNegotiateChannels {
			return payload
		}
		if err := jsonUnmarshal(payload, &msg); err != nil {
			t.Error(err)
		}
		if parseSSRC(msg.Contents[0].Ssrc) == callee.AudioSSRC() {
			msg.Contents = append(msg.Contents, video)
		}
		out, err := jsonMarshal(msg)
		if err != nil {
			t.Error(err)
		}
		return out
	}

	// Listen before opening: gathering emits candidates at once.
	link(caller, callee, func(p []byte) []byte { return p })
	link(callee, caller, addVideo)

	tracks := make(chan *webrtc.TrackRemote, 4)
	for _, c := range []*Conn{caller, callee} {
		if err := c.open(nil); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
	}
	callee.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) { tracks <- track })
	if err := caller.start(); err != nil {
		t.Fatal(err)
	}

	var track *webrtc.TrackRemote
	select {
	case track = <-tracks:
	case <-time.After(10 * time.Second):
		t.Fatal("no audio track")
	}

	// A later offer that adds video is answered too, and audio keeps flowing.
	later := &negotiateChannelsMessage{Type: typeNegotiateChannels, ExchangeID: "77",
		Contents: []mediaContent{audioContent(callee.AudioSSRC()), video}}
	if err := caller.handleNegotiate(mustMarshal(t, later)); err != nil {
		t.Fatal(err)
	}
	received := make(chan error, 1)
	go func() {
		_, _, err := track.ReadRTP()
		received <- err
	}()
	packet := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SSRC: caller.AudioSSRC()}, Payload: []byte{1, 2, 3}}
	for deadline := time.After(10 * time.Second); ; packet.SequenceNumber++ {
		if err := caller.AudioTrack().WriteRTP(&packet); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-received:
			if err != nil {
				t.Fatal(err)
			}
			return
		case <-deadline:
			t.Fatal("no audio arrived")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	data, err := jsonMarshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
