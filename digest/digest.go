// Package digest writes SHA-256 digests and other bytes in hexadecimal.
package digest

import (
	"crypto/sha256"
	"encoding/hex"
)

func Of(data []byte) string {
	sum := sha256.Sum256(data)
	return Hex(sum[:])
}

func Hex(sum []byte) string { return hex.EncodeToString(sum) }
