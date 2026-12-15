//go:build darwin || linux

package network

import (
	"fmt"
	"math"
	"math/rand/v2"
)

// Darwin has two automatic ranges. Linux supplies one, leaving the other empty.
func selectTemporaryPort(firstUnprivileged int, automatic [2][2]int) (int, error) {
	// Select uniformly among the allowed ports even when the ranges overlap.
	// The caller checks the selected port with a real bind and retries collisions.
	var gaps [3][2]int
	if automatic[1][0] < automatic[0][0] {
		automatic[0], automatic[1] = automatic[1], automatic[0]
	}
	next := firstUnprivileged
	for i, interval := range automatic {
		gaps[i] = [2]int{next, min(interval[0], math.MaxUint16+1)}
		next = max(next, interval[1]+1)
	}
	gaps[2] = [2]int{next, math.MaxUint16 + 1}
	available := 0
	for _, gap := range gaps {
		available += max(0, gap[1]-gap[0])
	}
	if available == 0 {
		return 0, fmt.Errorf("automatic TCP ranges cover every unprivileged port")
	}
	offset := rand.IntN(available) // #nosec G404 -- scheduling, not a credential
	for _, gap := range gaps[:2] {
		size := max(0, gap[1]-gap[0])
		if offset < size {
			return gap[0] + offset, nil
		}
		offset -= size
	}
	return gaps[2][0] + offset, nil
}
