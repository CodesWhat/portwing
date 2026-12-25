// SPDX-License-Identifier: MIT

package auth

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"strings"
	"testing"
)

// FuzzParsePrivateKeyPEM feeds arbitrary bytes to the PEM decoder behind
// EDGE_PRIVATE_KEY_FILE and the edge rotation credentials file, then builds
// inputs around a key derived from the fuzzed seed. Nothing may panic. A
// rejected input yields no key and an error of bounded length: at most four
// times the input plus a fixed allowance. The error can quote the PEM type with
// %q (at most four bytes for each input byte) or print an unknown algorithm's
// OID in dotted decimal (at most four characters for each DER byte). An
// accepted input is a first PEM block of type "PRIVATE KEY" whose key is
// full-size, signs and verifies against its own public half, and re-encodes to
// bytes that parse back to the same key.
//
// A key derived from the seed has to survive junk before and after its block;
// the same DER under any other PEM type, or cut short, has to be refused.
func FuzzParsePrivateKeyPEM(f *testing.F) {
	seed := []byte("portwing-auth-fuzz-pemkey-seed01")
	key := ed25519.NewKeyFromSeed(seed)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		f.Fatal(err)
	}
	valid := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		f.Fatal(err)
	}

	f.Add(valid, seed, "PUBLIC KEY", []byte("junk\n"), uint8(0))
	f.Add(valid[:len(valid)/2], seed, "ED25519 PRIVATE KEY", []byte(""), uint8(7))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}), seed, "PRIVATE KEY", []byte(""), uint8(1))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("a")}), seed, "", []byte("# comment\n"), uint8(0))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: nil}), seed, "PRIVATE KEY", []byte(""), uint8(0))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der[:len(der)-1]}), []byte("short"), "x", []byte(""), uint8(255))
	f.Add(append(append([]byte(nil), valid...), valid...), seed, "PRIVATE KEY", []byte("\r\n"), uint8(3))
	f.Add(bytes.ReplaceAll(valid, []byte("\n"), []byte("\r\n")), seed, "PRIVATE KEY", []byte(""), uint8(0))
	bodyOffset := bytes.IndexByte(valid, '\n') + 1
	invalidBase64 := bytes.Clone(valid)
	invalidBase64[bodyOffset] = '!'
	f.Add(valid[:bodyOffset], seed, "", []byte(""), uint8(0))
	f.Add(invalidBase64, seed, "", []byte(""), uint8(0))
	f.Add([]byte(""), []byte(""), "", []byte(""), uint8(0))
	f.Add([]byte(nil), []byte(nil), "", []byte(nil), uint8(0))
	f.Add([]byte("x"), seed, "PRIVATE KEY-----\nA: ", []byte(""), uint8(0))
	f.Add([]byte("not PEM"), seed, "PRIVATE KEY", []byte("x"), uint8(1))
	f.Add([]byte("-----BEGIN "+strings.Repeat("A", 4096)+"-----\nYQ==\n-----END "+strings.Repeat("A", 4096)+"-----\n"), seed, "", []byte(""), uint8(0))

	// Errors longer than their input: a long OID, and a PEM type to escape.
	longOID := asn1.ObjectIdentifier{2, 47}
	for range 100 {
		longOID = append(longOID, 127)
	}
	oidDER, err := asn1.Marshal(struct {
		Version    int
		Algorithm  pkix.AlgorithmIdentifier
		PrivateKey []byte
	}{Algorithm: pkix.AlgorithmIdentifier{Algorithm: longOID}})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: oidDER}), seed, "", []byte(""), uint8(0))
	f.Add(pem.EncodeToMemory(&pem.Block{Type: strings.Repeat("\x01", 130), Bytes: []byte("a")}), seed, "", []byte(""), uint8(0))

	f.Fuzz(func(t *testing.T, raw, fuzzSeed []byte, otherType string, junk []byte, cut uint8) {
		// Arbitrary input.
		parsed, err := ParsePrivateKeyPEM(raw)
		if err != nil {
			if parsed != nil {
				t.Fatalf("error %v came with a non-nil key", err)
			}
			if len(err.Error()) > 4*len(raw)+512 {
				t.Fatalf("error of %d bytes for %d bytes of input", len(err.Error()), len(raw))
			}
		} else {
			block, _ := pem.Decode(raw)
			if block == nil || block.Type != "PRIVATE KEY" {
				t.Fatalf("accepted input with no leading PRIVATE KEY block: %q", raw)
			}
			if len(parsed) != ed25519.PrivateKeySize {
				t.Fatalf("accepted a %d-byte key", len(parsed))
			}
			if !bytes.Equal(parsed, ed25519.NewKeyFromSeed(parsed.Seed())) {
				t.Fatalf("accepted key is not the key its seed derives")
			}
			msg := []byte("portwing fuzz")
			if !ed25519.Verify(parsed.Public().(ed25519.PublicKey), msg, ed25519.Sign(parsed, msg)) {
				t.Fatalf("accepted key does not verify its own signature")
			}
			again, marshalErr := MarshalPrivateKeyPEM(parsed)
			if marshalErr != nil {
				t.Fatalf("accepted key does not re-encode: %v", marshalErr)
			}
			back, parseErr := ParsePrivateKeyPEM(again)
			if parseErr != nil || !parsed.Equal(back) {
				t.Fatalf("re-encoded key did not parse back to itself: %v", parseErr)
			}
		}

		// A key derived from the fuzzed seed.
		if len(fuzzSeed) != ed25519.SeedSize {
			return
		}
		derived := ed25519.NewKeyFromSeed(fuzzSeed)
		encoded, err := MarshalPrivateKeyPEM(derived)
		if err != nil {
			t.Fatalf("MarshalPrivateKeyPEM: %v", err)
		}
		back, err := ParsePrivateKeyPEM(encoded)
		if err != nil || !derived.Equal(back) {
			t.Fatalf("round trip lost the key: %v", err)
		}

		// Junk lines around the block. Junk that holds a block start of its own
		// would be read first, so it is left out.
		if !bytes.Contains(junk, []byte("-----BEGIN")) {
			wrapped := append(append(append([]byte(nil), junk...), '\n'), encoded...)
			wrapped = append(wrapped, junk...)
			back, err := ParsePrivateKeyPEM(wrapped)
			if err != nil || !derived.Equal(back) {
				t.Fatalf("junk around the block lost the key: %v\ninput: %q", err, wrapped)
			}
		}

		// The same DER under any other type is not a private key block. A type
		// with a newline is left out: it can close the BEGIN line itself and
		// turn the rest into a header of a valid PRIVATE KEY block.
		derDER, _ := x509.MarshalPKCS8PrivateKey(derived)
		if otherType != "PRIVATE KEY" && !strings.Contains(otherType, "\n") {
			relabeled := pem.EncodeToMemory(&pem.Block{Type: otherType, Bytes: derDER})
			if relabeled != nil {
				if got, err := ParsePrivateKeyPEM(relabeled); err == nil {
					t.Fatalf("type %q was accepted as a private key: %x", otherType, got)
				}
			}
		}

		// A DER cut short is not a key.
		if n := int(cut) % len(derDER); n > 0 {
			truncated := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: derDER[:len(derDER)-n]})
			if got, err := ParsePrivateKeyPEM(truncated); err == nil {
				t.Fatalf("a key cut by %d bytes was accepted: %x", n, got)
			}
		}
	})
}
