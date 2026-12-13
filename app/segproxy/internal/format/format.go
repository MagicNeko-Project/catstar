package format

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// RSEGHeaderSize is the fixed 48-byte big-endian record header prefix in .seg files.
	RSEGHeaderSize = 48
	// RSEGFlagHasRepo indicates a length-prefixed repo name ([uint16 len][repo bytes]) follows the 48-byte header.
	RSEGFlagHasRepo uint16 = 0x0001
	maxRepoNameLen         = 129 // two 64-byte segments separated by '/'
	rsegMagic              = "RSEG"
	rsegVersion            = byte(0x01)

	// RMETHeaderSize is the fixed header size for encrypted metadata snapshots.
	RMETHeaderSize = 64
	rmetMagic      = "RMET\x00\x00\x00\x00"
	rmetVersion    = uint16(1)
	RMETChunkSize  = 64 * 1024
	RMETNonceSize  = 24
)

// ObjectType enumerates restic repository object categories.
type ObjectType string

const (
	TypeConfig    ObjectType = "config"
	TypeKeys      ObjectType = "keys"
	TypeSnapshots ObjectType = "snapshots"
	TypeIndex     ObjectType = "index"
	TypeData      ObjectType = "data"
	TypeLocks     ObjectType = "locks"
)

// SegmentObjectCode is the 1-byte wire identifier stored inside RSEG headers.
type SegmentObjectCode byte

const (
	CodeConfig    SegmentObjectCode = 1
	CodeKeys      SegmentObjectCode = 2
	CodeSnapshots SegmentObjectCode = 3
	CodeIndex     SegmentObjectCode = 4
	CodeData      SegmentObjectCode = 5
)

var (
	hex64Regexp       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	repoSegmentRegexp = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// ValidateRepoName validates a repository identifier: "" for the root repo,
// or 1-2 slash-separated segments (e.g. "laptop", "alice/laptop") excluding reserved restic object directories.
func ValidateRepoName(repo string) error {
	if repo == "" {
		return nil
	}
	if len(repo) > maxRepoNameLen {
		return fmt.Errorf("repo name %q exceeds %d bytes", repo, maxRepoNameLen)
	}
	parts := strings.Split(repo, "/")
	if len(parts) > 2 {
		return fmt.Errorf("repo name %q exceeds 2 path segments", repo)
	}
	for _, seg := range parts {
		if !repoSegmentRegexp.MatchString(seg) {
			return fmt.Errorf("invalid repo segment %q in %q", seg, repo)
		}
		switch ObjectType(seg) {
		case TypeConfig, TypeKeys, TypeSnapshots, TypeIndex, TypeData, TypeLocks:
			return fmt.Errorf("reserved repo segment %q in %q", seg, repo)
		}
	}
	return nil
}

// RSEGHeaderSizeForRepo returns the encoded RSEG header length in bytes for repo.
func RSEGHeaderSizeForRepo(repo string) int {
	if repo == "" {
		return RSEGHeaderSize
	}
	return RSEGHeaderSize + 2 + len(repo)
}

// ParseObjectType parses a segment-backed restic object type string.
func ParseObjectType(raw string) (ObjectType, error) {
	switch ObjectType(raw) {
	case TypeConfig, TypeKeys, TypeSnapshots, TypeIndex, TypeData:
		return ObjectType(raw), nil
	default:
		return "", fmt.Errorf("invalid object type %q", raw)
	}
}

// TypeToCode maps an ObjectType to its 1-byte RSEG wire code.
func TypeToCode(t ObjectType) (SegmentObjectCode, error) {
	switch t {
	case TypeConfig:
		return CodeConfig, nil
	case TypeKeys:
		return CodeKeys, nil
	case TypeSnapshots:
		return CodeSnapshots, nil
	case TypeIndex:
		return CodeIndex, nil
	case TypeData:
		return CodeData, nil
	default:
		return 0, fmt.Errorf("unsupported segment object type %q", t)
	}
}

// CodeToType maps a 1-byte RSEG wire code back to its ObjectType.
func CodeToType(code SegmentObjectCode) (ObjectType, error) {
	switch code {
	case CodeConfig:
		return TypeConfig, nil
	case CodeKeys:
		return TypeKeys, nil
	case CodeSnapshots:
		return TypeSnapshots, nil
	case CodeIndex:
		return TypeIndex, nil
	case CodeData:
		return TypeData, nil
	default:
		return "", fmt.Errorf("unknown segment object code %d", code)
	}
}

// IsValidHexName verifies a 64-character lowercase hexadecimal SHA-256 object name.
func IsValidHexName(name string) bool {
	return hex64Regexp.MatchString(name)
}

// ObjectNameFromDigest derives the canonical restic object name from its type and SHA-256 digest.
func ObjectNameFromDigest(t ObjectType, digest [32]byte) string {
	if t == TypeConfig {
		return string(TypeConfig)
	}
	return hex.EncodeToString(digest[:])
}

// IsPinnedMetadata reports whether objects of type t are pinned in local meta/.
func IsPinnedMetadata(t ObjectType) bool {
	switch t {
	case TypeConfig, TypeKeys, TypeSnapshots, TypeIndex:
		return true
	default:
		return false
	}
}

// RSEGHeader represents the big-endian record header in a segment file (48 bytes plus optional repo tag).
type RSEGHeader struct {
	Type       ObjectType
	Flags      uint16
	Repo       string
	SHA256     [32]byte
	PayloadLen uint64
}

// HeaderSize returns the exact encoded byte length of h on the wire.
func (h RSEGHeader) HeaderSize() int {
	return RSEGHeaderSizeForRepo(h.Repo)
}

// Encode serializes a root-repo RSEG header into a fixed 48-byte array.
func (h RSEGHeader) Encode() ([RSEGHeaderSize]byte, error) {
	var buf [RSEGHeaderSize]byte
	if h.Repo != "" {
		return buf, errors.New("Encode only supports empty repo; use EncodeBytes")
	}
	raw, err := h.EncodeBytes()
	if err != nil {
		return buf, err
	}
	copy(buf[:], raw)
	return buf, nil
}

// EncodeBytes serializes h into a 48-byte big-endian header plus optional [uint16 len][repo] suffix.
func (h RSEGHeader) EncodeBytes() ([]byte, error) {
	if h.Flags&^RSEGFlagHasRepo != 0 {
		return nil, fmt.Errorf("unsupported RSEG flags 0x%04x", h.Flags)
	}
	if h.Repo == "" && h.Flags&RSEGFlagHasRepo != 0 {
		return nil, errors.New("RSEGFlagHasRepo requires non-empty repo")
	}
	if err := ValidateRepoName(h.Repo); err != nil {
		return nil, err
	}
	code, err := TypeToCode(h.Type)
	if err != nil {
		return nil, err
	}
	flags := h.Flags
	if h.Repo != "" {
		flags |= RSEGFlagHasRepo
	}
	buf := make([]byte, h.HeaderSize())
	copy(buf[0:4], rsegMagic)
	buf[4] = rsegVersion
	buf[5] = byte(code)
	binary.BigEndian.PutUint16(buf[6:8], flags)
	copy(buf[8:40], h.SHA256[:])
	binary.BigEndian.PutUint64(buf[40:48], h.PayloadLen)
	if h.Repo != "" {
		binary.BigEndian.PutUint16(buf[48:50], uint16(len(h.Repo)))
		copy(buf[50:], h.Repo)
	}
	return buf, nil
}

// DecodeRSEGHeader parses and validates a 48-byte RSEG header without variable-length extensions.
func DecodeRSEGHeader(raw []byte) (RSEGHeader, error) {
	hdr, err := decodeRSEGFixedHeader(raw)
	if err != nil {
		return RSEGHeader{}, err
	}
	if hdr.Flags != 0 {
		return RSEGHeader{}, fmt.Errorf("unsupported RSEG flags 0x%04x", hdr.Flags)
	}
	return hdr, nil
}

func decodeRSEGFixedHeader(raw []byte) (RSEGHeader, error) {
	if len(raw) != RSEGHeaderSize {
		return RSEGHeader{}, fmt.Errorf("invalid RSEG header length %d", len(raw))
	}
	if string(raw[0:4]) != rsegMagic {
		return RSEGHeader{}, fmt.Errorf("invalid RSEG magic %q", raw[0:4])
	}
	if raw[4] != rsegVersion {
		return RSEGHeader{}, fmt.Errorf("unsupported RSEG version %d", raw[4])
	}
	flags := binary.BigEndian.Uint16(raw[6:8])
	if flags&^RSEGFlagHasRepo != 0 {
		return RSEGHeader{}, fmt.Errorf("unsupported RSEG flags 0x%04x", flags)
	}
	objType, err := CodeToType(SegmentObjectCode(raw[5]))
	if err != nil {
		return RSEGHeader{}, err
	}
	var digest [32]byte
	copy(digest[:], raw[8:40])
	return RSEGHeader{
		Type:       objType,
		Flags:      flags,
		SHA256:     digest,
		PayloadLen: binary.BigEndian.Uint64(raw[40:48]),
	}, nil
}

// ReadRSEGHeader reads and decodes the next RSEG header (and optional repo tag) from r.
// Returns io.EOF only when 0 bytes were read before EOF.
func ReadRSEGHeader(r io.Reader) (RSEGHeader, error) {
	var buf [RSEGHeaderSize]byte
	_, err := io.ReadFull(r, buf[:])
	if err != nil {
		return RSEGHeader{}, err
	}
	hdr, err := decodeRSEGFixedHeader(buf[:])
	if err != nil {
		return RSEGHeader{}, err
	}
	if hdr.Flags&RSEGFlagHasRepo == 0 {
		return hdr, nil
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		if err == io.EOF {
			return RSEGHeader{}, io.ErrUnexpectedEOF
		}
		return RSEGHeader{}, err
	}
	repoLen := int(binary.BigEndian.Uint16(lenBuf[:]))
	if repoLen == 0 || repoLen > maxRepoNameLen {
		return RSEGHeader{}, fmt.Errorf("invalid RSEG repo length %d", repoLen)
	}
	repoBytes := make([]byte, repoLen)
	if _, err := io.ReadFull(r, repoBytes); err != nil {
		if err == io.EOF {
			return RSEGHeader{}, io.ErrUnexpectedEOF
		}
		return RSEGHeader{}, err
	}
	repo := string(repoBytes)
	if err := ValidateRepoName(repo); err != nil {
		return RSEGHeader{}, fmt.Errorf("invalid RSEG repo: %w", err)
	}
	hdr.Repo = repo
	return hdr, nil
}

// RMETHeader is the 64-byte authenticated header for metadata snapshots.
// When Encrypted is true, a 24-byte base nonce immediately follows this header.
type RMETHeader struct {
	Version   uint16
	Encrypted bool
	MetaSeq   uint64
	WriterID  string
	ChunkSize uint32
}

// Encode serializes the 64-byte RMET header.
// Layout: [0:8] magic, [8:10] version, [10] encrypted, [11] reserved,
// [12:16] chunk_size, [16:24] meta_seq, [24:50] writer_id (26 ASCII ULID bytes),
// [50:64] zero reserved.
func (h RMETHeader) Encode() ([RMETHeaderSize]byte, error) {
	var buf [RMETHeaderSize]byte
	if h.Version != 0 && h.Version != rmetVersion {
		return buf, fmt.Errorf("unsupported RMET version %d", h.Version)
	}
	if len(h.WriterID) > 26 {
		return buf, fmt.Errorf("writer ID %q exceeds 26 bytes", h.WriterID)
	}
	chunkSize := h.ChunkSize
	if chunkSize == 0 {
		chunkSize = RMETChunkSize
	}
	if chunkSize > 16*1024*1024 {
		return buf, fmt.Errorf("RMET chunk size %d exceeds 16 MiB", chunkSize)
	}
	copy(buf[0:8], rmetMagic)
	binary.BigEndian.PutUint16(buf[8:10], rmetVersion)
	if h.Encrypted {
		buf[10] = 1
	}
	binary.BigEndian.PutUint32(buf[12:16], chunkSize)
	binary.BigEndian.PutUint64(buf[16:24], h.MetaSeq)
	copy(buf[24:50], h.WriterID)
	return buf, nil
}

// DecodeRMETHeader parses a 64-byte RMET header.
func DecodeRMETHeader(raw []byte) (RMETHeader, error) {
	if len(raw) != RMETHeaderSize {
		return RMETHeader{}, fmt.Errorf("invalid RMET header length %d", len(raw))
	}
	if string(raw[0:8]) != rmetMagic {
		return RMETHeader{}, fmt.Errorf("invalid RMET magic")
	}
	ver := binary.BigEndian.Uint16(raw[8:10])
	if ver != rmetVersion {
		return RMETHeader{}, fmt.Errorf("unsupported RMET version %d", ver)
	}
	if raw[10] > 1 || raw[11] != 0 {
		return RMETHeader{}, errors.New("invalid RMET flags")
	}
	chunkSize := binary.BigEndian.Uint32(raw[12:16])
	if chunkSize == 0 || chunkSize > 16*1024*1024 {
		return RMETHeader{}, fmt.Errorf("invalid RMET chunk size %d", chunkSize)
	}
	writerID := strings.TrimRight(string(raw[24:50]), "\x00")
	return RMETHeader{
		Version:   ver,
		Encrypted: raw[10] == 1,
		MetaSeq:   binary.BigEndian.Uint64(raw[16:24]),
		WriterID:  writerID,
		ChunkSize: chunkSize,
	}, nil
}

const (
	crockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	maxULIDMillis     = uint64((1 << 48) - 1)
)

var (
	defaultULIDGen ULIDGenerator
	crockfordDec   [256]int8
)

func init() {
	for i := range crockfordDec {
		crockfordDec[i] = -1
	}
	for i := 0; i < len(crockfordAlphabet); i++ {
		c := crockfordAlphabet[i]
		crockfordDec[c] = int8(i)
		if c >= 'A' && c <= 'Z' {
			crockfordDec[c-'A'+'a'] = int8(i)
		}
	}
}

// ULIDGenerator produces strictly monotonic Crockford Base32 ULIDs.
type ULIDGenerator struct {
	mu       sync.Mutex
	seeded   bool
	lastMS   uint64
	lastRand [10]byte
}

// NewULID generates a 26-character monotonic Crockford Base32 ULID using UTC time.
func NewULID() string {
	return defaultULIDGen.Next(time.Now().UTC())
}

// Next generates a monotonic ULID scoped to this generator instance.
func (g *ULIDGenerator) Next(t time.Time) string {
	unixMS := t.UnixMilli()
	var ms uint64
	if unixMS > 0 {
		ms = uint64(unixMS)
	}
	if ms > maxULIDMillis {
		ms = maxULIDMillis
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.seeded && ms <= g.lastMS {
		ms = g.lastMS
		carry := true
		for i := 9; i >= 0 && carry; i-- {
			g.lastRand[i]++
			carry = g.lastRand[i] == 0
		}
		if carry {
			if ms < maxULIDMillis {
				ms++
			}
			g.lastMS = ms
			if _, err := io.ReadFull(rand.Reader, g.lastRand[:]); err != nil {
				panic(fmt.Sprintf("ulid rand failure: %v", err))
			}
		}
	} else {
		g.seeded = true
		g.lastMS = ms
		if _, err := io.ReadFull(rand.Reader, g.lastRand[:]); err != nil {
			panic(fmt.Sprintf("ulid rand failure: %v", err))
		}
	}

	var raw [16]byte
	raw[0] = byte(ms >> 40)
	raw[1] = byte(ms >> 32)
	raw[2] = byte(ms >> 24)
	raw[3] = byte(ms >> 16)
	raw[4] = byte(ms >> 8)
	raw[5] = byte(ms)
	copy(raw[6:16], g.lastRand[:])

	return encodeULID(raw)
}

func encodeULID(raw [16]byte) string {
	var out [26]byte
	out[0] = crockfordAlphabet[(raw[0]&224)>>5]
	out[1] = crockfordAlphabet[raw[0]&31]
	out[2] = crockfordAlphabet[(raw[1]&248)>>3]
	out[3] = crockfordAlphabet[((raw[1]&7)<<2)|((raw[2]&192)>>6)]
	out[4] = crockfordAlphabet[(raw[2]&62)>>1]
	out[5] = crockfordAlphabet[((raw[2]&1)<<4)|((raw[3]&240)>>4)]
	out[6] = crockfordAlphabet[((raw[3]&15)<<1)|((raw[4]&128)>>7)]
	out[7] = crockfordAlphabet[(raw[4]&124)>>2]
	out[8] = crockfordAlphabet[((raw[4]&3)<<3)|((raw[5]&224)>>5)]
	out[9] = crockfordAlphabet[raw[5]&31]

	out[10] = crockfordAlphabet[(raw[6]&248)>>3]
	out[11] = crockfordAlphabet[((raw[6]&7)<<2)|((raw[7]&192)>>6)]
	out[12] = crockfordAlphabet[(raw[7]&62)>>1]
	out[13] = crockfordAlphabet[((raw[7]&1)<<4)|((raw[8]&240)>>4)]
	out[14] = crockfordAlphabet[((raw[8]&15)<<1)|((raw[9]&128)>>7)]
	out[15] = crockfordAlphabet[(raw[9]&124)>>2]
	out[16] = crockfordAlphabet[((raw[9]&3)<<3)|((raw[10]&224)>>5)]
	out[17] = crockfordAlphabet[raw[10]&31]
	out[18] = crockfordAlphabet[(raw[11]&248)>>3]
	out[19] = crockfordAlphabet[((raw[11]&7)<<2)|((raw[12]&192)>>6)]
	out[20] = crockfordAlphabet[(raw[12]&62)>>1]
	out[21] = crockfordAlphabet[((raw[12]&1)<<4)|((raw[13]&240)>>4)]
	out[22] = crockfordAlphabet[((raw[13]&15)<<1)|((raw[14]&128)>>7)]
	out[23] = crockfordAlphabet[(raw[14]&124)>>2]
	out[24] = crockfordAlphabet[((raw[14]&3)<<3)|((raw[15]&224)>>5)]
	out[25] = crockfordAlphabet[raw[15]&31]
	return string(out[:])
}

// Seed advances the generator's monotonic floor to at least id if id exceeds its current state.
func (g *ULIDGenerator) Seed(id string) error {
	ms, randBytes, err := decodeULID(id)
	if err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.seeded || ms > g.lastMS || (ms == g.lastMS && bytes.Compare(randBytes[:], g.lastRand[:]) > 0) {
		g.seeded = true
		g.lastMS = ms
		g.lastRand = randBytes
	}
	return nil
}

// ParseULIDTime validates a 26-character ULID and extracts its UTC timestamp.
func ParseULIDTime(id string) (time.Time, error) {
	ms, _, err := decodeULID(id)
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(int64(ms)).UTC(), nil
}

func decodeULID(id string) (uint64, [10]byte, error) {
	var randBytes [10]byte
	if len(id) != 26 {
		return 0, randBytes, fmt.Errorf("invalid ULID length %d", len(id))
	}
	for i := 0; i < 26; i++ {
		if crockfordDec[id[i]] < 0 {
			return 0, randBytes, fmt.Errorf("invalid ULID character %q", id[i])
		}
	}
	if crockfordDec[id[0]] > 7 {
		return 0, randBytes, errors.New("ULID timestamp overflow")
	}
	var ms uint64
	for i := 0; i < 10; i++ {
		ms = (ms << 5) | uint64(crockfordDec[id[i]])
	}
	for group := 0; group < 2; group++ {
		var v uint64
		base := 10 + group*8
		for i := 0; i < 8; i++ {
			v = (v << 5) | uint64(crockfordDec[id[base+i]])
		}
		off := group * 5
		randBytes[off] = byte(v >> 32)
		randBytes[off+1] = byte(v >> 24)
		randBytes[off+2] = byte(v >> 16)
		randBytes[off+3] = byte(v >> 8)
		randBytes[off+4] = byte(v)
	}
	return ms, randBytes, nil
}
