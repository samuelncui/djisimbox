package tgcalls

import "testing"

// remoteOffer is what a tgcalls peer offers: its own SSRCs and several codecs.
func remoteOffer(exchangeID string) *negotiateChannelsMessage {
	return &negotiateChannelsMessage{
		Type:       typeNegotiateChannels,
		ExchangeID: exchangeID,
		Contents: []mediaContent{
			{Type: "audio", Ssrc: "1000", PayloadTypes: []sigPayloadType{
				{ID: 111, Name: "opus", Clockrate: 48000, Channels: 2},
				{ID: 126, Name: "telephone-event", Clockrate: 8000},
			}},
			{Type: "video", Ssrc: "2000", SsrcGroups: []sigSsrcGroup{{Semantics: "FID", Ssrcs: []string{"2000", "2001"}}},
				PayloadTypes: []sigPayloadType{{ID: 100, Name: "VP8", Clockrate: 90000}}},
		},
	}
}

// TestNegotiationFollowsTgcalls covers the caller flow seen against Telegram
// clients: our offer, the peer's answer echoing our SSRCs, then the peer's offer.
func TestNegotiationFollowsTgcalls(t *testing.T) {
	n := newContentNegotiation(true)
	offer := n.proposeChannels(10)
	if offer == nil || n.proposeChannels(10) != nil {
		t.Fatal("want exactly one pending offer")
	}

	// The answer echoes our own SSRCs; they must not be taken as the peer's.
	echo := &negotiateChannelsMessage{ExchangeID: offer.ExchangeID, Contents: offer.Contents}
	if reply := n.applyRemoteChannels(echo); reply != nil {
		t.Fatalf("an answer needs no reply, got %+v", reply)
	}
	if !n.answered || n.incoming || n.peerAudioSSRC() != 0 {
		t.Fatalf("after the answer: answered=%v incoming=%v peerAudio=%d", n.answered, n.incoming, n.peerAudioSSRC())
	}

	answer := n.applyRemoteChannels(remoteOffer("77"))
	if answer == nil || answer.ExchangeID != "77" {
		t.Fatalf("want an answer to exchange 77, got %+v", answer)
	}
	if n.peerAudioSSRC() != 1000 || !n.incoming {
		t.Fatalf("peer audio SSRC %d, incoming %v", n.peerAudioSSRC(), n.incoming)
	}
	// The peer enables its outgoing channels only for SSRCs echoed back to it; video is declined.
	if len(answer.Contents) != 1 || answer.Contents[0].Type != "audio" || answer.Contents[0].Ssrc != "1000" {
		t.Fatalf("answer must echo only the offered audio SSRC: %+v", answer.Contents)
	}
	if pts := answer.Contents[0].PayloadTypes; len(pts) != 1 || pts[0].Name != "opus" || pts[0].ID != 111 {
		t.Fatalf("audio answer must keep only the offered opus type: %+v", pts)
	}
	if n.proposeChannels(10) != nil {
		t.Fatal("no new offer once ours was answered")
	}
}

// TestNegotiationOfferRace: the initiator ignores a crossing offer; the callee
// drops its own, answers, and may offer again. An answer to the dropped offer is late.
func TestNegotiationOfferRace(t *testing.T) {
	caller := newContentNegotiation(true)
	caller.proposeChannels(10)
	if reply := caller.applyRemoteChannels(remoteOffer("5")); reply != nil || caller.incoming {
		t.Fatalf("initiator must ignore a crossing offer, got %+v", reply)
	}

	callee := newContentNegotiation(false)
	dropped := callee.proposeChannels(10)
	if reply := callee.applyRemoteChannels(remoteOffer("6")); reply == nil || reply.ExchangeID != "6" {
		t.Fatalf("callee must answer the initiator's offer, got %+v", reply)
	}
	again := callee.proposeChannels(10)
	if again == nil {
		t.Fatal("callee must be able to offer again after dropping its offer")
	}
	if reply := callee.applyRemoteChannels(dropped); reply != nil || callee.pendingExchangeID != again.ExchangeID {
		t.Fatalf("a late answer to the dropped offer was taken for a new offer: %+v", reply)
	}
	if callee.applyRemoteChannels(again); !callee.answered {
		t.Fatal("the answer to the second offer was not taken")
	}
}

// TestNegotiationIgnoresRepeats: a resent offer or an answer bounced back as an
// offer must not be answered again, or both sides answer each other forever.
func TestNegotiationIgnoresRepeats(t *testing.T) {
	n := newContentNegotiation(true)
	offer := n.proposeChannels(10)
	n.applyRemoteChannels(&negotiateChannelsMessage{ExchangeID: offer.ExchangeID, Contents: offer.Contents})
	answer := n.applyRemoteChannels(remoteOffer("77"))
	if answer == nil {
		t.Fatal("first offer must be answered")
	}
	if again := n.applyRemoteChannels(remoteOffer("77")); again != nil {
		t.Fatalf("resent offer answered again: %+v", again)
	}
	bounced := &negotiateChannelsMessage{ExchangeID: answer.ExchangeID, Contents: answer.Contents}
	if again := n.applyRemoteChannels(bounced); again != nil {
		t.Fatalf("bounced answer treated as a new offer: %+v", again)
	}
	if again := n.applyRemoteChannels(&negotiateChannelsMessage{ExchangeID: offer.ExchangeID, Contents: offer.Contents}); again != nil {
		t.Fatalf("late duplicate of the answer to our offer was answered: %+v", again)
	}
}
