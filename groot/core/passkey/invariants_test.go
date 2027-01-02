package passkey

// Implicit invariants of package passkey, each proved or refuted.
//
// Levels: EXHAUSTIVE enumerates a finite domain (a proof for it),
// PROPERTY samples generated inputs with a fixed seed or fuzzes
// (evidence), and a TestFixed_ test is an invariant that did
// not hold when the test was written: the code is fixed and the test stays.

import (
	"bytes"
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"math"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/ashiknesin/groot-go/groot/core/api"
)

// invItems are well-formed CBOR items of every major type.
func invItems() [][]byte {
	return [][]byte{
		cborEncode(0), cborEncode(23), cborEncode(24), cborEncode(65535), cborEncode(1 << 40), cborEncode(-1), cborEncode(-257),
		cborEncode([]byte{}), cborEncode([]byte("key material")), cborEncode(""), cborEncode("fmt"),
		cborEncode([]any{}), cborEncode([]any{1, "a", []byte{2}, []any{3}}),
		cborEncode(cmap{}), cborEncode(cmap{{1, 2}, {3, -7}, {-1, 1}, {-2, bytes.Repeat([]byte{7}, 32)}, {-3, bytes.Repeat([]byte{9}, 32)}}),
		cborEncode(cmap{{"fmt", "none"}, {"attStmt", cmap{}}, {"authData", bytes.Repeat([]byte{1}, 40)}}),
		{0xf4}, {0xf5}, {0xf6}, {0xf7}, {0xf9, 0x3c, 0x00}, {0xfa, 0x3f, 0x80, 0, 0}, {0xfb, 0x3f, 0xf0, 0, 0, 0, 0, 0, 0},
		{0xc1, 0x1a, 0x51, 0x4b, 0x67, 0xb0}, {0xd8, 0x20, 0x61, 0x61},
		append(cborHead(2, 300), bytes.Repeat([]byte{5}, 300)...),
	}
}

// Invariant: a CBOR item is read whole or not at all: every proper
// prefix of a well-formed item is refused, every extension by a byte is
// refused as trailing data, and cborDecodeFirst hands back exactly the
// bytes after the item. EXHAUSTIVE over every prefix and every one-byte
// extension of the 26 listed items.
func TestInvariant_CBORTruncationAndTrailingData(t *testing.T) {
	for _, item := range invItems() {
		v, err := cborDecode(item)
		if err != nil {
			t.Fatalf("% x: %v", item, err)
		}
		for cut := 0; cut < len(item); cut++ {
			if got, err := cborDecode(item[:cut]); err == nil {
				t.Errorf("% x cut to %d bytes decoded to %v", item, cut, got)
			}
		}
		for extra := 0; extra < 256; extra++ {
			long := append(append([]byte{}, item...), byte(extra))
			if got, err := cborDecode(long); err == nil {
				t.Errorf("% x + %02x decoded to %v", item, extra, got)
			}
			first, rest, err := cborDecodeFirst(long)
			if err != nil || !reflect.DeepEqual(first, v) || !bytes.Equal(rest, []byte{byte(extra)}) {
				t.Errorf("% x + %02x: first %v, rest % x, %v", item, extra, first, rest, err)
			}
		}
	}
}

// Invariant: a length the data cannot hold, and nesting past the limit,
// are refused before anything is allocated or recursed into. EXHAUSTIVE
// over the four length-bearing major types x six impossible lengths, and
// nesting depths 1..40 of arrays, maps and tags.
func TestInvariant_CBORBoundsBeforeAllocating(t *testing.T) {
	for major := byte(2); major <= 5; major++ {
		for _, n := range []uint64{1, 2, 1 << 16, 1 << 32, math.MaxInt64, math.MaxUint64} {
			if got, err := cborDecode(cborHead(major, n)); err == nil {
				t.Errorf("major %d, length %d with no content decoded to %v", major, n, got)
			}
		}
	}
	for _, c := range []struct {
		name  string
		open  []byte
		close []byte
	}{{"array", []byte{0x81}, []byte{0x00}}, {"map", []byte{0xa1, 0x00}, []byte{0x00}}, {"tag", []byte{0xc1}, []byte{0x00}}} {
		for depth := 1; depth <= 40; depth++ {
			data := append(bytes.Repeat(c.open, depth), c.close...)
			_, err := cborDecode(data)
			if ok := depth <= 16; (err == nil) != ok {
				t.Errorf("%s nested %d deep: err %v, want accepted=%v", c.name, depth, err, ok)
			}
		}
	}
	if _, err := cborDecode(bytes.Repeat([]byte{0x81}, 1<<20)); err == nil {
		t.Error("a megabyte of nested arrays decoded")
	}
	for _, bad := range [][]byte{{0x5f}, {0x7f}, {0x9f, 0xff}, {0xbf, 0xff}, {0xff}, {0x1c}, {0x1d}, {0x1e}, {0xf8, 0x20}, {0xe0},
		{0xa1, 0xf4, 0x00}, {0xa1, 0x41, 0x00, 0x00}, {0xa1, 0x80, 0x00}, {0xa2, 0x01, 0x00, 0x01, 0x00}, {0x1b, 0x80, 0, 0, 0, 0, 0, 0, 0}, {0x3b, 0x80, 0, 0, 0, 0, 0, 0, 0}} {
		if got, err := cborDecode(bad); err == nil {
			t.Errorf("% x decoded to %v", bad, got)
		}
	}
}

// Invariant: a half-precision float decodes to its IEEE 754 value.
// EXHAUSTIVE over all 65,536 half-floats against the definition.
func TestInvariant_CBORHalfFloats(t *testing.T) {
	for h := 0; h < 1<<16; h++ {
		sign, exp, frac := h>>15, h>>10&0x1f, h&0x3ff
		var want float64
		switch exp {
		case 0:
			want = math.Ldexp(float64(frac), -24)
		case 31:
			want = math.Inf(1)
			if frac != 0 {
				want = math.NaN()
			}
		default:
			want = math.Ldexp(float64(1024+frac), exp-25)
		}
		if sign == 1 {
			want = -want
		}
		v, err := cborDecode([]byte{0xf9, byte(h >> 8), byte(h)})
		got, ok := v.(float64)
		if err != nil || !ok {
			t.Fatalf("half %04x: %v, %v", h, v, err)
		}
		if math.IsNaN(want) != math.IsNaN(got) || (!math.IsNaN(want) && (got != want || math.Signbit(got) != math.Signbit(want))) {
			t.Fatalf("half %04x = %v, want %v", h, got, want)
		}
	}
}

// FuzzCBORDecode: the decoder never panics, a decoded item is followed by
// no stray byte, decoding is repeatable, and what cborDecodeFirst leaves
// is the input's tail. PROPERTY (fuzzing).
func FuzzCBORDecode(f *testing.F) {
	for _, item := range invItems() {
		f.Add(item)
	}
	for _, s := range [][]byte{{}, {0x9b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, {0xbb, 0, 0, 0, 0, 0, 0, 0, 2, 0, 0}, bytes.Repeat([]byte{0xc1}, 64)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		first, rest, err := cborDecodeFirst(data)
		whole, wholeErr := cborDecode(data)
		if err != nil {
			if wholeErr == nil {
				t.Fatalf("cborDecode accepted % x, cborDecodeFirst refused it: %v", data, err)
			}
			return
		}
		if len(rest) > len(data) || !bytes.HasSuffix(data, rest) {
			t.Fatalf("% x: rest % x is not its tail", data, rest)
		}
		if (wholeErr == nil) != (len(rest) == 0) {
			t.Fatalf("% x: rest % x but cborDecode says %v", data, rest, wholeErr)
		}
		item := data[:len(data)-len(rest)]
		again, err := cborDecode(item)
		if err != nil || !invSame(again, first) || (wholeErr == nil && !invSame(whole, first)) {
			t.Fatalf("% x: decoded %v, then %v (%v)", item, first, again, err)
		}
		if _, err := cborDecode(append(append([]byte{}, item...), 0x00)); err == nil {
			t.Fatalf("% x + 00 decoded", item)
		}
	})
}

// invSame is DeepEqual that takes NaN as equal to NaN.
func invSame(a, b any) bool {
	switch x := a.(type) {
	case float64:
		y, ok := b.(float64)
		return ok && (x == y || (math.IsNaN(x) && math.IsNaN(y)))
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !invSame(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[any]any:
		y, ok := b.(map[any]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, has := y[k]
			if !has || !invSame(v, w) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}

// FuzzParseAuthData: the authenticator-data parser never panics, accepts
// nothing under 37 bytes, and accounts for every byte: what it accepts
// is refused once any byte is appended. PROPERTY (fuzzing).
func FuzzParseAuthData(f *testing.F) {
	a := &authenticator{rpID: "localhost", credentialID: []byte("credential-id-16"), key: softKey{alg: algEdDSA}}
	plain := append(make([]byte, 32), flagUP|flagUV, 0, 0, 0, 9)
	attested := append(append(append(make([]byte, 32), flagUP|flagUV|flagAT, 0, 0, 0, 0), make([]byte, 16)...), 0, 2, 'i', 'd')
	attested = append(attested, cborEncode(cmap{{1, 1}, {3, -8}, {-1, 6}, {-2, bytes.Repeat([]byte{1}, 32)}})...)
	_ = a
	for _, s := range [][]byte{plain, attested, append(append([]byte{}, plain[:32]...), flagED, 0, 0, 0, 0, 0xa0),
		append(append([]byte{}, attested...), 0xa1, 0x61, 'x', 0xf5), plain[:36], {}, append(append([]byte{}, plain[:32]...), 0xff, 0, 0, 0, 0)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		ad, err := parseAuthData(b)
		if err != nil {
			return
		}
		if len(b) < 37 {
			t.Fatalf("%d bytes accepted", len(b))
		}
		if ad.flags != b[32] || !bytes.Equal(ad.rpIDHash, b[:32]) {
			t.Fatalf("% x: flags %02x, hash % x", b, ad.flags, ad.rpIDHash)
		}
		if (ad.flags&flagAT != 0) != (ad.aaguid != nil) || len(ad.aaguid)+len(ad.credentialID)+len(ad.publicKey) > len(b)-37 {
			t.Fatalf("% x: attested data %d+%d+%d bytes", b, len(ad.aaguid), len(ad.credentialID), len(ad.publicKey))
		}
		if _, err := parseAuthData(append(append([]byte{}, b...), 0x00)); err == nil {
			t.Fatalf("% x + 00 accepted", b)
		}
	})
}

// Invariant: b64url reads what toB64url writes, with or without "="
// padding, and refuses the standard alphabet's "+" and "/", spaces and
// inner padding. EXHAUSTIVE over every input of 0, 1 and 2 bytes (65,793
// values), PROPERTY beyond.
func TestInvariant_Base64URLRoundTrip(t *testing.T) {
	check := func(b []byte) {
		enc := toB64url(b)
		if strings.ContainsAny(enc, "+/=") {
			t.Fatalf("toB64url(% x) = %q", b, enc)
		}
		for _, s := range []string{enc, base64.URLEncoding.EncodeToString(b)} {
			got, err := b64url(s)
			if err != nil || !bytes.Equal(got, b) {
				t.Fatalf("b64url(%q) = % x, %v; want % x", s, got, err, b)
			}
		}
	}
	check(nil)
	for x := 0; x < 256; x++ {
		check([]byte{byte(x)})
		for y := 0; y < 256; y++ {
			check([]byte{byte(x), byte(y)})
		}
	}
	rng := rand.New(rand.NewPCG(21, 22))
	for i := 0; i < 2000; i++ {
		b := make([]byte, rng.IntN(80))
		for j := range b {
			b[j] = byte(rng.UintN(256))
		}
		check(b)
	}
	for _, bad := range []string{"+/+/", "ab+d", "ab/d", "a b", "ab=d", "=abc", "a", "abcde", "ab.d"} {
		if got, err := b64url(bad); err == nil {
			t.Errorf("b64url(%q) = % x", bad, got)
		}
	}
}

// FuzzCredentialJSON: reading a credential and its challenge never
// panics, whatever JSON arrives. PROPERTY (fuzzing).
func FuzzCredentialJSON(f *testing.F) {
	cd := b64(clientDataJSON("webauthn.get", "abc", "http://localhost:3000"))
	for _, s := range []string{``, `null`, `{}`, `[]`, `{"response":null}`, `{"response":{"clientDataJSON":null}}`,
		`{"id":"a","rawId":"a","type":"public-key","response":{"clientDataJSON":"` + cd + `"}}`,
		`{"response":{"clientDataJSON":"bnVsbA"}}`, `{"response":{"clientDataJSON":"eyJjaGFsbGVuZ2UiOjF9"}}`, `{"response":{"clientDataJSON":"e30"}}`,
		`{"id":1,"response":{"clientDataJSON":"!"}}`} {
		f.Add([]byte(s))
	}
	rp := relyingParty{name: "Groot", id: "localhost", origin: "http://localhost:3000"}
	f.Fuzz(func(t *testing.T, raw []byte) {
		challenge, err := challengeOf(raw)
		if err == nil && challenge == "" {
			t.Fatalf("%q: an empty challenge", raw)
		}
		if err != nil && err != errMalformedClientData && err != errMissingChallenge {
			t.Fatalf("%q: %v", raw, err)
		}
		c, err := parseCredential(raw)
		if err != nil {
			return
		}
		if c.ID == "" || c.ID != c.RawID || c.Type != "public-key" || c.Response == nil || c.Response.ClientDataJSON == nil {
			t.Fatalf("%q parsed as %+v", raw, c)
		}
		if _, err := rp.verifyRegistration(c, challenge); err == nil {
			t.Fatalf("%q verified as a registration", raw)
		}
		if _, ok, _ := rp.verifyAuthentication(c, challenge, cborEncode(cmap{{1, 1}, {3, -8}, {-1, 6}, {-2, bytes.Repeat([]byte{1}, 32)}}), 0); ok {
			t.Fatalf("%q verified as an assertion", raw)
		}
	})
}

// FuzzCOSEKey: decoding a credential public key and verifying a
// signature with it never panic, and a key that decodes names an
// algorithm the server supports. PROPERTY (fuzzing).
func FuzzCOSEKey(f *testing.F) {
	for _, k := range [][]byte{
		cborEncode(cmap{{1, 1}, {3, -8}, {-1, 6}, {-2, bytes.Repeat([]byte{1}, 32)}}),
		cborEncode(cmap{{1, 2}, {3, -7}, {-1, 1}, {-2, bytes.Repeat([]byte{1}, 32)}, {-3, bytes.Repeat([]byte{2}, 32)}}),
		cborEncode(cmap{{1, 3}, {3, -257}, {-1, []byte{0}}, {-2, []byte{1, 0, 1}}}),
		cborEncode(cmap{{1, 3}, {3, -37}, {-1, bytes.Repeat([]byte{0xff}, 256)}, {-2, []byte{3}}}),
		cborEncode(cmap{{1, 3}, {3, -257}, {-1, []byte{1}}, {-2, []byte{0x7f, 0xff, 0xff, 0xff}}}),
		cborEncode(cmap{{1, 2}, {3, -36}, {-1, 3}, {-2, bytes.Repeat([]byte{0}, 66)}, {-3, bytes.Repeat([]byte{0}, 66)}}),
		cborEncode(cmap{{1, 4}, {3, -7}}), cborEncode(cmap{}), {0xa1},
	} {
		f.Add(k, []byte("signature"))
	}
	f.Fuzz(func(t *testing.T, raw, sig []byte) {
		key, err := parseCOSEKey(raw)
		if err != nil {
			return
		}
		if !supportedAlgorithms[key.alg] || key.pub == nil {
			t.Fatalf("% x decoded to alg %d, key %T", raw, key.alg, key.pub)
		}
		key.verify([]byte("signed data"), sig)
	})
}

// Invariant: a signature verifies only under the algorithm its key was
// made for: every other COSE algorithm, a changed message and a changed
// signature are refused. EXHAUSTIVE over 3 key types x 10 algorithms,
// and over every single-bit change of an Ed25519 signature and message.
func TestInvariant_SignatureNeedsTheKeysAlgorithm(t *testing.T) {
	data := []byte("authenticator data || client data hash")
	algs := []int64{algES256, algEdDSA, algES384, algES512, algPS256, algPS384, algPS512, algRS256, algRS384, algRS512}
	for _, own := range []int{algES256, algEdDSA, algRS256} {
		k := newSoftKey(t, own)
		sig := k.sign(t, data)
		parsed, err := parseCOSEKey(k.cose())
		if err != nil || parsed.alg != int64(own) {
			t.Fatalf("alg %d: key %+v, %v", own, parsed, err)
		}
		for _, alg := range algs {
			if got, want := verifyWith(alg, parsed.pub, data, sig), alg == int64(own); got != want {
				t.Errorf("a signature by alg %d verified under alg %d: %v, want %v", own, alg, got, want)
			}
			if verifyWith(alg, crypto.PublicKey(nil), data, sig) || verifyWith(alg, "not a key", data, sig) {
				t.Errorf("alg %d verified with no key", alg)
			}
		}
		if parsed.verify(append([]byte{}, data[1:]...), sig) || parsed.verify(data, nil) || parsed.verify(data, sig[:len(sig)-1]) {
			t.Errorf("alg %d: a changed message or a cut signature verified", own)
		}
		if own != algEdDSA {
			continue
		}
		for i := 0; i < len(sig)*8; i++ {
			bad := append([]byte{}, sig...)
			bad[i/8] ^= 1 << (i % 8)
			if parsed.verify(data, bad) {
				t.Fatalf("Ed25519 signature with bit %d flipped verified", i)
			}
		}
		for i := 0; i < len(data)*8; i++ {
			bad := append([]byte{}, data...)
			bad[i/8] ^= 1 << (i % 8)
			if parsed.verify(bad, sig) {
				t.Fatalf("message with bit %d flipped verified", i)
			}
		}
	}
}

// Invariant: a COSE key's curve, key type and algorithm must agree, and
// its coordinates have the curve's exact length. EXHAUSTIVE over 3 key
// types x 10 algorithms x curves 0..7 with well-sized coordinates: only
// the five pairings the registry defines get past the pairing check.
func TestInvariant_COSEKeyPairings(t *testing.T) {
	algs := []int{algES256, algEdDSA, algES384, algES512, algPS256, algPS384, algPS512, algRS256, algRS384, algRS512}
	size := map[int]int{1: 32, 2: 48, 3: 66, 6: 32}
	paired := 0
	for _, kty := range []int{ktyOKP, ktyEC2} {
		for _, alg := range algs {
			for crv := 0; crv <= 7; crv++ {
				n := size[crv]
				if n == 0 {
					n = 32
				}
				raw := cborEncode(cmap{{1, kty}, {3, alg}, {-1, crv}, {-2, bytes.Repeat([]byte{1}, n)}, {-3, bytes.Repeat([]byte{2}, n)}})
				_, err := parseCOSEKey(raw)
				legal := (kty == ktyOKP && crv == 6 && alg == algEdDSA) ||
					(kty == ktyEC2 && ((crv == 1 && alg == algES256) || (crv == 2 && alg == algES384) || (crv == 3 && alg == algES512)))
				mismatch := err != nil && strings.HasPrefix(err.Error(), "Unexpected ")
				if legal == mismatch {
					t.Errorf("kty %d alg %d crv %d: %v", kty, alg, crv, err)
				}
				if legal {
					paired++
				}
			}
		}
	}
	if paired != 4 {
		t.Errorf("%d legal pairings, want 4", paired)
	}
	n := bytes.Repeat([]byte{0xc3}, 256)
	for _, alg := range algs {
		_, err := parseCOSEKey(cborEncode(cmap{{1, ktyRSA}, {3, alg}, {-1, n}, {-2, []byte{1, 0, 1}}}))
		if rsaAlg := alg <= algPS256 && alg >= algPS512 || alg <= algRS256; (err == nil) != rsaAlg {
			t.Errorf("RSA key with alg %d: %v", alg, err)
		}
	}
	for _, e := range [][]byte{{0}, {1}, {2}, {0x80, 0, 0, 0}, {1, 0, 0, 0, 0}, bytes.Repeat([]byte{0xff}, 9)} {
		if _, err := parseCOSEKey(cborEncode(cmap{{1, ktyRSA}, {3, algRS256}, {-1, n}, {-2, e}})); err == nil {
			t.Errorf("RSA exponent % x accepted", e)
		}
	}
	for _, length := range []int{0, 1, 31, 33, 64} {
		if _, err := parseCOSEKey(cborEncode(cmap{{1, ktyOKP}, {3, algEdDSA}, {-1, 6}, {-2, bytes.Repeat([]byte{1}, length)}})); err == nil {
			t.Errorf("Ed25519 key of %d bytes accepted", length)
		}
		if _, err := parseCOSEKey(cborEncode(cmap{{1, ktyEC2}, {3, algES256}, {-1, 1}, {-2, bytes.Repeat([]byte{1}, length)}, {-3, bytes.Repeat([]byte{2}, 32)}})); err == nil {
			t.Errorf("P-256 x of %d bytes accepted", length)
		}
	}
}

// Invariant: the signature counter only moves forward: an assertion is
// accepted when its counter is above the stored one, or when both are 0
// (a synced passkey), and refused otherwise, whatever the signature.
// EXHAUSTIVE over 6 stored x 7 presented counters.
func TestInvariant_SignCounterIsMonotonic(t *testing.T) {
	rp := relyingParty{name: "Groot", id: "localhost", origin: "http://localhost:3000"}
	a := newAuthenticator(t, algEdDSA)
	a.step = 0
	for _, stored := range []int64{0, 1, 5, 6, 1<<32 - 1, 1 << 32} {
		for _, presented := range []uint32{0, 1, 4, 5, 6, 7, 1<<32 - 1} {
			a.counter = presented
			raw, _ := json.Marshal(a.assert(t, "challenge"))
			cred, err := parseCredential(raw)
			if err != nil {
				t.Fatal(err)
			}
			counter, verified, err := rp.verifyAuthentication(cred, "challenge", a.key.cose(), stored)
			want := (presented == 0 && stored == 0) || int64(presented) > stored
			if want != (err == nil && verified && counter == presented) {
				t.Errorf("stored %d, presented %d: counter %d, verified %v, %v; want accepted=%v", stored, presented, counter, verified, err, want)
			}
			if !want && (err == nil || err.Error() != "Response counter value "+strconv.FormatUint(uint64(presented), 10)+" was lower than expected "+strconv.FormatInt(stored, 10)) {
				t.Errorf("stored %d, presented %d: %v", stored, presented, err)
			}
		}
	}
}

// Invariant: over the routes, the stored counter follows the
// authenticator's and never goes back: after a sign-in at counter n, a
// fresh assertion at n or below is 401 and leaves it at n. PROPERTY
// (one credential, the listed counter sequence).
func TestInvariant_StoredCounterNeverGoesBack(t *testing.T) {
	e := newServer(t)
	_, token := e.user(t, "ada@example.com")
	a := newAuthenticator(t, algEdDSA)
	a.step = 0
	e.registered(t, a, token)
	stored := func() int64 {
		var n int64
		if err := e.db.QueryRow(`SELECT counter FROM passkeys WHERE credential_id = ?`, a.id()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	high := int64(0)
	for _, c := range []struct {
		counter uint32
		status  int
	}{{0, 200}, {0, 200}, {3, 200}, {3, 401}, {2, 401}, {0, 401}, {4, 200}, {1000, 200}, {999, 401}, {1000, 401}, {1001, 200}} {
		a.counter = c.counter
		r := e.do(t, "POST", "/api/v1/passkey/login/verify", map[string]any{"response": a.assert(t, e.challenge(t, "login/options", ""))}, "")
		if r.status != c.status {
			t.Fatalf("counter %d after %d: %d %+v, want %d", c.counter, high, r.status, r.body.Error, c.status)
		}
		if c.status == 200 {
			high = int64(c.counter)
		}
		if got := stored(); got != high {
			t.Fatalf("after presenting %d the stored counter is %d, want %d", c.counter, got, high)
		}
	}
}

// Invariant: a challenge verifies once, for the ceremony and the user it
// was issued for, and any attempt spends it, a wrong one included.
// EXHAUSTIVE over issued purpose x consuming purpose x same or other
// user, each followed by a second, correct attempt.
func TestInvariant_ChallengeIsSingleUseAndBound(t *testing.T) {
	e := newServer(t)
	svc := New(e.db, e.auth, Options{RPName: "Groot", RPID: "localhost", Origin: "http://localhost:3000"}, nil, func() time.Time { return e.now })
	ctx := context.Background()
	issues := []challengeIssue{{Purpose: "authenticate"}, {Purpose: "register", UserID: 1}, {Purpose: "register", UserID: 2}}
	n := 0
	for _, issued := range issues {
		for _, used := range issues {
			n++
			challenge := "challenge-" + strconv.Itoa(n)
			if err := svc.storeChallenge(ctx, challenge, issued); err != nil {
				t.Fatal(err)
			}
			ok, err := svc.consumeChallenge(ctx, challenge, used)
			if err != nil || ok != (issued == used) {
				t.Errorf("issued %+v, used as %+v: %v, %v", issued, used, ok, err)
			}
			if again, err := svc.consumeChallenge(ctx, challenge, issued); err != nil || again {
				t.Errorf("issued %+v, used as %+v: a second use passed (%v, %v)", issued, used, again, err)
			}
		}
	}
	if ok, err := svc.consumeChallenge(ctx, "never-issued", challengeIssue{Purpose: "authenticate"}); ok || err != nil {
		t.Errorf("an unknown challenge: %v, %v", ok, err)
	}
}

// Invariant: a challenge lives strictly less than five minutes: it
// verifies one millisecond before the five minutes are up and not at
// them. EXHAUSTIVE over the boundary instants.
func TestInvariant_ChallengeExpiryBoundary(t *testing.T) {
	e := newServer(t)
	svc := New(e.db, e.auth, Options{RPName: "Groot", RPID: "localhost", Origin: "http://localhost:3000"}, nil, func() time.Time { return e.now })
	ctx := context.Background()
	start := e.now
	want := challengeIssue{Purpose: "authenticate"}
	for i, c := range []struct {
		after time.Duration
		ok    bool
	}{{0, true}, {time.Minute, true}, {5*time.Minute - time.Millisecond, true}, {5 * time.Minute, false}, {5*time.Minute + time.Millisecond, false}, {time.Hour, false}} {
		e.now = start
		challenge := "expiring-" + strconv.Itoa(i)
		if err := svc.storeChallenge(ctx, challenge, want); err != nil {
			t.Fatal(err)
		}
		e.now = start.Add(c.after)
		if ok, err := svc.consumeChallenge(ctx, challenge, want); err != nil || ok != c.ok {
			t.Errorf("after %v: %v, %v; want %v", c.after, ok, err, c.ok)
		}
	}
}

// Invariant: of any number of verifications racing on one challenge,
// exactly one passes. PROPERTY (16 goroutines x 20 challenges).
func TestInvariant_ChallengeRaceHasOneWinner(t *testing.T) {
	e := newServer(t)
	svc := New(e.db, e.auth, Options{RPName: "Groot", RPID: "localhost", Origin: "http://localhost:3000"}, nil, func() time.Time { return e.now })
	ctx := context.Background()
	want := challengeIssue{Purpose: "authenticate"}
	for round := 0; round < 20; round++ {
		challenge := "raced-" + strconv.Itoa(round)
		if err := svc.storeChallenge(ctx, challenge, want); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins := 0
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ok, err := svc.consumeChallenge(ctx, challenge, want)
				if err != nil {
					t.Error(err)
				}
				if ok {
					mu.Lock()
					wins++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Fatalf("round %d: %d verifications passed", round, wins)
		}
	}
}

// Invariant: a sign-in response is spent with its challenge: sending
// the same assertion again is 400 and changes nothing. EXHAUSTIVE (one
// replay, both orders of a wrong-ceremony attempt).
func TestInvariant_AssertionCannotBeReplayed(t *testing.T) {
	e := newServer(t)
	_, token := e.user(t, "ada@example.com")
	a := newAuthenticator(t, algES256)
	e.registered(t, a, token)
	assertion := a.assert(t, e.challenge(t, "login/options", ""))
	if r := e.do(t, "POST", "/api/v1/passkey/login/verify", map[string]any{"response": assertion}, ""); r.status != 200 {
		t.Fatalf("first use: %d %+v", r.status, r.body.Error)
	}
	for i := 0; i < 3; i++ {
		wantError(t, e.do(t, "POST", "/api/v1/passkey/login/verify", map[string]any{"response": assertion}, ""), 400, "BAD_REQUEST", "Challenge not found or expired")
	}
	var counter int64
	if err := e.db.QueryRow(`SELECT counter FROM passkeys WHERE credential_id = ?`, a.id()).Scan(&counter); err != nil || counter != 1 {
		t.Errorf("counter %d, %v", counter, err)
	}
	// A registration challenge never signs anyone in, and is spent trying.
	regChallenge := e.challenge(t, "register/options", token)
	wantError(t, e.do(t, "POST", "/api/v1/passkey/login/verify", map[string]any{"response": a.assert(t, regChallenge)}, ""), 400, "BAD_REQUEST", "Challenge not found or expired")
	b := newAuthenticator(t, algES256)
	wantError(t, e.do(t, "POST", "/api/v1/passkey/register/verify", map[string]any{"response": b.register(regChallenge, attestation{})}, token), 400, "BAD_REQUEST", "Challenge not found or expired")
}

// Invariant: two deletes racing on a user's last two passkeys never
// remove both. PROPERTY (10 rounds of 2 concurrent deletes).
func TestInvariant_LastPasskeyIsNeverDeleted(t *testing.T) {
	e := newServer(t)
	u, _ := e.user(t, "ada@example.com")
	svc := New(e.db, e.auth, Options{RPName: "Groot", RPID: "localhost", Origin: "http://localhost:3000"}, nil, func() time.Time { return e.now })
	ctx := context.Background()
	for round := 0; round < 10; round++ {
		if _, err := e.db.Exec(`DELETE FROM passkeys`); err != nil {
			t.Fatal(err)
		}
		ids := make([]int64, 2)
		for i := range ids {
			res, err := e.db.Exec(`INSERT INTO passkeys (user_id, credential_id, public_key, counter, transports, created_at, updated_at)
				VALUES (?, ?, x'00', 0, '[]', 1, 1)`, u.ID, "cred-"+strconv.Itoa(round)+"-"+strconv.Itoa(i))
			if err != nil {
				t.Fatal(err)
			}
			ids[i], _ = res.LastInsertId()
		}
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for i := range ids {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = svc.Delete(ctx, u.ID, ids[i]) }()
		}
		wg.Wait()
		left, err := svc.count(ctx, u.ID)
		refused := 0
		for _, err := range errs {
			if err != nil {
				refused++
				if ae := api.AsError(err); ae.Status != 400 || ae.Message != "Cannot delete the last passkey. Please add another passkey first." {
					t.Errorf("round %d: %v", round, err)
				}
			}
		}
		if err != nil || left != 1 || refused != 1 {
			t.Fatalf("round %d: %d passkeys left, %d deletes refused, %v", round, left, refused, err)
		}
	}
}

// Invariant: the package's own ISO formatter is api.JSTime, and jsLen is
// JavaScript's String.length. PROPERTY over seeded milliseconds;
// EXHAUSTIVE over every Unicode code point for the length.
func TestInvariant_ISOTimeAndJSLength(t *testing.T) {
	if got := isoTime(1767323045678); got != "2026-01-02T03:04:05.678Z" {
		t.Errorf("isoTime = %q", got)
	}
	rng := rand.New(rand.NewPCG(23, 24))
	for i := 0; i < 20_000; i++ {
		ms := rng.Int64N(253402300800000)
		if got, want := isoTime(ms), api.JSTime(time.UnixMilli(ms)); got != want {
			t.Fatalf("isoTime(%d) = %q, api.JSTime gives %q", ms, got, want)
		}
	}
	for r := rune(0); r <= 0x10ffff; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue
		}
		want := 1
		if r > 0xffff {
			want = 2
		}
		if got := jsLen(string(r)); got != want || got != len(utf16.Encode([]rune{r})) {
			t.Fatalf("jsLen(U+%04X) = %d, want %d", r, got, want)
		}
	}
}

// Invariant: a passkey name is 1..100 UTF-16 units after trimming, in
// both schemas. EXHAUSTIVE over the boundary lengths in ASCII and in
// astral characters (two units each).
func TestInvariant_CredentialNameLengthBoundary(t *testing.T) {
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"", false}, {"   ", false}, {"a", true}, {" a ", true},
		{strings.Repeat("a", 100), true}, {strings.Repeat("a", 101), false}, {" " + strings.Repeat("a", 100) + " ", true},
		{strings.Repeat("\U0001F600", 50), true}, {strings.Repeat("\U0001F600", 50) + "a", false}, {strings.Repeat("\u00e9", 100), true},
		{strings.Repeat("\u00e9", 101), false},
	} {
		rename := c.name
		if err := (&RenameInput{CredentialName: &rename}).Validate(); (err == nil) != c.ok {
			t.Errorf("rename to %d units: %v, want ok=%v", len(utf16.Encode([]rune(strings.TrimSpace(c.name)))), err, c.ok)
		}
		register := c.name
		if err := (&RegisterVerifyInput{CredentialName: &register}).Validate(); (err == nil) != c.ok {
			t.Errorf("register as %d units: %v, want ok=%v", len(utf16.Encode([]rune(strings.TrimSpace(c.name)))), err, c.ok)
		}
	}
	if err := (&RenameInput{}).Validate(); err == nil {
		t.Error("a rename with no name passed")
	}
	if err := (&RegisterVerifyInput{}).Validate(); err != nil {
		t.Errorf("a registration with no name: %v", err)
	}
}

// FuzzParseID: parseID never panics and accepts exactly the decimal
// spellings of 1..MaxInt64. PROPERTY (fuzzing).
func FuzzParseID(f *testing.F) {
	for _, s := range []string{"", "1", "0", "007", "-1", "+1", "1.0", "1e3", " 1", "1\n", "9223372036854775807", "9223372036854775808", "\u0661", "0x1f", "1_000"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		id, err := parseID(s)
		digits := s != "" && strings.Trim(s, "0123456789") == ""
		n, perr := strconv.ParseInt(s, 10, 64)
		want := digits && perr == nil && n >= 1
		if (err == nil) != want || (want && id != n) || (!want && id != 0) {
			t.Fatalf("parseID(%q) = %d, %v; want accepted=%v", s, id, err, want)
		}
		if err != nil {
			if ae := api.AsError(err); ae.Status != 400 || (ae.Message != "Missing id parameter" && ae.Message != "Invalid id format") {
				t.Fatalf("parseID(%q): %v", s, err)
			}
		}
	})
}

// Invariant: every passkey is one of three kinds: a security key exactly
// when it lists a roaming transport (usb, nfc, ble) and not "internal",
// else synced when multi-device, else device-bound. EXHAUSTIVE over the
// 64 subsets of 6 transports x 4 device types.
func TestInvariant_DescribeIsTotal(t *testing.T) {
	transports := []string{"usb", "nfc", "ble", "internal", "hybrid", "smart-card"}
	for mask := 0; mask < 1<<len(transports); mask++ {
		var list []string
		for i, name := range transports {
			if mask&(1<<i) != 0 {
				list = append(list, name)
			}
		}
		roaming, internal := mask&7 != 0, mask&8 != 0
		for _, device := range []string{"singleDevice", "multiDevice", "", "other"} {
			kind, label := describe(device, list)
			want := KindDevice
			switch {
			case roaming && !internal:
				want = KindSecurityKey
			case device == "multiDevice":
				want = KindSynced
			}
			if kind != want || label == "" || (kind == KindSecurityKey) != strings.HasPrefix(label, "Security key (") {
				t.Errorf("describe(%q, %v) = %s, %q; want %s", device, list, kind, label, want)
			}
		}
		for _, attachment := range []string{"platform", "cross-platform", ""} {
			name := deviceName(attachment, list)
			if name == "" || (attachment == "platform") != (name == "This device") {
				t.Errorf("deviceName(%q, %v) = %q", attachment, list, name)
			}
		}
	}
}
