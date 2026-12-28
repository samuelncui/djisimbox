// Package jitter turns the Opus packets of a call, which come at uneven times, or late, or not at all, into
// sound at an even pace with as little delay as they allow.
package jitter

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/tphakala/go-opus/opus"

	"github.com/samuelncui/djisimbox/internal/voice"
)

const (
	// frameTime is one frame of voice.FrameSamples.
	frameTime = 20 * time.Millisecond
	// playoutMax bounds the audio waiting to be played. A burst beyond
	// it, such as the audio queued while the far end was ringing or after a network
	// stall, is cut back to playoutTrim by dropping the oldest samples.
	playoutMax  = voice.SampleRate * 240 / 1000
	playoutTrim = voice.SampleRate * 120 / 1000
	// playoutSpare is what stays in reserve when unused audio is taken out of the queue.
	playoutSpare = voice.SampleRate * 20 / 1000
	// playoutWatch is half of the time over which the queue must not have needed its reserve.
	playoutWatch = int(5 * time.Second / frameTime)
	// concealMax bounds the sound made up for lost packets; a longer gap would only drone.
	concealMax = voice.SampleRate * 120 / 1000
	// A packet up to lateMax behind is late or a repetition, and one up to gapMax ahead follows lost
	// ones; anything else is a new count (RFC 3550, A.1).
	lateMax = 100
	gapMax  = 3000
)

// Packet is one Opus packet of a call with its RTP sequence number.
type Packet struct {
	Sequence uint16
	Opus     []byte
}

// Stats counts what came and what had to be done about it; sizes are in samples.
type Stats struct {
	// Packets came in all, Bad of them damaged and Late of them after their place was filled; Lost never came.
	Packets, Bad, Late, Lost int64
	// Samples were decoded, and Squares adds up their squares.
	Samples int64
	Squares float64
	// Dropped was too much to keep, Concealed was made up for lost packets, and Shortened are pauses left out
	// to catch up after jitter.
	Dropped, Concealed, Shortened int64
	// Queued adds up what was waiting at each of the frames played.
	Queued, Frames int64
}

// Receiver decodes the packets of a call into a playout queue. Its methods belong to one goroutine.
type Receiver struct {
	Stats Stats

	dec   *opus.Decoder
	queue playout
	pcm   []int16
	// next is the sequence number expected next, and last how many samples the last packet had; 0 before the first.
	next uint16
	last int
}

// NewReceiver makes a receiver for one call.
func NewReceiver() (*Receiver, error) {
	dec, err := opus.NewDecoder(voice.SampleRate, 1)
	if err != nil {
		return nil, err
	}
	return &Receiver{dec: dec, pcm: make([]int16, voice.SampleRate*120/1000)}, nil // The longest Opus packet, 120 ms.
}

// Take queues one packet, after sound made up for those lost before it.
func (r *Receiver) Take(p Packet) {
	// Leave out what comes too late: its place is already filled.
	r.Stats.Packets++
	ahead := int(int16(p.Sequence - r.next))
	if r.last > 0 && ahead < 0 && ahead >= -lateMax {
		r.Stats.Late++
		return
	}
	if r.last > 0 && ahead > 0 && ahead <= gapMax {
		r.Stats.Lost += int64(ahead)
		r.conceal(ahead, p.Opus)
	}
	r.next = p.Sequence + 1

	// A damaged packet is skipped; the next one resynchronizes.
	n, err := r.dec.Decode(p.Opus, r.pcm)
	if err != nil || n <= 0 {
		r.Stats.Bad++
		return
	}
	r.last = n
	for _, s := range r.pcm[:n] {
		r.Stats.Squares += float64(s) * float64(s)
	}
	r.Stats.Samples += int64(n)
	r.Stats.Dropped += int64(r.queue.push(r.pcm[:n]))
}

// conceal makes up sound for lost packets, the last of them from what the next packet repeats of it, if it
// does. It fills only the end of a long gap, and only what was not already played as silence: more would make
// the call lag.
func (r *Receiver) conceal(lost int, next []byte) {
	fill := min(lost*r.last-r.queue.starved, concealMax)
	for chunk := (fill + r.last - 1) / r.last; chunk > 0; chunk-- {
		decode, packet := r.dec.Decode, []byte(nil)
		if chunk == 1 {
			decode, packet = r.dec.DecodeFEC, next
		}
		n, err := decode(packet, r.pcm[:r.last])
		if err != nil || n != r.last {
			return
		}
		keep := min(n, fill-(chunk-1)*r.last)
		r.Stats.Concealed += int64(keep)
		r.Stats.Dropped += int64(r.queue.push(r.pcm[n-keep : n]))
	}
}

// Next fills frame with the sound to play now, or silence.
func (r *Receiver) Next(frame []int16) {
	r.Stats.Queued += int64(len(r.queue.queue))
	r.Stats.Frames++
	r.Stats.Shortened += int64(r.queue.pop(frame))
}

// maxCatchUp frames are played at once after the player fell behind; more would only add latency in the
// buffer of a sound card.
const maxCatchUp = 2

// Pace tells how many frames are due, one every 20 ms since it was started.
type Pace struct {
	start time.Time
	done  int
}

// StartPace begins to count now.
func StartPace() Pace { return Pace{start: time.Now()} }

// Due returns how many frames to play now, which then count as played. After a delay it leaves some out.
func (p *Pace) Due() int {
	due := int(time.Since(p.start) / frameTime)
	p.done = max(p.done, due-maxCatchUp)
	count := due - p.done
	p.done = due
	return count
}

// Play plays packets through write, a frame every 20 ms, until ctx ends, packets closes or write fails. It fails
// with ErrEnded when packets closed.
func (r *Receiver) Play(ctx context.Context, packets <-chan Packet, write func([]int16) error) error {
	frame := make([]int16, voice.FrameSamples)
	ticker := time.NewTicker(frameTime)
	defer ticker.Stop()
	pace := StartPace()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case packet, ok := <-packets:
			if !ok {
				return ErrEnded
			}
			r.Take(packet)
		case <-ticker.C:
			for range pace.Due() {
				r.Next(frame)
				if err := write(frame); err != nil {
					return err
				}
			}
		}
	}
}

// ErrEnded means that no more packets come.
var ErrEnded = errors.New("no more sound")

// playout is the decoded audio waiting to be played. How much waits is how far the call lags,
// and also what a late packet can be bridged with. The queue grows by itself when packets come late, because
// the silence played meanwhile pushes everything after it back; it shrinks in pauses of speech, once it has
// not needed that much for a while.
type playout struct {
	queue []int16
	// starved counts the silence played since the last push because nothing was queued.
	starved int
	// least and before are the fewest samples left after a frame, in the last watched frames and in the
	// playoutWatch frames before those; watched counts up to playoutWatch.
	least, before, watched int
	// loud follows the loudest frames and falls slowly.
	loud float64
}

// push queues decoded audio and reports how many of the oldest samples it dropped
// to keep the queue within playoutMax.
func (p *playout) push(pcm []int16) int {
	p.starved = 0
	p.queue = append(p.queue, pcm...)
	if len(p.queue) <= playoutMax {
		return 0
	}
	dropped := len(p.queue) - playoutTrim
	p.discard(dropped)
	p.before, p.watched = 0, 0 // What was watched is about a longer queue.
	return dropped
}

// pop fills frame with the oldest queued audio and pads it with silence. It reports how many samples it left
// out before that to make up for lag.
func (p *playout) pop(frame []int16) int {
	left := 0
	if len(p.queue) >= len(frame) && p.quiet(p.queue[:len(frame)]) && p.unused() >= len(frame) {
		left = len(frame)
		p.discard(left)
		p.least -= left
		p.before -= left
	}
	n := copy(frame, p.queue)
	clear(frame[n:])
	p.discard(n)
	p.starved += len(frame) - n

	// Watch how low the queue gets.
	if p.watched == playoutWatch {
		p.before, p.watched = p.least, 0
	}
	if p.watched == 0 || len(p.queue) < p.least {
		p.least = len(p.queue)
	}
	p.watched++
	return left
}

// unused is how much of the queue has not been needed for at least playoutWatch frames, beyond a reserve.
func (p *playout) unused() int { return min(p.least, p.before) - playoutSpare }

// quiet reports whether the next frame is a pause in speech: well below the loudest recent ones.
func (p *playout) quiet(frame []int16) bool {
	sum := 0.0
	for _, s := range frame {
		sum += float64(s) * float64(s)
	}
	level := math.Sqrt(sum / float64(len(frame)))
	p.loud = max(level, p.loud*0.999)
	return level < max(100, p.loud/10)
}

func (p *playout) discard(n int) { p.queue = append(p.queue[:0], p.queue[n:]...) }
