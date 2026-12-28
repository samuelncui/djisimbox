package assistant

import "math"

const (
	// The model speaks at 24 kHz, and the telephone takes 8 kHz.
	speechRate = 24000
	decimation = speechRate / 8000
	// cutoff leaves out what 8 kHz cannot carry, which would come back as noise.
	cutoff     = 3500
	filterTaps = 127
)

var filter = lowPass()

// lowPass is a windowed-sinc filter that passes up to cutoff.
func lowPass() [filterTaps]float64 {
	var taps [filterTaps]float64
	sum := 0.0
	for i := range taps {
		x := float64(i - filterTaps/2)
		taps[i] = 2 * cutoff / float64(speechRate)
		if x != 0 {
			taps[i] = math.Sin(2*math.Pi*cutoff/speechRate*x) / (math.Pi * x)
		}
		taps[i] *= 0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/(filterTaps-1)) // Hamming window.
		sum += taps[i]
	}
	for i := range taps {
		taps[i] /= sum
	}
	return taps
}

// resampler turns the model's speech into telephone sound, across the pieces it comes in.
type resampler struct {
	// pending is the input that the next outputs still need.
	pending []int16
}

func (r *resampler) convert(pcm []int16) []int16 {
	r.pending = append(r.pending, pcm...)
	var out []int16
	start := 0
	for ; start+filterTaps <= len(r.pending); start += decimation {
		sum := 0.0
		for i, tap := range filter {
			sum += tap * float64(r.pending[start+i])
		}
		out = append(out, int16(max(math.MinInt16, min(math.MaxInt16, math.Round(sum)))))
	}
	r.pending = append(r.pending[:0], r.pending[start:]...)
	return out
}
