package tgcalls

import (
	"encoding/json"
	"time"

	"github.com/go-faster/errors"
	"github.com/pion/webrtc/v4"
)

func audioCodec() webrtc.RTPCodecCapability {
	return webrtc.RTPCodecCapability{
		MimeType:     webrtc.MimeTypeOpus,
		ClockRate:    48000,
		Channels:     2,
		SDPFmtpLine:  "minptime=10;useinbandfec=1",
		RTCPFeedback: []webrtc.RTCPFeedback{{Type: "transport-cc"}},
	}
}

// buildMediaEngine registers the Opus codec and the RTP header extensions used by
// Telegram calls; video is not negotiated.
func buildMediaEngine() (*webrtc.MediaEngine, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: audioCodec(),
		PayloadType:        111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, errors.Wrap(err, "register opus")
	}

	for _, uri := range []string{
		"http://www.webrtc.org/experiments/rtp-hdrext/abs-send-time",
		"http://www.ietf.org/id/draft-holmer-rmcat-transport-wide-cc-extensions-01",
	} {
		if err := m.RegisterHeaderExtension(
			webrtc.RTPHeaderExtensionCapability{URI: uri}, webrtc.RTPCodecTypeAudio,
		); err != nil {
			return nil, errors.Wrapf(err, "register header extension %s", uri)
		}
	}
	return m, nil
}

// buildSettingEngine tunes ICE timeouts and network selection for direct calls.
func buildSettingEngine() webrtc.SettingEngine {
	se := webrtc.SettingEngine{}
	se.SetICETimeouts(30*time.Second, 60*time.Second, 2*time.Second)
	se.SetSrflxAcceptanceMinWait(0)
	// A phone behind a carrier's NAT often shows up only as a peer-reflexive candidate, which
	// pion holds back for a second. Until signaling names it, a relay looks the same; the
	// shorter wait leaves time for that, since the path chosen first is kept.
	se.SetPrflxAcceptanceMinWait(200 * time.Millisecond)
	se.SetNetworkTypes([]webrtc.NetworkType{
		webrtc.NetworkTypeUDP4,
		webrtc.NetworkTypeUDP6,
	})
	return se
}

func jsonMarshal(v any) ([]byte, error)      { return json.Marshal(v) }
func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
