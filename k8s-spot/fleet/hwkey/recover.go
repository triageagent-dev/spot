// Copyright (c) Triage Agent Authors.
// SPDX-License-Identifier: Apache-2.0

package hwkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"errors"
	"math/big"
)

// recoverP256 finds the public key of a P-256 signing key from what it
// signs, for a chip whose key store does not hand the public part out. An
// ECDSA signature fits two public keys; a second signature leaves the one
// both fit, and a third must verify with it. sign returns r and s over a
// digest.
func recoverP256(sign func(digest []byte) (r, s *big.Int, err error)) (*ecdsa.PublicKey, error) {
	var sets [2][]*ecdsa.PublicKey
	for i := range sets {
		digest := sha256.Sum256([]byte{'h', 'w', 'k', 'e', 'y', byte(i)})
		r, s, err := sign(digest[:])
		if err != nil {
			return nil, err
		}
		sets[i] = candidates(digest[:], r, s)
	}
	check := sha256.Sum256([]byte("hwkey check"))
	r, s, err := sign(check[:])
	if err != nil {
		return nil, err
	}
	for _, a := range sets[0] {
		for _, b := range sets[1] {
			if a.Equal(b) && ecdsa.Verify(a, check[:], r, s) {
				return a, nil
			}
		}
	}
	return nil, errors.New("the public key could not be derived from the key's signatures")
}

// candidates returns the public keys that a signature (r, s) over digest
// fits: Q = r^-1 (s R - e G) for each point R whose x is r.
func candidates(digest []byte, r, s *big.Int) []*ecdsa.PublicKey {
	curve := elliptic.P256()
	p := curve.Params()
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(p.N) >= 0 || s.Cmp(p.N) >= 0 {
		return nil
	}
	// y^2 = x^3 - 3x + b
	x := new(big.Int).Set(r)
	y2 := new(big.Int).Exp(x, big.NewInt(3), p.P)
	y2.Sub(y2, new(big.Int).Mul(x, big.NewInt(3)))
	y2.Add(y2, p.B)
	y2.Mod(y2, p.P)
	y := new(big.Int).ModSqrt(y2, p.P)
	if y == nil {
		return nil
	}
	e := new(big.Int).SetBytes(digest)
	rInv := new(big.Int).ModInverse(r, p.N)
	u1 := new(big.Int).Mul(e, rInv)
	u1.Neg(u1).Mod(u1, p.N)
	u2 := new(big.Int).Mul(s, rInv)
	u2.Mod(u2, p.N)
	var out []*ecdsa.PublicKey
	for _, ry := range []*big.Int{y, new(big.Int).Sub(p.P, y)} {
		//nolint:staticcheck // point arithmetic on a public value; no other API in the standard library
		x1, y1 := curve.ScalarBaseMult(u1.Bytes())
		//nolint:staticcheck // as above
		x2, y2 := curve.ScalarMult(x, ry, u2.Bytes())
		//nolint:staticcheck // as above
		qx, qy := curve.Add(x1, y1, x2, y2)
		//nolint:staticcheck // as above
		if qx.Sign() == 0 && qy.Sign() == 0 || !curve.IsOnCurve(qx, qy) {
			continue
		}
		if pub, err := publicP256(qx, qy); err == nil {
			out = append(out, pub)
		}
	}
	return out
}

// publicP256 makes the public key of two coordinates.
func publicP256(x, y *big.Int) (*ecdsa.PublicKey, error) {
	raw := make([]byte, 65)
	raw[0] = 4 // uncompressed point
	x.FillBytes(raw[1:33])
	y.FillBytes(raw[33:65])
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
}
