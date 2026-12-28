package voice

import (
	"math"
	"sync"
)

// The Leveler works like the adaptive digital controller of WebRTC's AGC2 (modules/audio_processing/agc2), and
// raises its gain as fast. Levels are root mean squares of 16-bit samples.
const (
	// speechLevel is what the louder parts of speech are brought to, -30 dBFS. The AI loses words of a caller
	// who is much quieter, and hears one at this level as well as a louder one, while more gain would only raise
	// the noise and the echo with the speech.
	speechLevel = 1000
	// noiseLevel is the most that the noise between words is raised to, -56 dBFS.
	noiseLevel = 50
	// startGain is the gain until speech was heard; the modems deliver it quiet.
	startGain = 4
	// maxGain also bounds what becomes of an echo of the other side, which looks like someone speaking quietly.
	maxGain = 10
	// gainRise is 6 dB a second, which nobody notices, and gainFall 1 dB a frame, because too loud is worse.
	gainRise = 1.0139
	gainFall = 1.122
	// maxSample is what a frame's peak is held below.
	maxSample = 32000
	// Speech is at least speechFloor, and speechOverNoise times the quietest of the last noiseFrames frames.
	speechFloor     = 30
	speechOverNoise = 3
	noiseFrames     = 100
)

// Leveler brings the far end of a call to an even level that is easy to follow, whatever level the network and the modem
// deliver it at. It is made for one call.
type Leveler struct {
	mu   sync.Mutex
	gain float64
	// speech follows the louder frames of speech; 0 before the first.
	speech float64
	// recent holds the levels of the last frames, next is the oldest of them, and frames counts all.
	recent [noiseFrames]float64
	next   int
	frames int

	loudest float64
}

// Levels describes the sound of a call before the gain.
type Levels struct {
	// Loudest is the level of the loudest frame, and Noise that of the pauses lately.
	Loudest, Noise int
	// Gain is what the sound is multiplied by.
	Gain float64
}

// Apply amplifies the next FrameSamples samples in place.
func (l *Leveler) Apply(frame []int16) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.frames == 0 {
		l.gain = startGain
	}

	// Measure the frame.
	sum, peak := 0.0, 0.0
	for _, s := range frame {
		v := float64(s)
		sum += v * v
		peak = max(peak, math.Abs(v))
	}
	if peak == 0 {
		return // Nothing to amplify, and it says nothing about the noise of the line.
	}
	level := math.Sqrt(sum / float64(max(len(frame), 1)))
	l.loudest = max(l.loudest, level)
	l.recent[l.next] = level
	l.next = (l.next + 1) % noiseFrames
	l.frames++

	// Follow the speech, in proportion as loudness is heard: up at once, down only over a few seconds of it.
	noise := l.noise()
	speaking := level >= speechFloor && level > speechOverNoise*noise
	if speaking {
		weight := 0.01
		if level > l.speech {
			weight = 0.2
		}
		if l.speech == 0 {
			l.speech = level
		}
		l.speech *= math.Pow(level/l.speech, weight)
	}

	// Move towards the gain it needs, up only while there is speech, so that pauses do not swell. The noise is
	// known once there was time for a pause, even when nobody has spoken.
	before := l.gain
	if l.speech > 0 || l.frames >= noiseFrames {
		want := l.gain
		if l.speech > 0 {
			want = min(speechLevel/l.speech, maxGain)
		}
		want = max(min(want, noiseLevel/noise), 1)
		if want < l.gain {
			l.gain = max(want, l.gain/gainFall)
		} else if speaking {
			l.gain = min(want, l.gain*gainRise)
		}
	}
	if peak*max(before, l.gain) > maxSample {
		l.gain = maxSample / peak
		before = l.gain
	}

	// Change it smoothly across the frame.
	for i, s := range frame {
		gain := before + (l.gain-before)*float64(i+1)/float64(len(frame))
		frame[i] = int16(max(math.MinInt16, min(math.MaxInt16, math.Round(float64(s)*gain))))
	}
}

// noise is the quietest of the recent frames: speech pauses more often than that.
func (l *Leveler) noise() float64 {
	quietest := math.Inf(1)
	for _, level := range l.recent[:min(l.frames, noiseFrames)] {
		quietest = min(quietest, level)
	}
	return quietest
}

// Levels tells how loud the call has been so far.
func (l *Leveler) Levels() Levels {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.frames == 0 {
		return Levels{}
	}
	return Levels{Loudest: int(l.loudest), Noise: int(l.noise()), Gain: math.Round(l.gain*10) / 10}
}
