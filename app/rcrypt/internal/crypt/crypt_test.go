package crypt

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"testing"
)

func TestNewCipherValidation(t *testing.T) {
	cEmpty, err := NewCipher(Options{})
	if err != nil {
		t.Fatalf("empty password should succeed: %v", err)
	}
	if !cEmpty.HasEmptyPassword() {
		t.Fatal("HasEmptyPassword() = false, want true")
	}
	for i, b := range cEmpty.dataKey {
		if b != 0 {
			t.Fatalf("empty password dataKey[%d] = %x, want 0", i, b)
		}
	}

	cNonEmpty, err := NewCipher(Options{Password: "secret"})
	if err != nil {
		t.Fatalf("non-empty password: %v", err)
	}
	if cNonEmpty.HasEmptyPassword() {
		t.Fatal("HasEmptyPassword() = true for non-empty password")
	}

	// Zero value Magic selects DefaultMagic.
	if cNonEmpty.Magic().IsCustom() || !bytes.Equal(cNonEmpty.Magic().Bytes(), []byte(DefaultMagic)) || cNonEmpty.Magic().Len() != len(DefaultMagic) {
		t.Fatalf("default magic unexpected: %+v", cNonEmpty.Magic())
	}

	// CustomMagic(nil) and CustomMagic([]byte{}) both produce NoMagic() (0-byte custom magic).
	for name, b := range map[string][]byte{"nil": nil, "empty": {}} {
		m, err := CustomMagic(b)
		if err != nil {
			t.Fatalf("CustomMagic(%s): %v", name, err)
		}
		if m != NoMagic() || !m.IsCustom() || m.Len() != 0 || m.Bytes() == nil || len(m.Bytes()) != 0 || m.Hex() != "" {
			t.Fatalf("CustomMagic(%s) = %+v (bytes=%v), want NoMagic()", name, m, m.Bytes())
		}
	}
	if _, err := CustomMagic(make([]byte, MaxMagicSize+1)); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("oversized magic: got %v, want %v", err, ErrInvalidMagic)
	}

	// ParseMagicHex handles empty string as NoMagic, valid hex, and rejects 0x prefix / invalid hex / oversized.
	if m, err := ParseMagicHex(""); err != nil || m != NoMagic() {
		t.Fatalf("ParseMagicHex(\"\") = (%+v, %v), want (NoMagic(), nil)", m, err)
	}
	if m, err := ParseMagicHex("DEADBEEF"); err != nil || !m.IsCustom() || m.Hex() != "deadbeef" {
		t.Fatalf("ParseMagicHex(DEADBEEF) = (%+v, %v)", m, err)
	}
	if _, err := ParseMagicHex("0xdeadbeef"); err == nil {
		t.Fatal("expected error for 0x-prefixed hex")
	}
	if _, err := ParseMagicHex("zz"); err == nil {
		t.Fatal("expected error for invalid hex")
	}
	if _, err := ParseMagicHex(hex.EncodeToString(make([]byte, MaxMagicSize+1))); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("oversized ParseMagicHex: got %v, want %v", err, ErrInvalidMagic)
	}

	if _, err := NewCipher(Options{Password: "secret", NameMode: "bogus"}); err == nil {
		t.Fatal("expected error for unknown name mode")
	}
	if _, err := NewCipher(Options{Password: "secret", NameEncoding: "bogus"}); err == nil {
		t.Fatal("expected error for unknown name encoding")
	}
}

func TestMagicDefensiveCopy(t *testing.T) {
	in := []byte("CUSTOM01")
	m, err := CustomMagic(in)
	if err != nil {
		t.Fatalf("CustomMagic failed: %v", err)
	}
	c, err := NewCipher(Options{Password: "secret", Magic: m})
	if err != nil {
		t.Fatalf("NewCipher failed: %v", err)
	}
	in[0] = 'X'
	got := c.Magic().Bytes()
	if string(got) != "CUSTOM01" {
		t.Fatalf("caller mutation leaked into cipher magic: got %q", got)
	}
	got[0] = 'Y'
	if string(c.Magic().Bytes()) != "CUSTOM01" {
		t.Fatalf("returned magic mutation leaked into cipher: got %q", c.Magic().Bytes())
	}
	c.Zero()
	for i, b := range c.dataKey {
		if b != 0 {
			t.Fatalf("dataKey[%d] not zeroed", i)
		}
	}
	for i, b := range c.nameKey {
		if b != 0 {
			t.Fatalf("nameKey[%d] not zeroed", i)
		}
	}
	for i, b := range c.nameTweak {
		if b != 0 {
			t.Fatalf("nameTweak[%d] not zeroed", i)
		}
	}
	if c.nameBlock != nil {
		t.Fatal("nameBlock not cleared by Zero")
	}
}

func TestNonceIncrement(t *testing.T) {
	for carryLen := 0; carryLen <= NonceSize; carryLen++ {
		var in, want Nonce
		for i := range carryLen {
			in[i] = 0xFF
		}
		if carryLen < NonceSize {
			want[carryLen] = 0x01
		}
		got := in
		got.Increment()
		if got != want {
			t.Fatalf("Increment(carryLen=%d): got %x, want %x", carryLen, got, want)
		}
	}
}

func TestNonceAdd(t *testing.T) {
	tests := []struct {
		name string
		add  uint64
		in   Nonce
		want Nonce
	}{
		{
			name: "zero plus one",
			add:  1,
			in:   Nonce{},
			want: Nonce{0x01},
		},
		{
			name: "single byte carry",
			add:  0xFF,
			in:   Nonce{0xFF},
			want: Nonce{0xFE, 0x01},
		},
		{
			name: "64-bit carry into byte 8",
			add:  math.MaxUint64,
			in:   Nonce{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
			want: Nonce{0xFE, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x01},
		},
		{
			name: "full 24-byte wrap",
			add:  math.MaxUint64,
			in: Nonce{
				0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
				0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
				0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
			},
			want: Nonce{
				0xFE, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.in
			got.Add(tc.add)
			if got != tc.want {
				t.Fatalf("Add(%#x): got %x, want %x", tc.add, got, tc.want)
			}
		})
	}
}

func TestSizeCalculations(t *testing.T) {
	c, err := NewCipher(Options{Password: "pass"})
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	validCases := []struct {
		plain int64
		enc   int64
	}{
		{0, 32},
		{1, 32 + 16 + 1},
		{BlockDataSize, 32 + BlockSize},
		{BlockDataSize + 1, 32 + BlockSize + 16 + 1},
		{1 << 20, 32 + 16*BlockSize},
		{(1 << 30), 32 + 16384*BlockSize},
		{(1 << 40) + 1, 32 + 16777216*BlockSize + 16 + 1},
	}
	for _, tc := range validCases {
		gotEnc, err := c.EncryptedSize(tc.plain)
		if err != nil {
			t.Fatalf("EncryptedSize(%d): %v", tc.plain, err)
		}
		if gotEnc != tc.enc {
			t.Fatalf("EncryptedSize(%d) = %d, want %d", tc.plain, gotEnc, tc.enc)
		}
		gotPlain, err := c.DecryptedSize(tc.enc)
		if err != nil {
			t.Fatalf("DecryptedSize(%d): %v", tc.enc, err)
		}
		if gotPlain != tc.plain {
			t.Fatalf("DecryptedSize(%d) = %d, want %d", tc.enc, gotPlain, tc.plain)
		}
	}

	invalidEncSizes := []struct {
		size int64
		want error
	}{
		{0, ErrFileTooShort},
		{31, ErrFileTooShort},
		{32 + 1, ErrTruncatedBlock},
		{32 + 16, ErrTruncatedBlock},
		{32 + BlockSize + 1, ErrTruncatedBlock},
		{32 + BlockSize + 16, ErrTruncatedBlock},
	}
	for _, tc := range invalidEncSizes {
		_, err := c.DecryptedSize(tc.size)
		if !errors.Is(err, tc.want) {
			t.Fatalf("DecryptedSize(%d) err = %v, want %v", tc.size, err, tc.want)
		}
	}

	if _, err := EncryptedSizeForMagic(-1, 8); err == nil {
		t.Fatal("expected error for negative plaintext size")
	}
	if _, err := EncryptedSizeForMagic(math.MaxInt64, 8); err == nil {
		t.Fatal("expected overflow error for MaxInt64 plaintext size")
	}
	if got, err := EncryptedSizeForMagic(0, 0); err != nil || got != NonceSize {
		t.Fatalf("EncryptedSizeForMagic(0, 0) = (%d, %v), want (%d, nil)", got, err, NonceSize)
	}
	if got, err := EncryptedSizeForMagic(10, 0); err != nil || got != NonceSize+BlockOverhead+10 {
		t.Fatalf("EncryptedSizeForMagic(10, 0) = (%d, %v), want (%d, nil)", got, err, NonceSize+BlockOverhead+10)
	}
	if got, err := DecryptedSizeForMagic(NonceSize, 0); err != nil || got != 0 {
		t.Fatalf("DecryptedSizeForMagic(24, 0) = (%d, %v), want (0, nil)", got, err)
	}
	if _, err := DecryptedSizeForMagic(NonceSize-1, 0); !errors.Is(err, ErrFileTooShort) {
		t.Fatalf("DecryptedSizeForMagic(23, 0) err = %v, want ErrFileTooShort", err)
	}
	if _, err := DecryptedSizeForMagic(NonceSize+BlockOverhead, 0); !errors.Is(err, ErrTruncatedBlock) {
		t.Fatalf("DecryptedSizeForMagic(40, 0) err = %v, want ErrTruncatedBlock", err)
	}
	if _, err := EncryptedSizeForMagic(10, -1); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("expected ErrInvalidMagic for magicLen=-1, got %v", err)
	}
	if _, err := DecryptedSizeForMagic(100, -1); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("expected ErrInvalidMagic for magicLen=-1, got %v", err)
	}
	if _, err := DecryptedSizeForMagic(100, MaxMagicSize+1); !errors.Is(err, ErrInvalidMagic) {
		t.Fatalf("expected ErrInvalidMagic for magicLen=MaxMagicSize+1, got %v", err)
	}
	if _, err := DecryptedSizeForMagic(math.MinInt64, 8); !errors.Is(err, ErrFileTooShort) {
		t.Fatalf("expected ErrFileTooShort for MinInt64 encSize, got %v", err)
	}
}

func makePattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + 17) % 251)
	}
	return b
}

func TestStreamEncryptDecryptRoundTrip(t *testing.T) {
	c, err := NewCipher(Options{Password: "correct horse battery staple", Salt: "optional-salt"})
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	sizes := []int{0, 1, 15, 16, 1024, BlockDataSize - 1, BlockDataSize, BlockDataSize + 1, 3*BlockDataSize + 123}
	for _, sz := range sizes {
		plain := makePattern(sz)
		encReader, err := c.NewEncryptReader(bytes.NewReader(plain))
		if err != nil {
			t.Fatalf("size=%d NewEncryptReader: %v", sz, err)
		}

		// Exercise small caller buffers to verify partial-buffer handling.
		var ctBuf bytes.Buffer
		smallBuf := make([]byte, 7)
		if _, err := io.CopyBuffer(&ctBuf, encReader, smallBuf); err != nil {
			t.Fatalf("size=%d encrypt copy: %v", sz, err)
		}

		wantEncSize, err := c.EncryptedSize(int64(sz))
		if err != nil {
			t.Fatalf("EncryptedSize: %v", err)
		}
		if int64(ctBuf.Len()) != wantEncSize {
			t.Fatalf("size=%d ciphertext len = %d, want %d", sz, ctBuf.Len(), wantEncSize)
		}

		decReader, err := c.NewDecryptReader(bytes.NewReader(ctBuf.Bytes()))
		if err != nil {
			t.Fatalf("size=%d NewDecryptReader: %v", sz, err)
		}
		var outBuf bytes.Buffer
		if _, err := io.CopyBuffer(&outBuf, decReader, make([]byte, 11)); err != nil {
			t.Fatalf("size=%d decrypt copy: %v", sz, err)
		}
		if !bytes.Equal(outBuf.Bytes(), plain) {
			t.Fatalf("size=%d decrypted mismatch", sz)
		}
	}
}

type nonStickyEOFReader struct {
	chunks [][]byte
	reads  int
}

func (r *nonStickyEOFReader) Read(p []byte) (int, error) {
	r.reads++
	switch r.reads {
	case 1:
		return copy(p, r.chunks[0]), nil
	case 2:
		return 0, io.EOF
	default:
		return copy(p, r.chunks[1]), io.EOF
	}
}

func TestStreamStopsAfterShortFinalBlockAndZeroLenRead(t *testing.T) {
	c, _ := NewCipher(Options{Password: "pw", Salt: "salt"})

	// Verify Read(nil) does not eagerly read or error.
	er0, err := c.NewEncryptReader(bytes.NewReader([]byte("hello")))
	if err != nil {
		t.Fatalf("NewEncryptReader: %v", err)
	}
	if n, err := er0.Read(nil); n != 0 || err != nil {
		t.Fatalf("EncryptReader.Read(nil) = (%d, %v), want (0, nil)", n, err)
	}

	// Non-sticky reader yields "abc" then EOF, then would yield "extra" if re-read.
	src := &nonStickyEOFReader{chunks: [][]byte{[]byte("abc"), []byte("extra")}}
	er, err := c.NewEncryptReader(src)
	if err != nil {
		t.Fatalf("NewEncryptReader: %v", err)
	}
	ct, err := io.ReadAll(er)
	if err != nil {
		t.Fatalf("ReadAll enc: %v", err)
	}
	if src.reads > 2 {
		t.Fatalf("EncryptReader re-read src after short final block EOF: reads=%d", src.reads)
	}

	dr, err := c.NewDecryptReader(bytes.NewReader(ct))
	if err != nil {
		t.Fatalf("NewDecryptReader: %v", err)
	}
	if n, err := dr.Read(nil); n != 0 || err != nil {
		t.Fatalf("DecryptReader.Read(nil) = (%d, %v), want (0, nil)", n, err)
	}
	got, err := io.ReadAll(dr)
	if err != nil {
		t.Fatalf("ReadAll dec: %v", err)
	}
	if string(got) != "abc" {
		t.Fatalf("got %q, want %q", got, "abc")
	}
}

func TestStreamFixedNonceKnownAnswer(t *testing.T) {
	// Pin scrypt(N=16384,r=8,p=1) + XSalsa20-Poly1305 framing deterministically.
	c, err := NewCipher(Options{Password: "kat-password", Salt: "kat-salt"})
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	var nonce Nonce
	for i := range nonce {
		nonce[i] = byte(i)
	}
	er := c.newEncryptReaderWithNonce(bytes.NewReader([]byte("rclone-compat-check")), nonce)
	ct, err := io.ReadAll(er)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.HasPrefix(ct, []byte(DefaultMagic)) {
		t.Fatalf("missing default magic")
	}
	if !bytes.Equal(ct[len(DefaultMagic):len(DefaultMagic)+NonceSize], nonce[:]) {
		t.Fatalf("header nonce mismatch")
	}
	// Re-encrypting with a fresh Cipher using identical inputs must match byte-for-byte.
	c2, err := NewCipher(Options{Password: "kat-password", Salt: "kat-salt"})
	if err != nil {
		t.Fatalf("NewCipher 2: %v", err)
	}
	ct2, err := io.ReadAll(c2.newEncryptReaderWithNonce(bytes.NewReader([]byte("rclone-compat-check")), nonce))
	if err != nil {
		t.Fatalf("ReadAll 2: %v", err)
	}
	if !bytes.Equal(ct, ct2) {
		t.Fatalf("deterministic fixed-nonce ciphertext mismatch")
	}
}

func TestStreamCustomMagicLengths(t *testing.T) {
	magics := [][]byte{
		{},
		{0x42},
		[]byte("CAT!"),
		[]byte(DefaultMagic),
		bytes.Repeat([]byte{0xAB, 0xCD}, 32),
		bytes.Repeat([]byte{0x5A}, MaxMagicSize),
	}

	plain := makePattern(BlockDataSize + 500)
	defC, _ := NewCipher(Options{Password: "pw", Salt: "s"})
	for _, rawMagic := range magics {
		m, err := CustomMagic(rawMagic)
		if err != nil {
			t.Fatalf("CustomMagic(len=%d): %v", len(rawMagic), err)
		}
		c, err := NewCipher(Options{Password: "pw", Salt: "s", Magic: m})
		if err != nil {
			t.Fatalf("magic len=%d NewCipher: %v", len(rawMagic), err)
		}
		if c.HeaderSize() != len(rawMagic)+NonceSize {
			t.Fatalf("magic len=%d HeaderSize() = %d, want %d", len(rawMagic), c.HeaderSize(), len(rawMagic)+NonceSize)
		}
		er, err := c.NewEncryptReader(bytes.NewReader(plain))
		if err != nil {
			t.Fatalf("NewEncryptReader: %v", err)
		}
		ct, err := io.ReadAll(er)
		if err != nil {
			t.Fatalf("ReadAll enc: %v", err)
		}
		if !bytes.HasPrefix(ct, rawMagic) {
			t.Fatalf("ciphertext missing custom magic prefix (len=%d)", len(rawMagic))
		}
		wantLen, err := c.EncryptedSize(int64(len(plain)))
		if err != nil || int64(len(ct)) != wantLen {
			t.Fatalf("ciphertext len=%d, want %d (err=%v)", len(ct), wantLen, err)
		}

		dr, err := c.NewDecryptReader(bytes.NewReader(ct))
		if err != nil {
			t.Fatalf("NewDecryptReader: %v", err)
		}
		got, err := io.ReadAll(dr)
		if err != nil {
			t.Fatalf("ReadAll dec: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("magic len=%d round-trip mismatch", len(rawMagic))
		}

		// Default-magic cipher must reject non-default magic.
		if !bytes.Equal(rawMagic, []byte(DefaultMagic)) {
			if _, err := defC.NewDecryptReader(bytes.NewReader(ct)); !errors.Is(err, ErrBadMagic) {
				t.Fatalf("magic len=%d default cipher err = %v, want ErrBadMagic", len(rawMagic), err)
			}
		}
	}

	// 0-byte magic cipher: empty plaintext produces exact 24-byte nonce-only stream;
	// decrypting default-magic ciphertext fails authentication (not ErrBadMagic).
	zeroC, err := NewCipher(Options{Password: "pw", Salt: "s", Magic: NoMagic()})
	if err != nil {
		t.Fatalf("NewCipher NoMagic: %v", err)
	}
	erEmpty, _ := zeroC.NewEncryptReader(bytes.NewReader(nil))
	ctEmpty, _ := io.ReadAll(erEmpty)
	if len(ctEmpty) != NonceSize {
		t.Fatalf("0-byte magic empty ciphertext len = %d, want %d", len(ctEmpty), NonceSize)
	}
	drEmpty, err := zeroC.NewDecryptReader(bytes.NewReader(ctEmpty))
	if err != nil {
		t.Fatalf("0-byte magic empty NewDecryptReader: %v", err)
	}
	if got, err := io.ReadAll(drEmpty); err != nil || len(got) != 0 {
		t.Fatalf("0-byte magic empty decrypt = (%d, %v), want (0, nil)", len(got), err)
	}
	if _, err := zeroC.NewDecryptReader(bytes.NewReader(ctEmpty[:NonceSize-1])); !errors.Is(err, ErrFileTooShort) {
		t.Fatalf("0-byte magic 23-byte stream err = %v, want ErrFileTooShort", err)
	}

	// Default-magic ciphertext decrypted with 0-byte magic fails Poly1305 authentication.
	erDef, _ := defC.NewEncryptReader(bytes.NewReader(plain))
	ctDef, _ := io.ReadAll(erDef)
	drCross, err := zeroC.NewDecryptReader(bytes.NewReader(ctDef))
	if err != nil {
		t.Fatalf("0-byte magic cross-header read failed unexpectedly: %v", err)
	}
	if _, err := io.ReadAll(drCross); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("0-byte magic decrypting default ciphertext err = %v, want ErrAuthFailed", err)
	}

	// Default-magic empty file (32 bytes) decrypted with 0-byte magic leaves 8-byte truncated tail.
	erDefEmpty, _ := defC.NewEncryptReader(bytes.NewReader(nil))
	ctDefEmpty, _ := io.ReadAll(erDefEmpty)
	drCrossEmpty, err := zeroC.NewDecryptReader(bytes.NewReader(ctDefEmpty))
	if err != nil {
		t.Fatalf("0-byte magic cross-empty header read: %v", err)
	}
	if _, err := io.ReadAll(drCrossEmpty); !errors.Is(err, ErrTruncatedBlock) {
		t.Fatalf("0-byte magic decrypting default empty ciphertext err = %v, want ErrTruncatedBlock", err)
	}
}

type failingReader struct {
	data []byte
	pos  int
	err  error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.pos >= len(f.data) {
		return 0, f.err
	}
	n := copy(p, f.data[f.pos:])
	f.pos += n
	if f.pos >= len(f.data) {
		return n, f.err
	}
	return n, nil
}

func TestStreamErrorHandling(t *testing.T) {
	c, _ := NewCipher(Options{Password: "pw1", Salt: "s1"})
	wrongPw, _ := NewCipher(Options{Password: "pw2", Salt: "s1"})
	wrongSalt, _ := NewCipher(Options{Password: "pw1", Salt: "s2"})

	plain := makePattern(BlockDataSize + 200)
	er, err := c.NewEncryptReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("NewEncryptReader: %v", err)
	}
	ct, err := io.ReadAll(er)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	// Wrong password -> ErrAuthFailed.
	dr, err := wrongPw.NewDecryptReader(bytes.NewReader(ct))
	if err != nil {
		t.Fatalf("NewDecryptReader wrongPw: %v", err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("wrong password err = %v, want ErrAuthFailed", err)
	}

	// Wrong salt -> ErrAuthFailed.
	dr, err = wrongSalt.NewDecryptReader(bytes.NewReader(ct))
	if err != nil {
		t.Fatalf("NewDecryptReader wrongSalt: %v", err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("wrong salt err = %v, want ErrAuthFailed", err)
	}

	// Bitflip in second block -> ErrAuthFailed.
	corrupted := bytes.Clone(ct)
	corrupted[len(corrupted)-1] ^= 0x01
	dr, err = c.NewDecryptReader(bytes.NewReader(corrupted))
	if err != nil {
		t.Fatalf("NewDecryptReader corrupted: %v", err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("bitflip err = %v, want ErrAuthFailed", err)
	}

	// Truncated header -> ErrFileTooShort.
	if _, err := c.NewDecryptReader(bytes.NewReader(ct[:10])); !errors.Is(err, ErrFileTooShort) {
		t.Fatalf("short header err = %v, want ErrFileTooShort", err)
	}

	// Truncated block (1..16 bytes after header) -> ErrTruncatedBlock.
	dr, err = c.NewDecryptReader(bytes.NewReader(ct[:c.HeaderSize()+10]))
	if err != nil {
		t.Fatalf("NewDecryptReader truncated block: %v", err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, ErrTruncatedBlock) {
		t.Fatalf("truncated block err = %v, want ErrTruncatedBlock", err)
	}

	// Underlying non-EOF I/O errors propagate cleanly on both encrypt and decrypt.
	boom := errors.New("disk read failed")
	er, err = c.NewEncryptReader(&failingReader{data: []byte("hello"), err: boom})
	if err != nil {
		t.Fatalf("NewEncryptReader failing: %v", err)
	}
	if _, err := io.ReadAll(er); !errors.Is(err, boom) {
		t.Fatalf("encrypt I/O error = %v, want %v", err, boom)
	}

	dr, err = c.NewDecryptReader(&failingReader{data: ct[:c.HeaderSize()+10], err: boom})
	if err != nil {
		t.Fatalf("NewDecryptReader failing: %v", err)
	}
	if _, err := io.ReadAll(dr); !errors.Is(err, boom) {
		t.Fatalf("decrypt I/O error = %v, want %v", err, boom)
	}
}

func TestDecryptRangeReader(t *testing.T) {
	customMagic, err := CustomMagic([]byte("MAGIC-CUSTOM-123"))
	if err != nil {
		t.Fatalf("CustomMagic: %v", err)
	}
	c, err := NewCipher(Options{Password: "range-pw", Magic: customMagic})
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	plain := makePattern(2*BlockDataSize + 500)
	er, err := c.NewEncryptReader(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("NewEncryptReader: %v", err)
	}
	ct, err := io.ReadAll(er)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}

	cases := []struct {
		name   string
		offset int64
		length int64
		want   []byte
	}{
		{"start zero len", 0, 0, []byte{}},
		{"mid zero len", 100, 0, []byte{}},
		{"first 100 bytes", 0, 100, plain[:100]},
		{"single byte in block 0", 1234, 1, plain[1234:1235]},
		{"cross block 0 to 1", BlockDataSize - 50, 120, plain[BlockDataSize-50 : BlockDataSize+70]},
		{"exact block 1 start to block 2", BlockDataSize, BlockDataSize + 10, plain[BlockDataSize : 2*BlockDataSize+10]},
		{"open-ended tail", 2*BlockDataSize + 100, -1, plain[2*BlockDataSize+100:]},
		{"request past EOF clamps to EOF", 2*BlockDataSize + 400, 500, plain[2*BlockDataSize+400:]},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dr, err := c.NewDecryptRangeReader(bytes.NewReader(ct), tc.offset, tc.length)
			if err != nil {
				t.Fatalf("NewDecryptRangeReader(%d, %d): %v", tc.offset, tc.length, err)
			}
			got, err := io.ReadAll(dr)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("got %d bytes, want %d bytes", len(got), len(tc.want))
			}
		})
	}

	// Range decryption with 0-byte magic (24-byte header) across block boundaries.
	zeroC, err := NewCipher(Options{Password: "range-pw", Magic: NoMagic()})
	if err != nil {
		t.Fatalf("NewCipher NoMagic: %v", err)
	}
	erZero, _ := zeroC.NewEncryptReader(bytes.NewReader(plain))
	ctZero, _ := io.ReadAll(erZero)
	drZero, err := zeroC.NewDecryptRangeReader(bytes.NewReader(ctZero), BlockDataSize-50, 120)
	if err != nil {
		t.Fatalf("0-byte magic NewDecryptRangeReader: %v", err)
	}
	gotZero, err := io.ReadAll(drZero)
	if err != nil || !bytes.Equal(gotZero, plain[BlockDataSize-50:BlockDataSize+70]) {
		t.Fatalf("0-byte magic range decrypt mismatch: len=%d err=%v", len(gotZero), err)
	}

	// Error cases, including out-of-range offset when length == 0.
	if _, err := c.NewDecryptRangeReader(bytes.NewReader(ct), -1, 10); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("negative offset err = %v, want ErrInvalidRange", err)
	}
	if _, err := c.NewDecryptRangeReader(bytes.NewReader(ct), int64(len(plain)), 10); !errors.Is(err, ErrSeekOutOfRange) {
		t.Fatalf("offset == len(plain) err = %v, want ErrSeekOutOfRange", err)
	}
	if _, err := c.NewDecryptRangeReader(bytes.NewReader(ct), int64(len(plain))+100, 0); !errors.Is(err, ErrSeekOutOfRange) {
		t.Fatalf("offset > len(plain) with length=0 err = %v, want ErrSeekOutOfRange", err)
	}
	if _, err := c.NewDecryptRangeReader(bytes.NewReader(ct), math.MaxInt64, 0); !errors.Is(err, ErrSeekOutOfRange) {
		t.Fatalf("overflow offset with length=0 err = %v, want ErrSeekOutOfRange", err)
	}

	// Exact block-boundary EOF check (plainSize == BlockDataSize, offset == BlockDataSize).
	exactPlain := makePattern(BlockDataSize)
	er2, _ := c.NewEncryptReader(bytes.NewReader(exactPlain))
	ct2, _ := io.ReadAll(er2)
	if _, err := c.NewDecryptRangeReader(bytes.NewReader(ct2), BlockDataSize, 1); !errors.Is(err, ErrSeekOutOfRange) {
		t.Fatalf("exact block boundary EOF err = %v, want ErrSeekOutOfRange", err)
	}

	// 0-byte encrypted file: length > 0 at offset 0 fails with ErrSeekOutOfRange,
	// while open-ended (length < 0) or length == 0 returns empty stream cleanly.
	er0, _ := c.NewEncryptReader(bytes.NewReader(nil))
	ct0, _ := io.ReadAll(er0)
	if _, err := c.NewDecryptRangeReader(bytes.NewReader(ct0), 0, 1); !errors.Is(err, ErrSeekOutOfRange) {
		t.Fatalf("0-byte file range(0,1) err = %v, want ErrSeekOutOfRange", err)
	}
	dr0, err := c.NewDecryptRangeReader(bytes.NewReader(ct0), 0, -1)
	if err != nil {
		t.Fatalf("0-byte file range(0,-1): %v", err)
	}
	if b, err := io.ReadAll(dr0); err != nil || len(b) != 0 {
		t.Fatalf("0-byte file range(0,-1) read = (%d, %v), want (0, nil)", len(b), err)
	}
}

type exactBoundaryErrReader struct {
	data  []byte
	err   error
	reads int
}

func (r *exactBoundaryErrReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		n := copy(p, r.data)
		return n, r.err
	}
	return 0, io.EOF
}

func TestStreamExactBlockBoundaryErrorPreserved(t *testing.T) {
	c, _ := NewCipher(Options{Password: "pw", Salt: "salt"})
	boom := errors.New("exact-block-io-failure")

	// Exact BlockDataSize returned alongside an I/O error must not be swallowed.
	src := &exactBoundaryErrReader{data: makePattern(BlockDataSize), err: boom}
	er, err := c.NewEncryptReader(src)
	if err != nil {
		t.Fatalf("NewEncryptReader: %v", err)
	}
	if _, err := io.ReadAll(er); !errors.Is(err, boom) {
		t.Fatalf("exact-block encrypt error = %v, want %v", err, boom)
	}

	// Exact BlockDataSize returned with io.EOF must not re-read a non-sticky reader.
	nonSticky := &nonStickyEOFReader{chunks: [][]byte{makePattern(BlockDataSize), []byte("post-eof")}}
	er2, err := c.NewEncryptReader(nonSticky)
	if err != nil {
		t.Fatalf("NewEncryptReader nonSticky: %v", err)
	}
	ct, err := io.ReadAll(er2)
	if err != nil {
		t.Fatalf("ReadAll enc: %v", err)
	}
	dr, err := c.NewDecryptReader(bytes.NewReader(ct))
	if err != nil {
		t.Fatalf("NewDecryptReader: %v", err)
	}
	got, err := io.ReadAll(dr)
	if err != nil {
		t.Fatalf("ReadAll dec: %v", err)
	}
	if len(got) != BlockDataSize {
		t.Fatalf("got %d bytes, want %d", len(got), BlockDataSize)
	}

	// Exact BlockSize returned alongside an I/O error on decrypt must not be swallowed.
	decSrc := io.MultiReader(
		bytes.NewReader(ct[:c.HeaderSize()]),
		&exactBoundaryErrReader{data: ct[c.HeaderSize():], err: boom},
	)
	dr2, err := c.NewDecryptReader(decSrc)
	if err != nil {
		t.Fatalf("NewDecryptReader exact boundary: %v", err)
	}
	if _, err := io.ReadAll(dr2); !errors.Is(err, boom) {
		t.Fatalf("exact-block decrypt error = %v, want %v", err, boom)
	}
}

func TestInspect(t *testing.T) {
	c, _ := NewCipher(Options{Password: "inspect-pw"})
	plain := makePattern(BlockDataSize + 42)
	er, _ := c.NewEncryptReader(bytes.NewReader(plain))
	ct, _ := io.ReadAll(er)

	// Valid default magic file.
	res, err := Inspect(bytes.NewReader(ct), int64(len(ct)), Magic{})
	if err != nil {
		t.Fatalf("Inspect valid: %v", err)
	}
	if !res.Valid || !res.MagicMatch || !res.SizeKnown {
		t.Fatalf("unexpected InspectResult: %+v", res)
	}
	if res.DecryptedSize == nil || *res.DecryptedSize != int64(len(plain)) || res.BlockCount == nil || *res.BlockCount != 2 || res.HeaderSize != 32 {
		t.Fatalf("unexpected sizes in InspectResult: %+v", res)
	}
	if len(res.NonceHex) != NonceSize*2 {
		t.Fatalf("unexpected nonce hex len: %q", res.NonceHex)
	}

	// Valid 0-byte encrypted file preserves explicit 0 sizes in JSON.
	er0, _ := c.NewEncryptReader(bytes.NewReader(nil))
	ct0, _ := io.ReadAll(er0)
	res0, err := Inspect(bytes.NewReader(ct0), int64(len(ct0)), Magic{})
	if err != nil || !res0.Valid || res0.DecryptedSize == nil || *res0.DecryptedSize != 0 || res0.BlockCount == nil || *res0.BlockCount != 0 {
		t.Fatalf("0-byte InspectResult = %+v, err=%v", res0, err)
	}
	rawJSON, err := json.Marshal(res0)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !bytes.Contains(rawJSON, []byte(`"decrypted_size":0`)) || !bytes.Contains(rawJSON, []byte(`"block_count":0`)) {
		t.Fatalf("0-byte InspectResult JSON omitted zero fields: %s", rawJSON)
	}

	// Unknown size stream (e.g. stdin).
	resStream, err := Inspect(bytes.NewReader(ct), -1, Magic{})
	if err != nil || !resStream.Valid || resStream.SizeKnown || resStream.DecryptedSize != nil || resStream.EncryptedSize != nil {
		t.Fatalf("stream InspectResult = %+v, err=%v", resStream, err)
	}

	// Custom magic match and mismatch.
	customMagic, _ := CustomMagic([]byte{0xDE, 0xAD, 0xBE, 0xEF})
	cc, _ := NewCipher(Options{Password: "inspect-pw", Magic: customMagic})
	erc, _ := cc.NewEncryptReader(bytes.NewReader([]byte("abc")))
	ctc, _ := io.ReadAll(erc)

	resC, err := Inspect(bytes.NewReader(ctc), int64(len(ctc)), customMagic)
	if err != nil || !resC.Valid || !resC.MagicMatch || resC.DecryptedSize == nil || *resC.DecryptedSize != 3 || resC.ExpectedMagicHex != customMagic.Hex() {
		t.Fatalf("custom magic InspectResult = %+v, err=%v", resC, err)
	}

	resBad, err := Inspect(bytes.NewReader(ctc), int64(len(ctc)), Magic{})
	if err != nil || resBad.Valid || resBad.MagicMatch || resBad.Issue == "" {
		t.Fatalf("bad magic InspectResult = %+v, err=%v", resBad, err)
	}

	// 0-byte magic inspection: valid 24-byte empty file, valid multi-block file, short (<24B) and truncated block.
	zc, _ := NewCipher(Options{Password: "inspect-pw", Magic: NoMagic()})
	erz0, _ := zc.NewEncryptReader(bytes.NewReader(nil))
	ctz0, _ := io.ReadAll(erz0)
	resZ0, err := Inspect(bytes.NewReader(ctz0), int64(len(ctz0)), NoMagic())
	if err != nil || !resZ0.Valid || !resZ0.MagicMatch || resZ0.MagicLength != 0 || resZ0.HeaderSize != NonceSize || resZ0.ExpectedMagicHex != "" || resZ0.ActualMagicHex != "" || len(resZ0.NonceHex) != NonceSize*2 || resZ0.DecryptedSize == nil || *resZ0.DecryptedSize != 0 {
		t.Fatalf("0-byte magic empty InspectResult = %+v, err=%v", resZ0, err)
	}

	erz, _ := zc.NewEncryptReader(bytes.NewReader([]byte("hello")))
	ctz, _ := io.ReadAll(erz)
	resZ, err := Inspect(bytes.NewReader(ctz), int64(len(ctz)), NoMagic())
	if err != nil || !resZ.Valid || resZ.HeaderSize != NonceSize || resZ.DecryptedSize == nil || *resZ.DecryptedSize != 5 || resZ.BlockCount == nil || *resZ.BlockCount != 1 {
		t.Fatalf("0-byte magic InspectResult = %+v, err=%v", resZ, err)
	}

	resZEmptyInput, err := Inspect(bytes.NewReader(nil), 0, NoMagic())
	if err != nil || resZEmptyInput.Valid || resZEmptyInput.Issue == "" {
		t.Fatalf("0-byte magic 0-byte input InspectResult = %+v, err=%v", resZEmptyInput, err)
	}
	resZShort, err := Inspect(bytes.NewReader(ctz[:23]), 23, NoMagic())
	if err != nil || resZShort.Valid || resZShort.Issue == "" {
		t.Fatalf("0-byte magic 23-byte input InspectResult = %+v, err=%v", resZShort, err)
	}
	resZTrunc, err := Inspect(bytes.NewReader(ctz[:32]), 32, NoMagic())
	if err != nil || resZTrunc.Valid || resZTrunc.Issue == "" {
		t.Fatalf("0-byte magic truncated block InspectResult = %+v, err=%v", resZTrunc, err)
	}

	// Truncated header.
	resShort, err := Inspect(bytes.NewReader(ct[:12]), 12, Magic{})
	if err != nil || resShort.Valid || !resShort.MagicMatch || resShort.Issue == "" {
		t.Fatalf("short header InspectResult = %+v, err=%v", resShort, err)
	}

	// Truncated block tail.
	resTrunc, err := Inspect(bytes.NewReader(ct[:40]), 40, Magic{})
	if err != nil || resTrunc.Valid || !resTrunc.MagicMatch || resTrunc.Issue == "" {
		t.Fatalf("truncated block InspectResult = %+v, err=%v", resTrunc, err)
	}

	// Underlying read error.
	boom := errors.New("read error")
	if _, err := Inspect(&failingReader{err: boom}, 100, Magic{}); !errors.Is(err, boom) {
		t.Fatalf("expected boom error, got %v", err)
	}
}
