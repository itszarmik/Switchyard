//go:build !race

package policy

// raceEnabled is set when the tests run with the race detector, which
// slows the timing checks down several times.
const raceEnabled = false
