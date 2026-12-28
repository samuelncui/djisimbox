package jitter

import (
	"math"
	"testing"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/voice"
)

// network plays a simulated call to a receiver: one 20 ms packet of speech per frame, 0.8 s of sound and
// 0.4 s of pause in turn, that arrives when delay says, or not at all when that is negative.
type network struct {
	receiver *Receiver
	// lag is the queue in milliseconds after each frame, silent whether the frame was sound that was missing.
	lag    []int
	silent []bool
	// loud counts the frames played with sound in them, and cut those left out.
	loud, cut int
}

func (n *network) run(t *testing.T, length time.Duration, delay func(at time.Duration) time.Duration) {
	t.Helper()
	receiver, err := NewReceiver()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: 24000})
	if err != nil {
		t.Fatal(err)
	}
	n.receiver = receiver
	arriving := map[int][]Packet{}
	pcm, buffer, ready := make([]int16, voice.FrameSamples), make([]byte, 1276), 0
	for i := range int(length / frameTime) {
		// Send one packet; those behind a late one wait for it, as in a queue on the way.
		for j := range pcm {
			pcm[j] = 0
			if i%60 < 40 {
				pcm[j] = int16(8000 * math.Sin(2*math.Pi*300*float64(i*len(pcm)+j)/voice.SampleRate))
			}
		}
		size, err := enc.Encode(pcm, buffer)
		if err != nil {
			t.Fatal(err)
		}
		if late := delay(time.Duration(i) * frameTime); late >= 0 {
			ready = max(ready, i+int(late/frameTime))
			arriving[ready] = append(arriving[ready], Packet{Sequence: uint16(65500 + i), Opus: append([]byte(nil), buffer[:size]...)})
		}

		// Take what has arrived and play one frame.
		for _, packet := range arriving[i] {
			receiver.Take(packet)
		}
		starved, waiting := receiver.queue.starved, receiver.queue.queue
		sound := len(waiting) >= len(pcm) && maxAbs(waiting[:len(pcm)]) > 4000
		shortened := receiver.Stats.Shortened
		receiver.Next(pcm)
		if receiver.Stats.Shortened > shortened && sound {
			n.cut++
		}
		n.lag = append(n.lag, len(receiver.queue.queue)*1000/voice.SampleRate)
		n.silent = append(n.silent, receiver.queue.starved > starved)
		if maxAbs(pcm) > 4000 {
			n.loud++
		}
	}
}

// average is the mean lag between two moments.
func (n *network) average(from, to time.Duration) int {
	sum, lags := 0, n.lag[int(from/frameTime):int(to/frameTime)]
	for _, lag := range lags {
		sum += lag
	}
	return sum / len(lags)
}

func TestLagFromJitterGoesAwayInPauses(t *testing.T) {
	// The network stalls once for 160 ms. Everything after it is late by as much, until it is caught up.
	var call network
	call.run(t, 24*time.Second, func(at time.Duration) time.Duration {
		if at == 2*time.Second {
			return 160 * time.Millisecond
		}
		return 0
	})
	if after := call.average(3*time.Second, 6*time.Second); after < 140 {
		t.Fatalf("lag right after the stall is %d ms; the test does not stall", after)
	}
	if later := call.average(14*time.Second, 24*time.Second); later > 40 {
		t.Errorf("lag is still %d ms", later)
	}

	// Only pauses were left out.
	if want := 24 * 50 * 40 / 60; call.loud < want-3 || call.cut != 0 {
		t.Errorf("%d frames of sound played, %d left out, %d sent", call.loud, call.cut, want)
	}
	if shortened := call.receiver.Stats.Shortened * 1000 / voice.SampleRate; shortened < 100 || shortened > 180 {
		t.Errorf("shortened by %d ms", shortened)
	}
}

func TestRegularJitterKeepsItsReserve(t *testing.T) {
	// The network stalls for 100 ms every 3 s. Once the queue has grown to bridge that, it stays.
	var call network
	call.run(t, 40*time.Second, func(at time.Duration) time.Duration {
		if at%(3*time.Second) == time.Second {
			return 100 * time.Millisecond
		}
		return 0
	})
	for i, silent := range call.silent[int(5*time.Second/frameTime):] {
		if silent {
			t.Fatalf("ran dry %v into the call", 5*time.Second+time.Duration(i)*frameTime)
		}
	}
}

func TestLostPacketsAreConcealed(t *testing.T) {
	// Every tenth packet is lost, on a network with a little jitter at the start.
	var call network
	call.run(t, 10*time.Second, func(at time.Duration) time.Duration {
		switch {
		case at == 0:
			return 60 * time.Millisecond
		case at%(200*time.Millisecond) == 100*time.Millisecond:
			return -1
		}
		return 0
	})
	if call.receiver.Stats.Lost < 48 || call.receiver.Stats.Lost > 50 || call.receiver.Stats.Late != 0 {
		t.Fatalf("lost %d, late %d", call.receiver.Stats.Lost, call.receiver.Stats.Late)
	}
	if concealed, lost := call.receiver.Stats.Concealed/voice.FrameSamples, call.receiver.Stats.Lost; concealed != lost {
		t.Errorf("concealed %d of %d lost frames", concealed, lost)
	}
	if want := 10 * 50 * 40 / 60; call.loud < want-20 {
		t.Errorf("%d frames of sound played, %d sent", call.loud, want)
	}
}

func TestConcealmentAddsNoLag(t *testing.T) {
	// Without a reserve the lost frame is played as silence before the next packet shows that it was lost.
	var call network
	call.run(t, 10*time.Second, func(at time.Duration) time.Duration {
		if at%(500*time.Millisecond) == 100*time.Millisecond {
			return -1
		}
		return 0
	})
	if lag := call.average(9*time.Second, 10*time.Second); lag > 0 || call.receiver.Stats.Concealed != 0 {
		t.Fatalf("lag %d ms, concealed %d samples", lag, call.receiver.Stats.Concealed)
	}
}

func TestPacketNumbers(t *testing.T) {
	receiver, err := NewReceiver()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := opus.NewEncoder(opus.EncoderConfig{SampleRate: voice.SampleRate, Channels: 1, Bitrate: 24000})
	if err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 1276)
	size, err := enc.Encode(make([]int16, voice.FrameSamples), buffer)
	if err != nil {
		t.Fatal(err)
	}

	// Each number, with how many packets count as lost and late up to and including it.
	for _, step := range []struct {
		sequence   uint16
		lost, late int64
	}{
		{65534, 0, 0}, {65535, 0, 0}, {0, 0, 0}, // The count goes around.
		{2, 1, 0}, {1, 1, 1}, {2, 1, 2}, {3, 1, 2}, // One comes after the next, one twice.
		{40000, 1, 2}, {40001, 1, 2}, // A new count loses nothing.
		{39000, 1, 2}, {39001, 1, 2},
	} {
		receiver.Take(Packet{Sequence: step.sequence, Opus: buffer[:size]})
		stats := receiver.Stats
		if stats.Lost != step.lost || stats.Late != step.late {
			t.Fatalf("packet %d: lost %d, late %d", step.sequence, stats.Lost, stats.Late)
		}
	}
}

func TestPlayoutBoundsLatency(t *testing.T) {
	var q playout
	packet := make([]int16, 480) // 60 ms
	for i := range packet {
		packet[i] = int16(i + 1)
	}
	// Up to playoutMax queues without loss.
	for range 4 {
		if dropped := q.push(packet); dropped != 0 {
			t.Fatalf("dropped %d samples within the bound", dropped)
		}
	}
	// One more packet goes past it: the oldest audio goes, down to playoutTrim.
	if dropped := q.push(packet); dropped != 5*480-playoutTrim || len(q.queue) != playoutTrim {
		t.Fatalf("dropped %d, queued %d", dropped, len(q.queue))
	}
	// The newest audio is kept, in order.
	frame := make([]int16, voice.FrameSamples)
	q.pop(frame)
	if frame[0] != packet[0] || frame[len(frame)-1] != packet[len(frame)-1] {
		t.Fatalf("frame starts %d, ends %d", frame[0], frame[len(frame)-1])
	}
	// Running dry pads with silence.
	q.queue = q.queue[:10]
	q.pop(frame)
	if frame[9] == 0 || frame[10] != 0 || frame[len(frame)-1] != 0 || len(q.queue) != 0 {
		t.Fatalf("frame %v, queued %d", frame[8:12], len(q.queue))
	}
}

func maxAbs(pcm []int16) int {
	peak := 0
	for _, s := range pcm {
		peak = max(peak, int(s), -int(s))
	}
	return peak
}
