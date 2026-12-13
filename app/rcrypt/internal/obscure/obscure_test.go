package obscure

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestObscureAndRevealVectors(t *testing.T) {
	// Official rclone obscure vectors.
	vectors := []struct {
		plain    string
		iv       string
		obscured string
	}{
		{"", "aaaaaaaaaaaaaaaa", "YWFhYWFhYWFhYWFhYWFhYQ"},
		{"potato", "aaaaaaaaaaaaaaaa", "YWFhYWFhYWFhYWFhYWFhYXMaGgIlEQ"},
		{"potato", "bbbbbbbbbbbbbbbb", "YmJiYmJiYmJiYmJiYmJiYp3gcEWbAw"},
	}

	for _, tc := range vectors {
		got, err := obscureWithReader(tc.plain, strings.NewReader(tc.iv))
		if err != nil {
			t.Fatalf("obscureWithReader(%q) failed: %v", tc.plain, err)
		}
		if got != tc.obscured {
			t.Errorf("obscure(%q) = %q, want %q", tc.plain, got, tc.obscured)
		}

		revealed, err := Reveal(tc.obscured)
		if err != nil {
			t.Fatalf("Reveal(%q) failed: %v", tc.obscured, err)
		}
		if revealed != tc.plain {
			t.Errorf("Reveal(%q) = %q, want %q", tc.obscured, revealed, tc.plain)
		}
	}
}

func TestObscureRoundTripRandomIV(t *testing.T) {
	inputs := []string{"", "simple", "pa$$w0rd!@#\n\t\x00unicode-密码"}
	for _, in := range inputs {
		a, err := Obscure(in)
		if err != nil {
			t.Fatalf("Obscure(%q) error: %v", in, err)
		}
		b, err := Obscure(in)
		if err != nil {
			t.Fatalf("Obscure(%q) second error: %v", in, err)
		}
		if a == b {
			t.Errorf("two calls to Obscure(%q) produced identical output %q", in, a)
		}
		out, err := Reveal(a)
		if err != nil {
			t.Fatalf("Reveal(%q) error: %v", a, err)
		}
		if out != in {
			t.Errorf("round-trip mismatch: got %q, want %q", out, in)
		}
	}
}

func TestRevealErrors(t *testing.T) {
	if _, err := Reveal(""); !errors.Is(err, ErrTooShort) {
		t.Errorf("expected ErrTooShort for empty input, got %v", err)
	}
	if _, err := Reveal("aGVsbG8"); !errors.Is(err, ErrTooShort) {
		t.Errorf("expected ErrTooShort for short input, got %v", err)
	}
	if _, err := Reveal("YmJiYmJiYmJiYmJiYmJiYp*gcEWbAw"); err == nil {
		t.Error("expected error for invalid base64 character")
	}
}

func TestGeneratePassword(t *testing.T) {
	for _, bits := range []int{128, 256, 512, 1024} {
		pw, err := GeneratePassword(bits)
		if err != nil {
			t.Fatalf("GeneratePassword(%d) failed: %v", bits, err)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(pw)
		if err != nil {
			t.Fatalf("GeneratePassword(%d) not valid RawURL base64: %v", bits, err)
		}
		if len(decoded) != bits/8 {
			t.Errorf("GeneratePassword(%d) decoded len = %d, want %d", bits, len(decoded), bits/8)
		}
		if strings.ContainsAny(pw, "$`\"\\=+/") {
			t.Errorf("GeneratePassword(%d) contains unsafe shell/padding chars: %q", bits, pw)
		}
	}

	for _, badBits := range []int{0, -1, 64, 192, 2048} {
		if _, err := GeneratePassword(badBits); !errors.Is(err, ErrInvalidBits) {
			t.Errorf("GeneratePassword(%d) expected ErrInvalidBits, got %v", badBits, err)
		}
	}

	// Deterministic short-read failure test
	if _, err := generatePasswordWithReader(128, bytes.NewReader([]byte{1, 2, 3})); err == nil {
		t.Error("expected error on short RNG read")
	}
}
