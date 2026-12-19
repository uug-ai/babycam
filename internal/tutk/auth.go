// Vendored from go2rtc (https://github.com/AlexxIT/go2rtc, pkg/tutk),
// Copyright (c) 2022 Alexey Khit, MIT License: see LICENSE.go2rtc. Changed
// for babycam: one package, IO control types, LAN broadcast discovery and
// frame info sizes other than Wyze's.

package tutk

import "crypto/sha256"

// DerivePSK derives the DTLS pre-shared key from the AV password (Wyze:
// the ENR).
func DerivePSK(enr string) []byte {
	// TUTK SDK treats the PSK as a NULL-terminated C string, so if SHA256(ENR)
	// contains a 0x00 byte, the PSK is truncated at that position.
	hash := sha256.Sum256([]byte(enr))
	pskLen := 32
	for i := range 32 {
		if hash[i] == 0x00 {
			pskLen = i
			break
		}
	}

	psk := make([]byte, 32)
	copy(psk[:pskLen], hash[:pskLen])
	return psk
}
