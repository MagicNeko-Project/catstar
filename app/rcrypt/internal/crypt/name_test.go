package crypt

import (
	"errors"
	"strings"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func newZeroKeyCipher(t *testing.T, mode NameMode, enc NameEncoding, dirEncrypt bool, suffix string) *Cipher {
	t.Helper()
	c, err := NewCipher(Options{
		NameMode:          mode,
		NameEncoding:      enc,
		DirNameEncryption: boolPtr(dirEncrypt),
		Suffix:            suffix,
	})
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	return c
}

// Official rclone zero-key vectors verify exact byte-for-byte wire compatibility
// for AES-256-EME + PKCS#7 across base32, base64, and base32768 encodings.
func TestStandardNameVectors(t *testing.T) {
	tests := []struct {
		enc             NameEncoding
		caseInsensitive bool
		vectors         []struct{ plain, encrypted string }
	}{
		{
			enc:             NameEncodingBase32,
			caseInsensitive: true,
			vectors: []struct{ plain, encrypted string }{
				{"", ""},
				{"1", "p0e52nreeaj0a5ea7s64m4j72s"},
				{"12", "l42g6771hnv3an9cgc8cr2n1ng"},
				{"123", "qgm4avr35m5loi1th53ato71v0"},
				{"123456789012345", "eeam3li4rnommi3a762h5n7meg"},
				{"1234567890123456", "mijbj0frqf6ms7frcr6bd9h0env53jv96pjaaoirk7forcgpt70g"},
				{"1/12/123", "p0e52nreeaj0a5ea7s64m4j72s/l42g6771hnv3an9cgc8cr2n1ng/qgm4avr35m5loi1th53ato71v0"},
			},
		},
		{
			enc: NameEncodingBase64,
			vectors: []struct{ plain, encrypted string }{
				{"", ""},
				{"1", "yBxRX25ypgUVyj8MSxJnFw"},
				{"12", "qQUDHOGN_jVdLIMQzYrhvA"},
				{"123", "1CxFf2Mti1xIPYlGruDh-A"},
				{"123456789012345", "c5Vh1kTd8WtIajmFEtz2dA"},
				{"1234567890123456", "tKa5gfvTzW4d-2bMtqYgdf5Rz-k2ZqViW6HfjbIZ6cE"},
				{"1/12/123", "yBxRX25ypgUVyj8MSxJnFw/qQUDHOGN_jVdLIMQzYrhvA/1CxFf2Mti1xIPYlGruDh-A"},
			},
		},
		{
			enc: NameEncodingBase32768,
			vectors: []struct{ plain, encrypted string }{
				{"", ""},
				{"1", "詮㪗鐮僀伎作㻖㢧⪟"},
				{"12", "竢朧䉱虃光塬䟛⣡蓟"},
				{"123", "遶㞟鋅缕袡鲅ⵝ蝁ꌟ"},
				{"123456789012345", "怪绕滻蕶肣但⠥荖惟"},
				{"1234567890123456", "肳哀旚挶靏鏻㾭䱠慟㪳ꏆ賊兲铧敻塹魀ʟ"},
				{"1/12/123", "詮㪗鐮僀伎作㻖㢧⪟/竢朧䉱虃光塬䟛⣡蓟/遶㞟鋅缕袡鲅ⵝ蝁ꌟ"},
			},
		},
	}

	for _, suite := range tests {
		t.Run(string(suite.enc), func(t *testing.T) {
			c := newZeroKeyCipher(t, NameModeStandard, suite.enc, true, "")
			for _, v := range suite.vectors {
				gotEnc, err := c.EncryptFileName(v.plain)
				if err != nil {
					t.Fatalf("EncryptFileName(%q): %v", v.plain, err)
				}
				if gotEnc != v.encrypted {
					t.Fatalf("EncryptFileName(%q) = %q, want %q", v.plain, gotEnc, v.encrypted)
				}
				gotDec, err := c.DecryptFileName(v.encrypted)
				if err != nil {
					t.Fatalf("DecryptFileName(%q): %v", v.encrypted, err)
				}
				if gotDec != v.plain {
					t.Fatalf("DecryptFileName(%q) = %q, want %q", v.encrypted, gotDec, v.plain)
				}
				if suite.caseInsensitive && v.encrypted != "" {
					gotUpper, err := c.DecryptFileName(strings.ToUpper(v.encrypted))
					if err != nil || gotUpper != v.plain {
						t.Fatalf("case-insensitive DecryptFileName(%q) = (%q, %v), want %q", v.encrypted, gotUpper, err, v.plain)
					}
				}
			}
		})
	}
}

func TestDirNameEncryptionOption(t *testing.T) {
	cNoDir := newZeroKeyCipher(t, NameModeStandard, NameEncodingBase32, false, "")

	encFile, err := cNoDir.EncryptFileName("1/12/123")
	if err != nil {
		t.Fatalf("EncryptFileName: %v", err)
	}
	wantFile := "1/12/qgm4avr35m5loi1th53ato71v0"
	if encFile != wantFile {
		t.Fatalf("EncryptFileName with dirEncrypt=false: got %q, want %q", encFile, wantFile)
	}
	decFile, err := cNoDir.DecryptFileName(encFile)
	if err != nil || decFile != "1/12/123" {
		t.Fatalf("DecryptFileName with dirEncrypt=false: got (%q, %v)", decFile, err)
	}

	encDir, err := cNoDir.EncryptDirName("1/12")
	if err != nil || encDir != "1/12" {
		t.Fatalf("EncryptDirName with dirEncrypt=false: got (%q, %v)", encDir, err)
	}
	decDir, err := cNoDir.DecryptDirName("1/12")
	if err != nil || decDir != "1/12" {
		t.Fatalf("DecryptDirName with dirEncrypt=false: got (%q, %v)", decDir, err)
	}

	cDir := newZeroKeyCipher(t, NameModeStandard, NameEncodingBase32, true, "")
	encDir, err = cDir.EncryptDirName("1/12")
	if err != nil || encDir != "p0e52nreeaj0a5ea7s64m4j72s/l42g6771hnv3an9cgc8cr2n1ng" {
		t.Fatalf("EncryptDirName with dirEncrypt=true: got (%q, %v)", encDir, err)
	}
	decDir, err = cDir.DecryptDirName(encDir)
	if err != nil || decDir != "1/12" {
		t.Fatalf("DecryptDirName with dirEncrypt=true: got (%q, %v)", decDir, err)
	}
}

func TestObfuscateAndOffNameVectors(t *testing.T) {
	// Off mode: default .bin, custom .jpg, none.
	cOff := newZeroKeyCipher(t, NameModeOff, NameEncodingBase32, true, "")
	if got, err := cOff.EncryptFileName("1/12/123"); err != nil || got != "1/12/123.bin" {
		t.Fatalf("off default: got (%q, %v)", got, err)
	}
	if got, err := cOff.DecryptFileName("1/12/123.bin"); err != nil || got != "1/12/123" {
		t.Fatalf("off decrypt default: got (%q, %v)", got, err)
	}
	if got, err := cOff.EncryptFileName(""); err != nil || got != "" {
		t.Fatalf("off empty: got (%q, %v)", got, err)
	}
	if got, err := cOff.EncryptFileName("dir/"); err != nil || got != "dir/" {
		t.Fatalf("off trailing slash enc: got (%q, %v)", got, err)
	}
	if got, err := cOff.DecryptFileName("dir/"); err != nil || got != "dir/" {
		t.Fatalf("off trailing slash dec: got (%q, %v)", got, err)
	}
	if _, err := cOff.DecryptFileName(".bin"); !errors.Is(err, ErrNotEncryptedName) {
		t.Fatalf("off decrypt '.bin': got %v, want ErrNotEncryptedName", err)
	}
	if _, err := cOff.DecryptFileName("dir/.bin"); !errors.Is(err, ErrNotEncryptedName) {
		t.Fatalf("off decrypt 'dir/.bin': got %v, want ErrNotEncryptedName", err)
	}
	if _, err := cOff.DecryptFileName("1/12/123.bix"); !errors.Is(err, ErrNotEncryptedName) {
		t.Fatalf("off decrypt wrong suffix: got %v, want ErrNotEncryptedName", err)
	}
	if got, err := cOff.EncryptDirName("1/12"); err != nil || got != "1/12" {
		t.Fatalf("off EncryptDirName: got (%q, %v)", got, err)
	}

	cCustom := newZeroKeyCipher(t, NameModeOff, NameEncodingBase32, true, "jpg")
	if got, err := cCustom.EncryptFileName("a/b"); err != nil || got != "a/b.jpg" {
		t.Fatalf("off custom suffix: got (%q, %v)", got, err)
	}
	if got, err := cCustom.DecryptFileName("a/b.jpg"); err != nil || got != "a/b" {
		t.Fatalf("off decrypt custom suffix: got (%q, %v)", got, err)
	}

	cNone := newZeroKeyCipher(t, NameModeOff, NameEncodingBase32, true, "none")
	if got, err := cNone.EncryptFileName("a/b"); err != nil || got != "a/b" {
		t.Fatalf("off none suffix: got (%q, %v)", got, err)
	}
	if got, err := cNone.DecryptFileName("a/b"); err != nil || got != "a/b" {
		t.Fatalf("off decrypt none suffix: got (%q, %v)", got, err)
	}

	// Obfuscate mode official rclone vectors (zero key).
	cObf := newZeroKeyCipher(t, NameModeObfuscate, NameEncodingBase32, true, "")
	obfVectors := []struct{ plain, encrypted string }{
		{"1/12/123/!hello", "49.6/99.23/150.890/53.!!lipps"},
		{"\u00a1", "161.\u00e4"},
		{"\u03a0", "160.\u03c2"},
		{string([]byte{0xff, 'a'}), "!." + string([]byte{0xff, 'a'})},
	}
	for _, v := range obfVectors {
		gotEnc, err := cObf.EncryptFileName(v.plain)
		if err != nil || gotEnc != v.encrypted {
			t.Fatalf("obfuscate(%q) = (%q, %v), want %q", v.plain, gotEnc, err, v.encrypted)
		}
		gotDec, err := cObf.DecryptFileName(v.encrypted)
		if err != nil || gotDec != v.plain {
			t.Fatalf("deobfuscate(%q) = (%q, %v), want %q", v.encrypted, gotDec, err, v.plain)
		}
	}

	// Invalid obfuscated inputs.
	for _, bad := range []string{"nodot", "abc.hello", "-5.hello", "256.hello", "53.", "53.lipps!"} {
		if _, err := cObf.DecryptFileName(bad); !errors.Is(err, ErrNotEncryptedName) {
			t.Fatalf("deobfuscate(%q) err = %v, want ErrNotEncryptedName", bad, err)
		}
	}
}

func TestNormalizedNameOptions(t *testing.T) {
	c, err := NewCipher(Options{
		NameMode:     NameMode(" STANDARD "),
		NameEncoding: NameEncoding(" BASE64 "),
	})
	if err != nil {
		t.Fatalf("NewCipher with mixed-case options: %v", err)
	}
	enc, err := c.EncryptFileName("1")
	if err != nil || enc != "yBxRX25ypgUVyj8MSxJnFw" {
		t.Fatalf("EncryptFileName('1') = (%q, %v), want yBxRX25ypgUVyj8MSxJnFw", enc, err)
	}
	dec, err := c.DecryptFileName(enc)
	if err != nil || dec != "1" {
		t.Fatalf("DecryptFileName = (%q, %v), want '1'", dec, err)
	}

	cOff, err := NewCipher(Options{NameMode: NameMode(" OFF ")})
	if err != nil {
		t.Fatalf("NewCipher with OFF: %v", err)
	}
	if got, err := cOff.EncryptFileName("foo"); err != nil || got != "foo.bin" {
		t.Fatalf("OFF EncryptFileName = (%q, %v), want foo.bin", got, err)
	}
}

func TestStandardNameErrorsAndLimits(t *testing.T) {
	c, err := NewCipher(Options{Password: "real-pass", Salt: "real-salt"})
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	// Max length succeeds; max+1 fails cleanly without panicking.
	maxSeg := strings.Repeat("a", maxNamePlaintextBytes)
	encMax, err := c.EncryptFileName(maxSeg)
	if err != nil {
		t.Fatalf("max segment encrypt failed: %v", err)
	}
	decMax, err := c.DecryptFileName(encMax)
	if err != nil || decMax != maxSeg {
		t.Fatalf("max segment round-trip failed: err=%v len=%d", err, len(decMax))
	}

	tooLong := strings.Repeat("a", maxNamePlaintextBytes+1)
	if _, err := c.EncryptFileName(tooLong); !errors.Is(err, ErrSegmentTooLong) {
		t.Fatalf("too long segment err = %v, want ErrSegmentTooLong", err)
	}

	// Reject '=' padding in base32, corrupt encoding, non-block-aligned input, and overly long decoded input.
	if _, err := c.DecryptFileName("64="); !errors.Is(err, ErrNotEncryptedName) {
		t.Fatalf("padded base32 err = %v, want ErrNotEncryptedName", err)
	}
	if _, err := c.DecryptFileName("not!valid!base32"); !errors.Is(err, ErrNotEncryptedName) {
		t.Fatalf("corrupt base32 err = %v, want ErrNotEncryptedName", err)
	}
	if _, err := c.DecryptFileName(encodeNameBytes(NameEncodingBase32, []byte("short"))); !errors.Is(err, ErrSegmentNotAligned) {
		t.Fatalf("unaligned base32 err = %v, want ErrSegmentNotAligned", err)
	}
	if _, err := c.DecryptFileName(strings.Repeat("a", 3328)); !errors.Is(err, ErrSegmentTooLong) {
		t.Fatalf("too long decoded err = %v, want ErrSegmentTooLong", err)
	}
	// Wrong key decrypts to invalid padding (virtually certain on a deterministic block).
	other, _ := NewCipher(Options{Password: "other-pass", Salt: "real-salt"})
	encHello, err := c.EncryptFileName("hello.txt")
	if err != nil {
		t.Fatalf("EncryptFileName: %v", err)
	}
	if _, err := other.DecryptFileName(encHello); !errors.Is(err, ErrInvalidPadding) {
		t.Fatalf("wrong key DecryptFileName err = %v, want ErrInvalidPadding", err)
	}
}

func TestValidateSafeBaseName(t *testing.T) {
	valid := []string{"report.pdf", ".env", "my file (1).txt", "日本語.tar.zst", "..hidden"}
	for _, name := range valid {
		if err := ValidateSafeBaseName(name); err != nil {
			t.Fatalf("ValidateSafeBaseName(%q) unexpected err: %v", name, err)
		}
	}

	invalid := []string{"", ".", "..", "a/b", "a\\b", "/etc/passwd", "bad\x00name", "line\nbreak", "del\x7fchar"}
	for _, name := range invalid {
		if err := ValidateSafeBaseName(name); !errors.Is(err, ErrUnsafeDecryptedName) {
			t.Fatalf("ValidateSafeBaseName(%q) err = %v, want ErrUnsafeDecryptedName", name, err)
		}
	}
}
