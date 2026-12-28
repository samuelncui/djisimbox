package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/jitter"
	"github.com/samuelncui/djisimbox/internal/simbox"
	"github.com/samuelncui/djisimbox/internal/voice"
)

const (
	// opusBitrate suits 8 kHz telephone audio.
	opusBitrate = 24000
	// frameTime is one frame of voice.FrameSamples.
	frameTime = 20 * time.Millisecond
)

// audioStats counts what crossed the bridge in each direction, so a log line tells a
// silent or one-way call from a working one. Each worker writes only its own fields.
type audioStats struct {
	// SIM to Telegram: what the sound card captured from the far end.
	simFrames  int64
	simSamples int64
	simSquares float64
	sendErrors int64
	// sim is how loud that was, and by how much it was amplified; it includes what the assistant heard before.
	sim voice.Levels
	// tg is Telegram to SIM: what the recipient said, as played to the far end.
	tg jitter.Stats
	// route and rtt are the Telegram media path, last seen while the call was up.
	route string
	rtt   time.Duration
}

func rms(squares float64, samples int64) int {
	if samples == 0 {
		return 0
	}
	return int(math.Sqrt(squares / float64(samples)))
}

func (s *audioStats) attrs() []any {
	return []any{
		"sim_frames", s.simFrames, "sim_rms", rms(s.simSquares, s.simSamples),
		"sim_loudest", s.sim.Loudest, "sim_noise", s.sim.Noise, "sim_gain", s.sim.Gain, "telegram_send_errors", s.sendErrors,
		"telegram_packets", s.tg.Packets, "telegram_bad_packets", s.tg.Bad,
		"telegram_rms", rms(s.tg.Squares, s.tg.Samples), "telegram_dropped_ms", s.tg.Dropped * 1000 / voice.SampleRate,
		"telegram_lost_packets", s.tg.Lost, "telegram_late_packets", s.tg.Late,
		"telegram_concealed_ms", s.tg.Concealed * 1000 / voice.SampleRate, "playout_shortened_ms", s.tg.Shortened * 1000 / voice.SampleRate,
		"playout_ms", s.tg.Queued * 1000 / voice.SampleRate / max(s.tg.Frames, 1),
		"telegram_route", s.route, "telegram_rtt_ms", s.rtt.Milliseconds(),
	}
}

// simAudio begins the reason when the sound of the SIM call failed.
const simAudio = "SIM audio: "

// silenceRMS is below any speech or line noise; a whole call under it carried no audio.
const silenceRMS = 30

// report logs the end of a bridged call and warns when a direction carried no audio.
func (g *Gateway) report(sim, reason string, duration time.Duration, s audioStats) {
	attrs := append([]any{"sim_suffix", sim, "reason", reason, "seconds", int64(duration / time.Second)}, s.attrs()...)
	g.log.Info("call ended", attrs...)
	if duration < 3*time.Second {
		return
	}
	if s.simFrames == 0 || rms(s.simSquares, s.simSamples) < silenceRMS {
		g.log.Warn("no audio from the SIM call; the voice route may not work on this modem", "sim_suffix", sim)
	}
	if s.tg.Packets == 0 {
		g.log.Warn("no audio from the Telegram call", "sim_suffix", sim)
	}
}

// bridge moves audio both ways until the Telegram call ends, the SIM call ends or
// ctx ends; it then calls end to hang up both calls, which also ends the sound. It
// returns why the conversation stopped and how long it lasted.
//
// Uplink: the far end of the SIM call, 20 ms PCM frames, brought to an even level and Opus-encoded at 8 kHz.
// Downlink: Opus from Telegram decoded to 8 kHz, queued briefly and played to the far
// end one frame every 20 ms, so the sound card's buffer never builds up latency.
func (g *Gateway) bridge(ctx context.Context, sound simbox.Sound, level *voice.Leveler, peer Peer, call string,
	end func()) (string, time.Duration, audioStats) {
	// Move audio both ways and watch both calls, each on its own goroutine.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	stopped := make(chan string, 4)
	var stats audioStats
	var workers sync.WaitGroup

	workers.Go(func() {
		stopped <- uplink(sound, level, peer, &stats)
	})
	workers.Go(func() {
		stopped <- downlink(ctx, sound, peer, &stats)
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
			if route, rtt, ok := peer.Route(); ok {
				stats.route, stats.rtt = route, rtt
			}
		}
	})
	workers.Go(func() {
		if _, err := g.live.Wait(ctx, call, simbox.Ended); err == nil {
			stopped <- "SIM call ended"
		}
	})

	// The first of them to stop ends the conversation.
	var reason string
	select {
	case reason = <-stopped:
	case <-ctx.Done():
		reason = "shutting down"
	}
	duration := time.Since(start)

	// The sound also fails because the call is over.
	if strings.HasPrefix(reason, simAudio) && g.live.Call(call).State == simbox.Ended {
		reason = "SIM call ended"
	}

	// The end of the call unblocks the uplink's read; the context stops the rest.
	cancel()
	end()
	workers.Wait()
	stats.sim = level.Levels()
	return reason, duration, stats
}

func uplink(sound simbox.Sound, level *voice.Leveler, peer Peer, stats *audioStats) string {
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: opusBitrate})
	if err != nil {
		return fmt.Sprintf("Opus encoder: %v", err)
	}
	frame := make([]int16, voice.FrameSamples)
	packet := make([]byte, 1276)
	for {
		if err := sound.Read(frame); err != nil {
			return simAudio + err.Error()
		}
		stats.simFrames++
		for _, s := range frame {
			stats.simSquares += float64(s) * float64(s)
		}
		stats.simSamples += int64(len(frame))
		level.Apply(frame)
		n, err := enc.Encode(frame, packet)
		if err != nil {
			return fmt.Sprintf("Opus encode: %v", err)
		}
		// A failed write loses one packet; the Telegram side ending is seen through Done.
		if err := peer.Send(packet[:n]); err != nil {
			stats.sendErrors++
		}
	}
}

func downlink(ctx context.Context, sound simbox.Sound, peer Peer, stats *audioStats) string {
	receiver, err := jitter.NewReceiver()
	if err != nil {
		return fmt.Sprintf("Opus decoder: %v", err)
	}
	defer func() { stats.tg = receiver.Stats }()
	switch err := receiver.Play(ctx, peer.Receive(), sound.Write); {
	case ctx.Err() != nil:
		return "stopped"
	case errors.Is(err, jitter.ErrEnded):
		return "Telegram audio ended"
	default:
		return simAudio + err.Error()
	}
}
