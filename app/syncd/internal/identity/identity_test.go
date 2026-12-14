package identity

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestParseAndFormatDeviceIDVectors(t *testing.T) {
	const canonical = "P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2"

	validInputs := []string{
		canonical,
		strings.ToLower(canonical),
		strings.ReplaceAll(canonical, "-", ""),
		strings.ReplaceAll(canonical, "-", " "),
		"  " + canonical + "\n",
	}

	var expected DeviceID
	for i, input := range validInputs {
		id, err := ParseDeviceID(input)
		if err != nil {
			t.Fatalf("case %d (%q): unexpected error: %v", i, input, err)
		}
		if id.String() != canonical {
			t.Fatalf("case %d (%q): got %q, want %q", i, input, id.String(), canonical)
		}
		if id.Short() != "P56IOI7" {
			t.Fatalf("case %d: short ID got %q, want P56IOI7", i, id.Short())
		}
		if i == 0 {
			expected = id
		} else if id.Compare(expected) != 0 {
			t.Fatalf("case %d: parsed bytes differ from canonical vector", i)
		}
	}
}

func TestParseDeviceIDRejectsInvalidInputs(t *testing.T) {
	invalidInputs := []struct {
		name  string
		input string
	}{
		{"empty", ""},
		{"too_short", "P56IOI7"},
		{"legacy_no_check_digits", "P56IOI7MZJNU2IQGDREYDM2MGTMGL3BXNPQ6W5BTBBZ4TJXZWICQ"},
		{"bad_check_digit", "P56IOI7-MZJNU2A-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2"},
		{"invalid_char_zero", "P56I0I7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2"},
		{"invalid_char_one", "P561OI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICQ2"},
		{"non_canonical_padding_bits", "P56IOI7-MZJNU2Y-IQGDREY-DM2MGTI-MGL3BXN-PQ6W5BM-TBBZ4TJ-XZWICRZ"},
		{"all_zeroes", "AAAAAAA-AAAAAAQ-AAAAAAA-AAAAAAQ-AAAAAAA-AAAAAAQ-AAAAAAA-AAAAAAQ"},
	}

	for _, tc := range invalidInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseDeviceID(tc.input); err == nil {
				t.Fatalf("ParseDeviceID(%q) succeeded, expected error", tc.input)
			}
		})
	}
}

func TestLuhn32OfficialVector(t *testing.T) {
	got, err := luhn32("AB725E4GHIQPL3ZFGT")
	if err != nil {
		t.Fatalf("luhn32 returned error: %v", err)
	}
	if got != 'G' {
		t.Fatalf("luhn32 got %q, want 'G'", got)
	}
}

func TestEnsureIdentityCreatesAndReusesKeyPair(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "identity")

	id1, created, err := EnsureIdentity(dir, DefaultNodeCommonName)
	if err != nil {
		t.Fatalf("EnsureIdentity create failed: %v", err)
	}
	if !created {
		t.Fatal("expected created=true on initial call")
	}
	if id1.IsZero() {
		t.Fatal("generated DeviceID must not be zero")
	}

	parsed, err := ParseDeviceID(id1.String())
	if err != nil {
		t.Fatalf("generated DeviceID failed ParseDeviceID: %v", err)
	}
	if parsed != id1 {
		t.Fatalf("round-trip mismatch: got %v, want %v", parsed, id1)
	}

	keyInfo, err := os.Stat(filepath.Join(dir, KeyFilename))
	if err != nil {
		t.Fatalf("stat key.pem: %v", err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key.pem mode got %#o, want 0600", perm)
	}

	certBytes, err := os.ReadFile(filepath.Join(dir, CertFilename))
	if err != nil {
		t.Fatalf("read cert.pem: %v", err)
	}
	block, _ := pem.Decode(certBytes)
	if block == nil {
		t.Fatal("cert.pem did not decode as PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert.pem: %v", err)
	}
	if cert.Subject.CommonName != DefaultNodeCommonName {
		t.Fatalf("cert CN got %q, want %q", cert.Subject.CommonName, DefaultNodeCommonName)
	}
	if err := cert.VerifyHostname(DefaultNodeCommonName); err != nil {
		t.Fatalf("cert VerifyHostname(%q) failed: %v", DefaultNodeCommonName, err)
	}

	idFromCert, err := LoadDeviceIDFromCert(filepath.Join(dir, CertFilename))
	if err != nil {
		t.Fatalf("LoadDeviceIDFromCert failed: %v", err)
	}
	if idFromCert != id1 {
		t.Fatalf("LoadDeviceIDFromCert got %s, want %s", idFromCert, id1)
	}

	// Second call must reuse existing identity without overwriting.
	id2, created2, err := EnsureIdentity(dir, DefaultNodeCommonName)
	if err != nil {
		t.Fatalf("EnsureIdentity reuse failed: %v", err)
	}
	if created2 {
		t.Fatal("expected created=false on existing identity")
	}
	if id2 != id1 {
		t.Fatalf("reused DeviceID got %s, want %s", id2, id1)
	}
}

func TestEnsureIdentityRejectsPartialDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, CertFilename), []byte("placeholder"), 0o644); err != nil {
		t.Fatalf("write stub cert: %v", err)
	}
	if _, _, err := EnsureIdentity(dir, DefaultNodeCommonName); err == nil {
		t.Fatal("expected error for partial identity directory with only cert.pem")
	}
}

func TestEnsureIdentityDetectsMismatchedKeyPair(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")

	if _, _, err := EnsureIdentity(dirA, DefaultNodeCommonName); err != nil {
		t.Fatalf("EnsureIdentity A: %v", err)
	}
	if _, _, err := EnsureIdentity(dirB, DefaultNodeCommonName); err != nil {
		t.Fatalf("EnsureIdentity B: %v", err)
	}

	// Swap key.pem from B into A to create a mismatched keypair.
	keyB, err := os.ReadFile(filepath.Join(dirB, KeyFilename))
	if err != nil {
		t.Fatalf("read keyB: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirA, KeyFilename), keyB, 0o600); err != nil {
		t.Fatalf("overwrite keyA: %v", err)
	}

	if _, _, err := EnsureIdentity(dirA, DefaultNodeCommonName); err == nil {
		t.Fatal("expected error for mismatched cert.pem and key.pem")
	}
}

func TestEnsureIdentityConcurrentCallersAgree(t *testing.T) {
	const (
		rounds  = 20
		callers = 6
	)

	for round := range rounds {
		dir := filepath.Join(t.TempDir(), "identity")
		start := make(chan struct{})
		type result struct {
			id      DeviceID
			created bool
			err     error
		}
		results := make([]result, callers)

		var wg sync.WaitGroup
		wg.Add(callers)
		for i := range callers {
			go func(idx int) {
				defer wg.Done()
				<-start
				id, created, err := EnsureIdentity(dir, DefaultNodeCommonName)
				results[idx] = result{id: id, created: created, err: err}
			}(i)
		}
		close(start)
		wg.Wait()

		onDiskID, err := LoadKeyPairDeviceID(dir)
		if err != nil {
			t.Fatalf("round %d: on-disk keypair invalid after concurrent creation: %v", round, err)
		}

		createdCount := 0
		for i, res := range results {
			if res.err != nil {
				t.Fatalf("round %d caller %d failed: %v", round, i, res.err)
			}
			if res.id != onDiskID {
				t.Fatalf("round %d caller %d returned ID %s, on-disk ID is %s", round, i, res.id, onDiskID)
			}
			if res.created {
				createdCount++
			}
		}
		if createdCount != 1 {
			t.Fatalf("round %d: expected exactly 1 caller with created=true, got %d", round, createdCount)
		}
	}
}

func TestEnsureIdentityReadOnlyExistingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("read-only directory permission test requires non-root Unix")
	}

	dir := filepath.Join(t.TempDir(), "ro-identity")
	wantID, created, err := EnsureIdentity(dir, DefaultNodeCommonName)
	if err != nil || !created {
		t.Fatalf("initial EnsureIdentity = (%s, %v, %v)", wantID, created, err)
	}
	_ = os.Remove(filepath.Join(dir, ".identity.lock"))

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	gotID, created2, err := EnsureIdentity(dir, DefaultNodeCommonName)
	if err != nil {
		t.Fatalf("EnsureIdentity on read-only existing directory failed: %v", err)
	}
	if created2 || gotID != wantID {
		t.Fatalf("EnsureIdentity on read-only dir = (%s, %v), want (%s, false)", gotID, created2, wantID)
	}
}
