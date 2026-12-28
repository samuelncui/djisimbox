package gateway

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/voice"
)

const (
	// opusBitrate suits 8 kHz telephone audio.
	opusBitrate = 24000
	// frameTime is one frame of voice.FrameSamples.
	frameTime = 20 * time.Millisecond
	// maxCatchUp frames are written at once after the writer fell behind; more would
	// only add latency in the card's buffer.
	maxCatchUp = 2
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
	// Telegram to SIM: what the recipient said, as played to the far end.
	tgPackets    int64
	tgBadPackets int64
	tgSamples    int64
	tgSquares    float64
	tgDropped    int64
	// Packets that never came or came too late, the sound made up for them, and the pauses left out to
	// catch up after jitter.
	tgLost      int64
	tgLate      int64
	tgConcealed int64
	tgShortened int64
	// playoutSum adds up the queued samples at each of playoutFrames frames played.
	playoutSum    int64
	playoutFrames int64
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
		"telegram_packets", s.tgPackets, "telegram_bad_packets", s.tgBadPackets,
		"telegram_rms", rms(s.tgSquares, s.tgSamples), "telegram_dropped_ms", s.tgDropped * 1000 / voice.SampleRate,
		"telegram_lost_packets", s.tgLost, "telegram_late_packets", s.tgLate,
		"telegram_concealed_ms", s.tgConcealed * 1000 / voice.SampleRate, "playout_shortened_ms", s.tgShortened * 1000 / voice.SampleRate,
		"playout_ms", s.playoutSum * 1000 / voice.SampleRate / max(s.playoutFrames, 1),
		"telegram_route", s.route, "telegram_rtt_ms", s.rtt.Milliseconds(),
	}
}

// silenceRMS is below any speech or line noise; a whole call under it carried no audio.
const silenceRMS = 30

// report logs the end of a bridged call and warns when a direction carried no audio.
func (g *Gateway) report(device dbus.ObjectPath, reason string, duration time.Duration, s audioStats) {
	attrs := append([]any{"modem", device, "reason", reason, "seconds", int64(duration / time.Second)}, s.attrs()...)
	g.log.Info("call ended", attrs...)
	if duration < 3*time.Second {
		return
	}
	if s.simFrames == 0 || rms(s.simSquares, s.simSamples) < silenceRMS {
		g.log.Warn("no audio from the SIM call; the voice route may not work on this modem", "modem", device)
	}
	if s.tgPackets == 0 {
		g.log.Warn("no audio from the Telegram call", "modem", device)
	}
}

// bridge moves audio both ways until the Telegram call ends, the SIM call ends,
// the line fails or ctx ends; it then calls end to hang up both calls and closes the
// line. It returns why the conversation stopped and how long it lasted.
//
// Uplink: the far end of the SIM call, 20 ms PCM frames, brought to an even level and Opus-encoded at 8 kHz.
// Downlink: Opus from Telegram decoded to 8 kHz, queued briefly and played to the far
// end one frame every 20 ms, so the sound card's buffer never builds up latency.
func (g *Gateway) bridge(ctx context.Context, line Line, level *voice.Leveler, peer Peer, call dbus.ObjectPath,
	end func()) (string, time.Duration, audioStats) {
	// Move audio both ways and watch both calls, each on its own goroutine.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	stopped := make(chan string, 3)
	var stats audioStats
	var workers sync.WaitGroup

	workers.Go(func() {
		stopped <- uplink(line, level, peer, &stats)
	})
	workers.Go(func() {
		stopped <- downlink(ctx, line, peer, &stats)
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
			if g.callEnded(ctx, call) {
				stopped <- "SIM call ended"
				return
			}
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

	// Closing the line unblocks the uplink's read; the context stops the rest. Turning the
	// routing off in the modem can take seconds, so the calls end meanwhile.
	cancel()
	workers.Go(end)
	if err := line.Close(); err != nil {
		g.log.Warn("call audio stream failed", "error", err)
	}
	workers.Wait()
	stats.sim = level.Levels()
	return reason, duration, stats
}

func uplink(line Line, level *voice.Leveler, peer Peer, stats *audioStats) string {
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

func downlink(ctx context.Context, line Line, peer Peer, stats *audioStats) string {
	receiver, err := newReceiver()
	if err != nil {
		return fmt.Sprintf("Opus decoder: %v", err)
	}
	frame := make([]int16, voice.FrameSamples)
	ticker := time.NewTicker(frameTime)
	defer ticker.Stop()
	start, written := time.Now(), 0
	for {
		select {
		case <-ctx.Done():
			return "stopped"
		case packet, ok := <-peer.Receive():
			if !ok {
				return "Telegram audio ended"
			}
			receiver.take(packet, stats)
		case <-ticker.C:
			due := int(time.Since(start) / frameTime)
			written = max(written, due-maxCatchUp)
			for ; written < due; written++ {
				stats.playoutSum += int64(len(receiver.queue.queue))
				stats.playoutFrames++
				stats.tgShortened += int64(receiver.queue.pop(frame))
				if err := line.Write(frame); err != nil {
					return fmt.Sprintf("SIM audio: %v", err)
				}
			}
		}
	}
}
