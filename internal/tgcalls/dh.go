package tgcalls

import (
	"context"
	"crypto/sha1" //nolint:gosec // SHA-1 is mandated by the Telegram call-key fingerprint scheme.
	"crypto/sha256"
	"io"
	"math/big"

	"github.com/go-faster/errors"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/tg"
)

// keySize is the byte length of the DH prime, exponents and shared key.
//
// Telegram phone calls use a 2048-bit (256-byte) group.
const keySize = 256

var (
	bigOne = big.NewInt(1)
	bigTwo = big.NewInt(2)

	// dhValueMargin is 2^{2048-64}: public values must lie in
	// (dhValueMargin, p - dhValueMargin).
	dhValueMargin = new(big.Int).Lsh(bigOne, keySize*8-64)

	// knownPrime is the prime Telegram uses, which TDLib has built in as well. Testing a
	// prime takes a small board several seconds, while the user waits for the call.
	knownPrime, _ = new(big.Int).SetString("c71caeb9c6b1c9048e6c522f70f13f73980d40238e3e21c14934d037563d930f"+
		"48198a0aa7c14058229493d22530f4dbfa336f6e0ac925139543aed44cce7c3720fd51f69458705ac68cd4fe6b6b13ab"+
		"dc9746512969328454f18faf8c595f642477fe96bb2a941d5bcd1d4ac8cc49880708fa9b378e3c4f3a9060bee67cf9a4"+
		"a4a695811051907e162753b56b0f6b410dba74d8a84b2a14b3144e0ef1284754fd17ed950d5965b4b9dd46582db1178d"+
		"169c6bc465b0d6ff9ca3928fef5b9ae4e418fc15e83ebea0f87fa9ff5eed70050ded2849f47bf959d956850ce929851f"+
		"0d8115f635b105ee2e4e15d04b2454bf6f4fadf034b10403119cd8e3b92fcc5b", 16)
)

// dhConfig holds the Diffie-Hellman group used for a call, as returned by
// messages.getDhConfig.
type dhConfig struct {
	g int
	p *big.Int
}

// getDHConfig fetches and validates the current DH configuration.
func getDHConfig(ctx context.Context, api *tg.Client) (*dhConfig, []byte, error) {
	cfg, err := api.MessagesGetDhConfig(ctx, &tg.MessagesGetDhConfigRequest{
		Version:      0,
		RandomLength: keySize,
	})
	if err != nil {
		return nil, nil, errors.Wrap(err, "get dh config")
	}
	obj, ok := cfg.(*tg.MessagesDhConfig)
	if !ok {
		// messages.dhConfigNotModified is only returned when a non-zero
		// version is supplied; with version 0 we always get the full config.
		return nil, nil, errors.Errorf("unexpected dh config %T", cfg)
	}
	dh := &dhConfig{g: obj.G, p: new(big.Int).SetBytes(obj.P)}
	if err := dh.validate(); err != nil {
		return nil, nil, err
	}
	return dh, obj.Random, nil
}

// validate checks the group like the official clients: p is a 2048-bit safe
// prime (p and (p-1)/2 are prime) and g is 2..7 and generates the subgroup of
// order (p-1)/2 (the p mod 4g condition). CheckDH remembers a prime that passed.
func (dh *dhConfig) validate() error {
	if dh.p.Sign() <= 0 {
		return errors.New("dh prime is not positive")
	}
	check := crypto.CheckDH
	if dh.p.Cmp(knownPrime) == 0 {
		check = crypto.CheckGP
	}
	if err := check(dh.g, dh.p); err != nil {
		return errors.Wrap(err, "check dh group")
	}
	return nil
}

// randomExp returns a random secret exponent in [2, p-2] together with
// g^exp mod p, mixing the caller-provided server random with locally read
// randomness as recommended by Telegram.
func (dh *dhConfig) randomExp(rnd io.Reader, serverRandom []byte) (exp, pub *big.Int, err error) {
	buf := make([]byte, keySize)
	for range 16 {
		if _, err := io.ReadFull(rnd, buf); err != nil {
			return nil, nil, errors.Wrap(err, "read random")
		}
		// Mix in the server-provided random so neither side fully controls it.
		if len(serverRandom) == len(buf) {
			for i := range buf {
				buf[i] ^= serverRandom[i]
			}
		}
		exp = new(big.Int).SetBytes(buf)
		// exp = 2 + (exp mod (p-3)) lands in [2, p-2].
		exp.Mod(exp, new(big.Int).Sub(dh.p, big.NewInt(3)))
		exp.Add(exp, bigTwo)

		pub = new(big.Int).Exp(big.NewInt(int64(dh.g)), exp, dh.p)
		if dh.checkValue(pub) == nil {
			return exp, pub, nil
		}
	}
	return nil, nil, errors.New("failed to generate valid dh exponent")
}

// checkValue ensures a received or computed public value lies in (1, p-1)
// and, as recommended by Telegram and enforced by TDLib, in
// (2^{2048-64}, p - 2^{2048-64}).
func (dh *dhConfig) checkValue(v *big.Int) error {
	if v.Cmp(bigOne) <= 0 {
		return errors.New("dh value too small")
	}
	if v.Cmp(new(big.Int).Sub(dh.p, bigOne)) >= 0 {
		return errors.New("dh value too large")
	}
	if !crypto.InRange(v, dhValueMargin, new(big.Int).Sub(dh.p, dhValueMargin)) {
		return errors.New("dh value outside of the safety range")
	}
	return nil
}

// computeKey derives the 256-byte shared key and its 64-bit fingerprint from
// the peer's public value and our secret exponent.
func (dh *dhConfig) computeKey(peerPub []byte, exp *big.Int) (key []byte, fingerprint int64, err error) {
	pub := new(big.Int).SetBytes(peerPub)
	if err := dh.checkValue(pub); err != nil {
		return nil, 0, errors.Wrap(err, "peer public value")
	}
	key = pad(new(big.Int).Exp(pub, exp, dh.p))
	return key, keyFingerprint(key), nil
}

// keyFingerprint is the low 64 bits of SHA1(key), little-endian, matching the
// key_fingerprint sent in phone.confirmCall.
func keyFingerprint(key []byte) int64 {
	sum := sha1.Sum(key) //nolint:gosec // Mandated by the protocol.
	tail := sum[len(sum)-8:]
	var fp int64
	for i := range 8 {
		fp |= int64(tail[i]) << (uint(i) * 8)
	}
	return fp
}

// gAHash returns SHA256(g_a), the commitment the caller publishes before the
// callee reveals g_b.
func gAHash(gA []byte) []byte {
	sum := sha256.Sum256(gA)
	return sum[:]
}

// pad left-pads the big-endian bytes of n to keySize bytes.
func pad(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) >= keySize {
		return b
	}
	out := make([]byte, keySize)
	copy(out[keySize-len(b):], b)
	return out
}
