package crypt

import (
	"fmt"
	"io"
)

// NonceSize is the 24-byte NaCl XSalsa20-Poly1305 nonce length.
const NonceSize = 24

// Nonce is a 24-byte little-endian counter used per 64 KiB block.
type Nonce [NonceSize]byte

func readNonce(r io.Reader) (Nonce, error) {
	var n Nonce
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return Nonce{}, fmt.Errorf("short read of nonce: %w", err)
	}
	return n, nil
}

// Increment advances the 24-byte little-endian nonce by 1, wrapping on overflow.
func (n *Nonce) Increment() {
	n.carryFrom(0)
}

// Add advances the 24-byte little-endian nonce by delta, wrapping on overflow.
func (n *Nonce) Add(delta uint64) {
	var carry uint16
	for i := range 8 {
		carry += uint16(n[i]) + uint16(byte(delta))
		n[i] = byte(carry)
		carry >>= 8
		delta >>= 8
	}
	if carry != 0 {
		n.carryFrom(8)
	}
}

func (n *Nonce) carryFrom(start int) {
	for i := start; i < len(n); i++ {
		n[i]++
		if n[i] != 0 {
			return
		}
	}
}
