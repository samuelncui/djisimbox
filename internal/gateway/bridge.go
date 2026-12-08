package gateway

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/voice"
)

// opusBitrate suits 8 kHz telephone audio.
const opusBitrate = 24000

// bridge moves audio both ways until the Telegram call ends, the SIM call ends,
// the line fails or ctx ends; it closes the line and returns why it stopped.
//
// Uplink: the far end of the SIM call, 20 ms PCM frames, Opus-encoded at 8 kHz.
// Downlink: Opus from Telegram decoded straight to 8 kHz and played to the far end.
func (g *Gateway) bridge(ctx context.Context, line Line, peer Peer, call dbus.ObjectPath) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped := make(chan string, 3)
	var workers sync.WaitGroup

	workers.Go(func() {
		stopped <- uplink(line, peer)
	})
	workers.Go(func() {
		stopped <- downlink(ctx, line, peer)
	})
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-peer.Done():
				stopped <- "Telegram call ended"
				return
			case <-time.After(g.poll):
			}
			if g.callEnded(ctx, call) {
				stopped <- "SIM call ended"
				return
			}
		}
	})

	var reason string
	select {
	case reason = <-stopped:
	case <-ctx.Done():
		reason = "shutting down"
	}
	// Closing the line unblocks the uplink's read; the context stops the rest.
	cancel()
	if err := line.Close(); err != nil {
		g.log.Warn("call audio stream failed", "error", err)
	}
	workers.Wait()
	return reason
}

func uplink(line Line, peer Peer) string {
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: opusBitrate})
	if err != nil {
		return fmt.Sprintf("Opus encoder: %v", err)
	}
	frame := make([]int16, voice.FrameSamples)
	packet := make([]byte, 1276)
	for {
		if err := line.Read(frame); err != nil {
			return fmt.Sprintf("SIM audio: %v", err)
		}
		n, err := enc.Encode(frame, packet)
		if err != nil {
			return fmt.Sprintf("Opus encode: %v", err)
		}
		if err := peer.Send(packet[:n]); err != nil {
			return fmt.Sprintf("Telegram audio: %v", err)
		}
	}
}

func downlink(ctx context.Context, line Line, peer Peer) string {
	dec, err := opus.NewDecoder(voice.SampleRate, 1)
	if err != nil {
		return fmt.Sprintf("Opus decoder: %v", err)
	}
	pcm := make([]int16, voice.SampleRate*120/1000) // the longest Opus packet, 120 ms
	for {
		select {
		case <-ctx.Done():
			return "stopped"
		case payload, ok := <-peer.Receive():
			if !ok {
				return "Telegram audio ended"
			}
			n, err := dec.Decode(payload, pcm)
			if err != nil || n <= 0 {
				continue // A damaged packet is skipped; the next one resynchronizes.
			}
			if err := line.Write(pcm[:n]); err != nil {
				return fmt.Sprintf("SIM audio: %v", err)
			}
		}
	}
}
