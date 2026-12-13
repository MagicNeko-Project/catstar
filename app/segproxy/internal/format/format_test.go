package format

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"testing"
	"time"
)

func TestRSEGHeaderRoundTrip(t *testing.T) {
	payload := []byte("hello restic segment record")
	sum := sha256.Sum256(payload)

	hdr := RSEGHeader{
		Type:       TypeData,
		Flags:      0,
		SHA256:     sum,
		PayloadLen: uint64(len(payload)),
	}
	encoded, err := hdr.EncodeBytes()
	if err != nil {
		t.Fatalf("EncodeBytes failed: %v", err)
	}
	if len(encoded) != RSEGHeaderSize {
		t.Fatalf("encoded length = %d, want %d", len(encoded), RSEGHeaderSize)
	}

	decoded, err := ReadRSEGHeader(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("ReadRSEGHeader failed: %v", err)
	}
	if decoded != hdr {
		t.Fatalf("decoded = %+v, want %+v", decoded, hdr)
	}

	name := ObjectNameFromDigest(decoded.Type, decoded.SHA256)
	if name != hex.EncodeToString(sum[:]) {
		t.Fatalf("ObjectNameFromDigest(data) = %q, want %q", name, hex.EncodeToString(sum[:]))
	}
	if cfgName := ObjectNameFromDigest(TypeConfig, sum); cfgName != "config" {
		t.Fatalf("ObjectNameFromDigest(config) = %q, want config", cfgName)
	}
}

func TestRSEGHeaderRejectsCorruption(t *testing.T) {
	hdr := RSEGHeader{Type: TypeSnapshots, PayloadLen: 10}
	raw, err := hdr.EncodeBytes()
	if err != nil {
		t.Fatalf("EncodeBytes failed: %v", err)
	}

	if _, err := (RSEGHeader{Type: TypeData, Flags: 1}).EncodeBytes(); err == nil {
		t.Fatal("expected EncodeBytes error for non-zero flags with empty repo")
	}

	cases := []struct {
		name   string
		mutate func(b []byte)
	}{
		{"bad magic", func(b []byte) { b[0] = 'X' }},
		{"bad version", func(b []byte) { b[4] = 2 }},
		{"bad type", func(b []byte) { b[5] = 99 }},
		{"unknown flags", func(b []byte) { b[7] = 2 }},
		{"truncated repo tag", func(b []byte) { b[7] = 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := append([]byte(nil), raw...)
			tc.mutate(cp)
			if _, err := ReadRSEGHeader(bytes.NewReader(cp)); err == nil {
				t.Fatalf("expected ReadRSEGHeader error for %s", tc.name)
			}
		})
	}

	if _, err := ReadRSEGHeader(bytes.NewReader(nil)); err != io.EOF {
		t.Fatalf("empty reader got %v, want io.EOF", err)
	}
	if _, err := ReadRSEGHeader(bytes.NewReader(raw[:10])); err != io.ErrUnexpectedEOF {
		t.Fatalf("short reader got %v, want io.ErrUnexpectedEOF", err)
	}
}

func TestRSEGHeaderWithRepoRoundTripAndValidation(t *testing.T) {
	sum := sha256.Sum256([]byte("repo-payload"))
	hdr := RSEGHeader{
		Type:       TypeConfig,
		Repo:       "alice/laptop-01",
		SHA256:     sum,
		PayloadLen: 12,
	}
	raw, err := hdr.EncodeBytes()
	if err != nil {
		t.Fatalf("EncodeBytes failed: %v", err)
	}
	if len(raw) != RSEGHeaderSize+2+len(hdr.Repo) || hdr.HeaderSize() != len(raw) {
		t.Fatalf("encoded len=%d HeaderSize=%d want=%d", len(raw), hdr.HeaderSize(), RSEGHeaderSize+2+len(hdr.Repo))
	}

	got, err := ReadRSEGHeader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadRSEGHeader failed: %v", err)
	}
	if got.Repo != hdr.Repo || got.Flags != RSEGFlagHasRepo || got.Type != hdr.Type || got.SHA256 != hdr.SHA256 || got.PayloadLen != hdr.PayloadLen {
		t.Fatalf("decoded = %+v, want repo=%q flags=0x%x", got, hdr.Repo, RSEGFlagHasRepo)
	}

	// Truncated repo length or truncated repo body must return io.ErrUnexpectedEOF.
	for _, cut := range []int{RSEGHeaderSize, RSEGHeaderSize + 1, RSEGHeaderSize + 2, len(raw) - 2} {
		if _, err := ReadRSEGHeader(bytes.NewReader(raw[:cut])); err != io.ErrUnexpectedEOF {
			t.Fatalf("truncated at %d got %v, want io.ErrUnexpectedEOF", cut, err)
		}
	}

	// Corrupt wire frames with RSEGFlagHasRepo set.
	badZeroLen := append(append([]byte(nil), raw[:RSEGHeaderSize]...), 0x00, 0x00)
	if _, err := ReadRSEGHeader(bytes.NewReader(badZeroLen)); err == nil {
		t.Fatal("expected error for repoLen=0")
	}
	badTooLong := append(append([]byte(nil), raw[:RSEGHeaderSize]...), 0x00, 130)
	if _, err := ReadRSEGHeader(bytes.NewReader(badTooLong)); err == nil {
		t.Fatal("expected error for repoLen=130")
	}
	badWireRepo := append(append([]byte(nil), raw[:RSEGHeaderSize]...), 0x00, 0x04, 'd', 'a', 't', 'a')
	if _, err := ReadRSEGHeader(bytes.NewReader(badWireRepo)); err == nil {
		t.Fatal("expected error for reserved repo name on wire")
	}
	badUnknownFlag := append([]byte(nil), raw...)
	badUnknownFlag[7] = 0x03
	if _, err := ReadRSEGHeader(bytes.NewReader(badUnknownFlag)); err == nil {
		t.Fatal("expected error for unknown flag bits on wire")
	}

	// EncodeBytes edge cases.
	if b, err := (RSEGHeader{Type: TypeData, SHA256: sum, PayloadLen: 1}).EncodeBytes(); err != nil || len(b) != RSEGHeaderSize {
		t.Fatalf("EncodeBytes(empty repo) = len %d err=%v, want %d", len(b), err, RSEGHeaderSize)
	}
	if _, err := (RSEGHeader{Type: TypeData, Flags: 0x0002}).EncodeBytes(); err == nil {
		t.Fatal("expected EncodeBytes error for unknown flag")
	}
	if _, err := (RSEGHeader{Type: TypeData, Repo: "../bad"}).EncodeBytes(); err == nil {
		t.Fatal("expected EncodeBytes error for invalid repo")
	}

	// Valid and invalid repo names.
	maxSeg := strings.Repeat("a", 64)
	for _, valid := range []string{"", "laptop", "alice/laptop", "user_1/host.2-bak", maxSeg, maxSeg + "/" + maxSeg} {
		if err := ValidateRepoName(valid); err != nil {
			t.Fatalf("ValidateRepoName(%q) failed: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"/leading", "trailing/", "a/b/c", "a//b", "../escape", "alice/..", ".hidden", "-dash",
		"data", "config", "index", "locks", "alice/snapshots", "keys/sub", "bad space",
		strings.Repeat("a", 65), maxSeg + "/" + strings.Repeat("b", 65),
	} {
		if err := ValidateRepoName(invalid); err == nil {
			t.Fatalf("ValidateRepoName(%q) succeeded, want error", invalid)
		}
	}
}

func TestRMETHeaderRoundTrip(t *testing.T) {
	writerID := NewULID()
	hdr := RMETHeader{
		Version:   rmetVersion,
		Encrypted: true,
		MetaSeq:   42,
		WriterID:  writerID,
		ChunkSize: RMETChunkSize,
	}
	raw, err := hdr.Encode()
	if err != nil {
		t.Fatalf("Encode failed: %v", err)
	}
	got, err := DecodeRMETHeader(raw[:])
	if err != nil {
		t.Fatalf("DecodeRMETHeader failed: %v", err)
	}
	if got != hdr {
		t.Fatalf("got = %+v, want %+v", got, hdr)
	}
	if _, err := (RMETHeader{Version: 99, WriterID: writerID}).Encode(); err == nil {
		t.Fatal("expected Encode error for invalid RMET version")
	}
	if _, err := (RMETHeader{ChunkSize: 32 * 1024 * 1024, WriterID: writerID}).Encode(); err == nil {
		t.Fatal("expected Encode error for oversized RMET chunk size")
	}
}

func TestULIDMonotonicAndTimestamp(t *testing.T) {
	var gen ULIDGenerator
	fixed := time.Date(2026, 6, 15, 12, 30, 0, 123000000, time.UTC)
	prev := ""
	for i := 0; i < 64; i++ {
		id := gen.Next(fixed)
		if len(id) != 26 {
			t.Fatalf("ULID length = %d, want 26", len(id))
		}
		if prev != "" && strings.Compare(id, prev) <= 0 {
			t.Fatalf("ULID not strictly monotonic: %s <= %s", id, prev)
		}
		parsed, err := ParseULIDTime(id)
		if err != nil {
			t.Fatalf("ParseULIDTime(%q) failed: %v", id, err)
		}
		if !parsed.Equal(fixed.Truncate(time.Millisecond)) {
			t.Fatalf("parsed time = %v, want %v", parsed, fixed.Truncate(time.Millisecond))
		}
		prev = id
	}

	// Ensure scoped generator did not mutate NewULID() clock.
	epochGen := ULIDGenerator{}
	zeroID := epochGen.Next(time.UnixMilli(0).UTC())
	if ts, err := ParseULIDTime(zeroID); err != nil || !ts.Equal(time.UnixMilli(0).UTC()) {
		t.Fatalf("epoch ULID failed: ts=%v err=%v", ts, err)
	}

	if _, err := ParseULIDTime("not-a-ulid"); err == nil {
		t.Fatalf("expected error for invalid ULID")
	}
}

func TestULIDSeedEnforcesMonotonicityAcrossClockStepBack(t *testing.T) {
	var futureGen ULIDGenerator
	future := time.Date(2030, 1, 1, 0, 0, 0, 500000000, time.UTC)
	futureID := futureGen.Next(future)

	var bootedGen ULIDGenerator
	if err := bootedGen.Seed(futureID); err != nil {
		t.Fatalf("Seed(%q) failed: %v", futureID, err)
	}
	past := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	next1 := bootedGen.Next(past)
	next2 := bootedGen.Next(past)
	if strings.Compare(next1, futureID) <= 0 || strings.Compare(next2, next1) <= 0 {
		t.Fatalf("seeded ULID not strictly monotonic across backward clock step: future=%s next1=%s next2=%s", futureID, next1, next2)
	}

	// Seeding with an older ULID must not regress the floor.
	var pastGen ULIDGenerator
	olderID := pastGen.Next(past)
	if err := bootedGen.Seed(olderID); err != nil {
		t.Fatalf("Seed older failed: %v", err)
	}
	next3 := bootedGen.Next(past)
	if strings.Compare(next3, next2) <= 0 {
		t.Fatalf("older seed regressed ULID floor: next2=%s next3=%s", next2, next3)
	}

	if err := bootedGen.Seed("bad"); err == nil {
		t.Fatal("expected error seeding invalid ULID")
	}
}
