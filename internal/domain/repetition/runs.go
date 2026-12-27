package repetition

import (
	"hash/maphash"
	"math/bits"
)

// run is a tandem repeat: texts[start:end] repeats its first period words,
// the last time possibly cut off.
type run struct{ start, end, period int }

// runs finds every sequence of at most MaximumPattern words that is there at
// least MinimumRepeats times in a row, by its shortest period.
//
// For a period p only the blocks that start at a multiple of p are compared,
// each with the block after it: a repetition of three or more always holds
// two such blocks. A rolling hash makes a comparison cost the same whatever
// p is, so all periods together take a few steps a word instead of one step
// for every word and period.
func runs(texts []string) []run {
	h := newHashes(texts)
	var found []run
	// covering[i] is the last run found that holds word i, or -1.
	covering := make([]int, len(texts))
	for i := range covering {
		covering[i] = -1
	}
	for period := 1; period <= MaximumPattern && MinimumRepeats*period <= len(texts); period++ {
		for i := 0; i+2*period <= len(texts); i += period {
			if c := covering[i]; c >= 0 && period%found[c].period == 0 && i+2*period <= found[c].end {
				// The same repetition, seen as a multiple of its period.
				i += (found[c].end - 2*period - i) / period * period
				continue
			}
			// The hash only finds candidates; the words decide.
			if h.block(i, period) != h.block(i+period, period) || !same(texts, i, period) {
				continue
			}
			start, end := i, i+2*period
			for start > 0 && texts[start-1] == texts[start-1+period] {
				start--
			}
			for end < len(texts) && texts[end] == texts[end-period] {
				end++
			}
			if end-start >= MinimumRepeats*period {
				for k := start; k < end; k++ {
					covering[k] = len(found)
				}
				found = append(found, run{start: start, end: end, period: period})
			}
			// Later blocks up to here would give the same run again.
			i += max(0, (end-2*period-i)/period*period)
		}
	}
	return found
}

func same(texts []string, at, length int) bool {
	for k := at; k < at+length; k++ {
		if texts[k] != texts[k+length] {
			return false
		}
	}
	return true
}

// hashes are the prefix values of a polynomial hash of the words, modulo the
// prime 2^61-1. The seed is new for every scan: a transcript cannot be made
// to collide, and a collision would only cost a comparison.
type hashes struct {
	prefix []uint64
	power  [MaximumPattern + 1]uint64
}

const modulus = 1<<61 - 1

func newHashes(texts []string) *hashes {
	seed := maphash.MakeSeed()
	base := maphash.String(seed, "base")%(modulus-2) + 2
	h := &hashes{prefix: make([]uint64, len(texts)+1)}
	h.power[0] = 1
	for i := 1; i < len(h.power); i++ {
		h.power[i] = multiply(h.power[i-1], base)
	}
	for i, text := range texts {
		h.prefix[i+1] = (multiply(h.prefix[i], base) + maphash.String(seed, text)%modulus) % modulus
	}
	return h
}

func (h *hashes) block(at, length int) uint64 {
	return (h.prefix[at+length] + modulus - multiply(h.prefix[at], h.power[length])) % modulus
}

func multiply(a, b uint64) uint64 {
	high, low := bits.Mul64(a, b)
	return bits.Rem64(high, low, modulus)
}
