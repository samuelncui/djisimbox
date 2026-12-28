package voice

import (
	"math"
	"math/rand/v2"
	"testing"
)

// line makes the sound of a call: noise all the time, and words of 300 ms with pauses of 200 ms while speech is set.
type line struct {
	random *rand.Rand
	frame  int
}

func newLine() *line { return &line{random: rand.New(rand.NewPCG(1, 2))} }

func (l *line) next(speech, noise float64) []int16 {
	frame := make([]int16, FrameSamples)
	word := l.frame%25 < 15
	for i := range frame {
		v := l.random.NormFloat64() * noise
		if word {
			v += speech * math.Sqrt2 * math.Sin(2*math.Pi*300*float64(l.frame*FrameSamples+i)/SampleRate)
		}
		frame[i] = int16(max(-32768, min(32767, v)))
	}
	l.frame++
	return frame
}

func level(frame []int16) float64 {
	sum := 0.0
	for _, s := range frame {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(frame)))
}

// play runs seconds of a call through the leveler and returns the levels of the words and pauses of its last second.
func play(lv *Leveler, l *line, seconds int, speech, noise float64) (words, pauses float64) {
	for i := range seconds * 50 {
		word := l.frame%25 < 15
		frame := l.next(speech, noise)
		lv.Apply(frame)
		if i < (seconds-1)*50 {
			continue
		}
		if word {
			words = max(words, level(frame))
		} else {
			pauses = max(pauses, level(frame))
		}
	}
	return words, pauses
}

func TestLevelerEvensOutSpeech(t *testing.T) {
	for _, test := range []struct{ speech, noise, least, most float64 }{
		{speech: 390, noise: 5, least: 850, most: 1150},
		{speech: 100, noise: 2, least: 850, most: 1150},
		{speech: 1000, noise: 10, least: 850, most: 1150},
		// Loud speech is left as it is, and noisy speech is raised only as far as its noise allows.
		{speech: 6000, noise: 10, least: 5500, most: 6500},
		{speech: 390, noise: 25, least: 600, most: 900},
	} {
		var lv Leveler
		words, pauses := play(&lv, newLine(), 6, test.speech, test.noise)
		if words < test.least || words > test.most {
			t.Errorf("speech at %v over noise at %v comes out at %.0f", test.speech, test.noise, words)
		}
		if pauses > noiseLevel*1.3 {
			t.Errorf("noise at %v below speech at %v comes out at %.0f", test.noise, test.speech, pauses)
		}
	}
}

func TestLevelerHearsQuietSpeechFromTheStart(t *testing.T) {
	var lv Leveler
	words, _ := play(&lv, newLine(), 1, 200, 5)
	if words < 750 {
		t.Errorf("the first second comes out at %.0f", words)
	}
}

func TestLevelerLeavesPausesAlone(t *testing.T) {
	// Silence stays silence, which is how a line without sound is recognized.
	var lv Leveler
	for range 500 {
		frame := make([]int16, FrameSamples)
		lv.Apply(frame)
		if level(frame) != 0 {
			t.Fatal("silence got a sound")
		}
	}

	// Nobody speaking for a long time does not raise the noise, nor lose the gain that was found.
	l := newLine()
	lv = Leveler{}
	play(&lv, l, 6, 200, 4)
	found := lv.Levels().Gain
	_, pauses := play(&lv, l, 30, 0, 4)
	if got := lv.Levels().Gain; got != found || pauses > 4*found*1.4 {
		t.Errorf("gain %v became %v, noise %.0f", found, got, pauses)
	}
}

func TestLevelerDoesNotRaiseNoise(t *testing.T) {
	for name, zeros := range map[string]func(frame int) bool{
		"nobody speaks":           func(int) bool { return false },
		"after digital silence":   func(frame int) bool { return frame < 25 },
		"with gaps in the stream": func(frame int) bool { return frame%75 == 0 },
	} {
		for _, noise := range []float64{40, 60, 300} {
			var lv Leveler
			l := newLine()
			loudest := 0.0
			for i := range 20 * 50 {
				frame := l.next(0, noise)
				if zeros(i) {
					clear(frame)
				}
				lv.Apply(frame)
				if i >= 200 { // Four seconds, with two to know the noise.
					loudest = max(loudest, level(frame))
				}
			}
			if most := max(noiseLevel, noise) * 1.5; loudest > most {
				t.Errorf("%s: noise at %v comes out at %.0f", name, noise, loudest)
			}
		}
	}
}

func TestLevelerDoesNotDistort(t *testing.T) {
	// A caller who was quiet shouts: not one sample is cut off.
	var lv Leveler
	l := newLine()
	play(&lv, l, 6, 100, 2)
	for range 25 {
		frame := l.next(9000, 2)
		lv.Apply(frame)
		for _, s := range frame {
			if s == math.MaxInt16 || s == math.MinInt16 {
				t.Fatal("distorted")
			}
		}
	}

	// And stays understandable once quiet again.
	if words, _ := play(&lv, l, 8, 300, 2); words < 600 {
		t.Errorf("quiet speech after a shout comes out at %.0f", words)
	}
}

func TestLevels(t *testing.T) {
	var lv Leveler
	if got := lv.Levels(); got != (Levels{}) {
		t.Errorf("before any sound %+v", got)
	}
	play(&lv, newLine(), 6, 390, 5)
	if got := lv.Levels(); got.Loudest < 380 || got.Loudest > 400 || got.Noise < 3 || got.Noise > 6 || got.Gain < 2.2 || got.Gain > 2.9 {
		t.Errorf("%+v", got)
	}
}
