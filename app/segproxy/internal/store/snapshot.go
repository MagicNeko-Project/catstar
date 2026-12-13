package store

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

// ExportSnapshot atomically snapshots meta.db via VACUUM INTO, compresses with zstd,
// and optionally wraps with chunked XChaCha20-Poly1305 into destMetaPath.
func (s *Store) ExportSnapshot(ctx context.Context, destMetaPath, remoteFilename string, seq uint64, key []byte) error {
	if len(key) != 0 && len(key) != MetaKeySize {
		return fmt.Errorf("invalid meta key length %d, want 0 or %d", len(key), MetaKeySize)
	}
	writerID, err := s.WriterID(ctx)
	if err != nil {
		return fmt.Errorf("read writer_id: %w", err)
	}

	uid := format.NewULID()
	tmpDBPath := filepath.Join(s.TmpDir(), "snap-"+uid+".db")
	tmpZstPath := filepath.Join(s.TmpDir(), "snap-"+uid+".zst")
	tmpOutPath := destMetaPath + ".tmp-" + uid
	defer func() {
		_ = os.Remove(tmpDBPath)
		_ = os.Remove(tmpZstPath)
		_ = os.Remove(tmpOutPath)
	}()

	escaped := strings.ReplaceAll(tmpDBPath, "'", "''")
	if _, err := s.writer.ExecContext(ctx, fmt.Sprintf(`VACUUM INTO '%s'`, escaped)); err != nil {
		return fmt.Errorf("vacuum snapshot: %w", err)
	}

	if err := compressFileZstd(tmpDBPath, tmpZstPath); err != nil {
		return err
	}

	hdr := format.RMETHeader{
		Version:   1,
		Encrypted: len(key) == MetaKeySize,
		MetaSeq:   seq,
		WriterID:  writerID,
		ChunkSize: format.RMETChunkSize,
	}
	hdrBytes, err := hdr.Encode()
	if err != nil {
		return err
	}

	outFile, err := os.OpenFile(tmpOutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	cleanupOut := func() { _ = outFile.Close() }

	if _, err := outFile.Write(hdrBytes[:]); err != nil {
		cleanupOut()
		return err
	}

	zstFile, err := os.Open(tmpZstPath)
	if err != nil {
		cleanupOut()
		return err
	}
	defer func() { _ = zstFile.Close() }()

	if hdr.Encrypted {
		if err := encryptSnapshotStream(outFile, zstFile, hdrBytes, remoteFilename, key, int(hdr.ChunkSize)); err != nil {
			cleanupOut()
			return err
		}
	} else {
		if _, err := io.Copy(outFile, zstFile); err != nil {
			cleanupOut()
			return err
		}
	}

	if err := outFile.Sync(); err != nil {
		cleanupOut()
		return err
	}
	if err := outFile.Close(); err != nil {
		return err
	}
	return os.Rename(tmpOutPath, destMetaPath)
}

func compressFileZstd(srcPath, dstPath string) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	zw, err := zstd.NewWriter(dst, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		_ = dst.Close()
		return err
	}
	if _, err := io.Copy(zw, src); err != nil {
		_ = zw.Close()
		_ = dst.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

func encryptSnapshotStream(dst io.Writer, src io.Reader, hdrBytes [format.RMETHeaderSize]byte, remoteFilename string, key []byte, chunkSize int) error {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return err
	}
	var baseNonce [format.RMETNonceSize]byte
	if _, err := io.ReadFull(rand.Reader, baseNonce[:]); err != nil {
		return err
	}
	if _, err := dst.Write(baseNonce[:]); err != nil {
		return err
	}

	buf := make([]byte, chunkSize+1)
	br := bufio.NewReaderSize(src, chunkSize+1)
	var chunkIdx uint64
	var lenPrefix [4]byte

	// 1-byte lookahead guarantees the final chunk carries isFinal=1 even on exact chunkSize multiples.
	n, err := io.ReadFull(br, buf[:chunkSize+1])
	if err != nil && err != io.EOF && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}

	for {
		isFinal := false
		chunkLen := n
		var nextByte byte
		hasNext := false

		if n > chunkSize {
			chunkLen = chunkSize
			nextByte = buf[chunkSize]
			hasNext = true
		} else {
			isFinal = true
		}

		nonce := deriveChunkNonce(baseNonce, chunkIdx)
		aad := buildChunkAAD(remoteFilename, hdrBytes, chunkIdx, isFinal)
		sealed := aead.Seal(nil, nonce[:], buf[:chunkLen], aad)

		binary.BigEndian.PutUint32(lenPrefix[:], uint32(len(sealed)))
		if _, werr := dst.Write(lenPrefix[:]); werr != nil {
			return werr
		}
		if _, werr := dst.Write(sealed); werr != nil {
			return werr
		}

		if isFinal {
			break
		}
		chunkIdx++
		buf[0] = nextByte
		m := 0
		var rerr error
		if hasNext {
			m, rerr = io.ReadFull(br, buf[1:chunkSize+1])
			if rerr != nil && rerr != io.EOF && !errors.Is(rerr, io.ErrUnexpectedEOF) {
				return rerr
			}
			n = 1 + m
		} else {
			n = 0
		}
	}
	return nil
}

// InspectSnapshotHeader reads and decodes the 64-byte RMET header from r.
func InspectSnapshotHeader(r io.Reader) (format.RMETHeader, error) {
	var raw [format.RMETHeaderSize]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return format.RMETHeader{}, err
	}
	return format.DecodeRMETHeader(raw[:])
}

// ImportSnapshot decrypts (if encrypted), decompresses, and integrity-checks a snapshot file into destDBPath.
func ImportSnapshot(ctx context.Context, srcMetaPath, remoteFilename, destDBPath string, key []byte) (format.RMETHeader, error) {
	if len(key) != 0 && len(key) != MetaKeySize {
		return format.RMETHeader{}, fmt.Errorf("invalid meta key length %d", len(key))
	}
	src, err := os.Open(srcMetaPath)
	if err != nil {
		return format.RMETHeader{}, err
	}
	defer func() { _ = src.Close() }()

	var hdrBytes [format.RMETHeaderSize]byte
	if _, err := io.ReadFull(src, hdrBytes[:]); err != nil {
		return format.RMETHeader{}, fmt.Errorf("read RMET header: %w", err)
	}
	hdr, err := format.DecodeRMETHeader(hdrBytes[:])
	if err != nil {
		return format.RMETHeader{}, err
	}
	if hdr.Encrypted && len(key) != MetaKeySize {
		return hdr, ErrKeyRequired
	}
	if !hdr.Encrypted && len(key) == MetaKeySize {
		return hdr, errors.New("refusing unencrypted snapshot when meta key is configured")
	}

	tmpZstPath := destDBPath + ".zst-" + format.NewULID()
	tmpDBPath := destDBPath + ".tmp-" + format.NewULID()
	defer func() {
		_ = os.Remove(tmpZstPath)
		_ = os.Remove(tmpDBPath)
	}()

	zstOut, err := os.OpenFile(tmpZstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return hdr, err
	}

	if hdr.Encrypted {
		err = decryptSnapshotStream(zstOut, src, hdrBytes, remoteFilename, key, int(hdr.ChunkSize))
	} else {
		var copied int64
		copied, err = io.Copy(zstOut, io.LimitReader(src, maxSnapshotBytes+1))
		if err == nil && copied > maxSnapshotBytes {
			err = errors.New("unencrypted snapshot exceeds maximum size limit")
		}
	}
	closeErr := zstOut.Close()
	if err != nil {
		return hdr, err
	}
	if closeErr != nil {
		return hdr, closeErr
	}

	if err := decompressZstdBounded(tmpZstPath, tmpDBPath); err != nil {
		return hdr, err
	}
	if err := verifySQLiteIntegrity(ctx, tmpDBPath); err != nil {
		return hdr, err
	}
	f, err := os.Open(tmpDBPath)
	if err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	_ = os.Remove(destDBPath + "-wal")
	_ = os.Remove(destDBPath + "-shm")
	if err := os.Rename(tmpDBPath, destDBPath); err != nil {
		return hdr, err
	}
	return hdr, nil
}

func decryptSnapshotStream(dst io.Writer, src io.Reader, hdrBytes [format.RMETHeaderSize]byte, remoteFilename string, key []byte, chunkSize int) error {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return err
	}
	var baseNonce [format.RMETNonceSize]byte
	if _, err := io.ReadFull(src, baseNonce[:]); err != nil {
		return fmt.Errorf("read base nonce: %w", err)
	}

	var lenPrefix [4]byte
	var chunkIdx uint64
	maxCipherChunk := chunkSize + aead.Overhead()
	cipherBuf := make([]byte, maxCipherChunk)
	var totalWritten int64

	for {
		_, err := io.ReadFull(src, lenPrefix[:])
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("truncated encrypted snapshot: missing final chunk")
			}
			return fmt.Errorf("read chunk length: %w", err)
		}
		cipherLen := int(binary.BigEndian.Uint32(lenPrefix[:]))
		if cipherLen < aead.Overhead() || cipherLen > maxCipherChunk {
			return fmt.Errorf("invalid encrypted chunk length %d", cipherLen)
		}
		if _, err := io.ReadFull(src, cipherBuf[:cipherLen]); err != nil {
			return fmt.Errorf("read chunk %d payload: %w", chunkIdx, err)
		}

		// Try isFinal=0 first; if authentication fails, try isFinal=1 (must be last chunk).
		nonce := deriveChunkNonce(baseNonce, chunkIdx)
		aadNonFinal := buildChunkAAD(remoteFilename, hdrBytes, chunkIdx, false)
		plain, err := aead.Open(nil, nonce[:], cipherBuf[:cipherLen], aadNonFinal)
		isFinal := false
		if err != nil {
			aadFinal := buildChunkAAD(remoteFilename, hdrBytes, chunkIdx, true)
			plain, err = aead.Open(nil, nonce[:], cipherBuf[:cipherLen], aadFinal)
			if err != nil {
				return fmt.Errorf("decrypt chunk %d failed: %w", chunkIdx, err)
			}
			isFinal = true
		}

		totalWritten += int64(len(plain))
		if totalWritten > maxSnapshotBytes {
			return errors.New("encrypted snapshot exceeds maximum size limit")
		}
		if _, err := dst.Write(plain); err != nil {
			return err
		}

		if isFinal {
			var extra [1]byte
			n, err := src.Read(extra[:])
			if n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
				return errors.New("unexpected trailing bytes after final encrypted chunk")
			}
			return nil
		}
		chunkIdx++
	}
}

func decompressZstdBounded(srcZstPath, dstPath string) error {
	src, err := os.Open(srcZstPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	zr, err := zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(32<<20))
	if err != nil {
		return err
	}
	defer zr.Close()

	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(zr, maxSnapshotBytes+1))
	cerr := dst.Close()
	if err != nil {
		return fmt.Errorf("decompress zstd snapshot: %w", err)
	}
	if cerr != nil {
		return cerr
	}
	if n > maxSnapshotBytes {
		return errors.New("decompressed snapshot exceeds maximum size limit")
	}
	return nil
}

func verifySQLiteIntegrity(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", buildSQLiteDSN(dbPath, true))
	if err != nil {
		return fmt.Errorf("open restored db: %w", err)
	}
	defer func() { _ = db.Close() }()

	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check;`).Scan(&result); err != nil {
		return fmt.Errorf("integrity_check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("sqlite integrity_check failed: %s", result)
	}
	return nil
}

func deriveChunkNonce(base [format.RMETNonceSize]byte, idx uint64) [format.RMETNonceSize]byte {
	out := base
	var seqBytes [8]byte
	binary.BigEndian.PutUint64(seqBytes[:], idx)
	for i := 0; i < 8; i++ {
		out[16+i] ^= seqBytes[i]
	}
	return out
}

func buildChunkAAD(remoteFilename string, hdrBytes [format.RMETHeaderSize]byte, idx uint64, isFinal bool) []byte {
	aad := make([]byte, 0, len(remoteFilename)+format.RMETHeaderSize+9)
	aad = append(aad, remoteFilename...)
	aad = append(aad, hdrBytes[:]...)
	var tail [9]byte
	binary.BigEndian.PutUint64(tail[0:8], idx)
	if isFinal {
		tail[8] = 1
	}
	aad = append(aad, tail[:]...)
	return aad
}

// ReadMetaKeyFile reads and validates a 32-byte raw key file.
func ReadMetaKeyFile(path string) ([]byte, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read meta key file: %w", err)
	}
	if len(data) != MetaKeySize {
		return nil, fmt.Errorf("meta key file %s must be exactly %d bytes (got %d)", path, MetaKeySize, len(data))
	}
	return data, nil
}
