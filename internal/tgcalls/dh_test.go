package tgcalls

import (
	"math/big"
	"testing"
	"time"

	"github.com/gotd/td/crypto"
)

func TestKnownPrimeIsSafe(t *testing.T) {
	if knownPrime.BitLen() != 8*keySize || !crypto.Prime(knownPrime) || !crypto.Prime(new(big.Int).Rsh(knownPrime, 1)) {
		t.Fatal("the built-in prime is not a 2048-bit safe prime")
	}
}

// firstCheck times the first check of the known group in this process. It runs before any
// test, because gotd remembers the primes that passed.
var firstCheck = func() time.Duration {
	start := time.Now()
	_ = (&dhConfig{g: 3, p: knownPrime}).validate()
	return time.Since(start)
}()

func TestValidateGroup(t *testing.T) {
	// The first call must not wait for a primality test, which takes most of a second even
	// on a fast machine.
	if firstCheck > 200*time.Millisecond {
		t.Fatalf("the known group took %v to check", firstCheck)
	}
	if err := (&dhConfig{g: 3, p: knownPrime}).validate(); err != nil {
		t.Fatal(err)
	}

	// The generator is still checked, and so is any other prime.
	for name, dh := range map[string]dhConfig{
		"generator out of range":  {g: 8, p: knownPrime},
		"generator does not fit":  {g: 2, p: knownPrime},
		"composite of 2048 bits":  {g: 3, p: new(big.Int).Sub(knownPrime, big.NewInt(12))},
		"negative number":         {g: 3, p: big.NewInt(-1)},
		"prime of the wrong size": {g: 3, p: big.NewInt(23)},
	} {
		if err := dh.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
