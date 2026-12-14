package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base32"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	CertFilename          = "cert.pem"
	KeyFilename           = "key.pem"
	DefaultNodeCommonName = "syncthing"
	RelayCommonName       = "strelaysrv"

	deviceIDByteLength = 32
	luhnAlphabet       = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	certLifetime       = 20 * 365 * 24 * time.Hour
	certClockSkew      = time.Hour
)

// DeviceID is a 32-byte SHA-256 hash of a node's DER-encoded TLS certificate,
// formatted using Syncthing's canonical Base32 + Luhn-32 check-digit encoding.
type DeviceID [deviceIDByteLength]byte

var EmptyDeviceID DeviceID

// DeviceIDFromCertDER computes the Syncthing Device ID for a raw DER certificate.
func DeviceIDFromCertDER(der []byte) DeviceID {
	return DeviceID(sha256.Sum256(der))
}

// ParseDeviceID parses and strictly validates a Syncthing Device ID string with
// Luhn-32 check digits (with or without hyphen/space chunk separators).
func ParseDeviceID(raw string) (DeviceID, error) {
	cleaned := strings.TrimSpace(raw)
	cleaned = strings.ToUpper(cleaned)
	cleaned = strings.ReplaceAll(cleaned, "-", "")
	cleaned = strings.ReplaceAll(cleaned, " ", "")

	if len(cleaned) != 56 {
		return EmptyDeviceID, fmt.Errorf("device ID %q must have 56 base32 characters including check digits (got %d)", raw, len(cleaned))
	}

	unverified, err := stripAndVerifyLuhn(cleaned)
	if err != nil {
		return EmptyDeviceID, fmt.Errorf("device ID %q: %w", raw, err)
	}
	if luhn32Codepoint(unverified[len(unverified)-1])&0x0f != 0 {
		return EmptyDeviceID, fmt.Errorf("device ID %q: non-canonical trailing base32 bits", raw)
	}

	decoded, err := base32.StdEncoding.DecodeString(unverified + "====")
	if err != nil {
		return EmptyDeviceID, fmt.Errorf("device ID %q: invalid base32 encoding: %w", raw, err)
	}
	if len(decoded) != deviceIDByteLength {
		return EmptyDeviceID, fmt.Errorf("device ID %q: decoded length %d, want %d", raw, len(decoded), deviceIDByteLength)
	}

	var id DeviceID
	copy(id[:], decoded)
	if id.IsZero() {
		return EmptyDeviceID, fmt.Errorf("device ID %q must not be all zeroes", raw)
	}
	return id, nil
}

// String returns the canonical hyphen-chunked Syncthing Device ID representation.
func (id DeviceID) String() string {
	if id.IsZero() {
		return ""
	}
	encoded := strings.TrimRight(base32.StdEncoding.EncodeToString(id[:]), "=")
	withCheckDigits := appendLuhn(encoded)
	return chunkBySeven(withCheckDigits)
}

// Short returns the 7-character Syncthing short Device ID prefix.
func (id DeviceID) Short() string {
	full := id.String()
	if len(full) < 7 {
		return full
	}
	return full[:7]
}

// IsZero reports whether the DeviceID is the all-zero empty identifier.
func (id DeviceID) IsZero() bool {
	return id == EmptyDeviceID
}

// Compare orders two DeviceIDs lexicographically by raw byte value, matching Syncthing.
func (id DeviceID) Compare(other DeviceID) int {
	return bytes.Compare(id[:], other[:])
}

// EnsureIdentity creates a persistent ECDSA P-384 TLS identity (cert.pem and key.pem)
// in dir if neither file exists. If both files already exist, they are verified as a
// matching keypair and the existing DeviceID is returned with created=false.
func EnsureIdentity(dir, commonName string) (DeviceID, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return EmptyDeviceID, false, errors.New("identity directory path is empty")
	}
	if strings.TrimSpace(commonName) == "" {
		commonName = DefaultNodeCommonName
	}

	cleanDir := filepath.Clean(dir)
	certPath := filepath.Join(cleanDir, CertFilename)
	keyPath := filepath.Join(cleanDir, KeyFilename)

	// Fast path: when both files already exist, verify and return without
	// requiring write access to dir (supports read-only identity mounts).
	certExists, err := fileExists(certPath)
	if err != nil {
		return EmptyDeviceID, false, fmt.Errorf("stat certificate %q: %w", certPath, err)
	}
	keyExists, err := fileExists(keyPath)
	if err != nil {
		return EmptyDeviceID, false, fmt.Errorf("stat private key %q: %w", keyPath, err)
	}
	if certExists && keyExists {
		id, err := LoadKeyPairDeviceID(cleanDir)
		if err != nil {
			return EmptyDeviceID, false, err
		}
		return id, false, nil
	}

	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return EmptyDeviceID, false, fmt.Errorf("create identity directory %q: %w", cleanDir, err)
	}

	unlock, err := lockIdentityDir(cleanDir)
	if err != nil {
		return EmptyDeviceID, false, err
	}
	defer unlock()

	certExists, err = fileExists(certPath)
	if err != nil {
		return EmptyDeviceID, false, fmt.Errorf("stat certificate %q: %w", certPath, err)
	}
	keyExists, err = fileExists(keyPath)
	if err != nil {
		return EmptyDeviceID, false, fmt.Errorf("stat private key %q: %w", keyPath, err)
	}
	if certExists && keyExists {
		id, err := LoadKeyPairDeviceID(cleanDir)
		if err != nil {
			return EmptyDeviceID, false, err
		}
		return id, false, nil
	}
	if certExists != keyExists {
		return EmptyDeviceID, false, fmt.Errorf("incomplete identity in %q: both %s and %s must exist or both must be absent", dir, CertFilename, KeyFilename)
	}

	certPEM, keyPEM, der, err := generateSelfSignedECDSA(commonName)
	if err != nil {
		return EmptyDeviceID, false, err
	}

	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return EmptyDeviceID, false, fmt.Errorf("write private key %q: %w", keyPath, err)
	}
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		_ = os.Remove(keyPath)
		return EmptyDeviceID, false, fmt.Errorf("write certificate %q: %w", certPath, err)
	}

	return DeviceIDFromCertDER(der), true, nil
}

// LoadKeyPairDeviceID validates that cert.pem and key.pem in dir exist and form
// a matching TLS keypair, returning the certificate's Device ID.
func LoadKeyPairDeviceID(dir string) (DeviceID, error) {
	certPath := filepath.Join(dir, CertFilename)
	keyPath := filepath.Join(dir, KeyFilename)
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return EmptyDeviceID, fmt.Errorf("load identity keypair from %q: %w", dir, err)
	}
	if len(pair.Certificate) == 0 {
		return EmptyDeviceID, fmt.Errorf("identity certificate in %q contains no certificates", certPath)
	}
	return DeviceIDFromCertDER(pair.Certificate[0]), nil
}

// LoadDeviceIDFromCert computes the Device ID solely from cert.pem without
// requiring read access to key.pem.
func LoadDeviceIDFromCert(certPath string) (DeviceID, error) {
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return EmptyDeviceID, fmt.Errorf("read certificate %q: %w", certPath, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return EmptyDeviceID, fmt.Errorf("certificate %q does not contain a valid PEM CERTIFICATE block", certPath)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return EmptyDeviceID, fmt.Errorf("parse certificate %q: %w", certPath, err)
	}
	return DeviceIDFromCertDER(cert.Raw), nil
}

func generateSelfSignedECDSA(commonName string) (certPEM, keyPEM, der []byte, err error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate ECDSA P-384 key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serialNumber, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate certificate serial number: %w", err)
	}

	now := time.Now().UTC()
	template := x509.Certificate{
		SerialNumber: serialNumber,
		Subject: pkix.Name{
			CommonName: commonName,
		},
		DNSNames:              []string{commonName},
		NotBefore:             now.Add(-certClockSkew),
		NotAfter:              now.Add(certLifetime),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	der, err = x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create self-signed certificate: %w", err)
	}

	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("marshal EC private key: %w", err)
	}

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, der, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func luhn32Codepoint(b byte) int {
	switch {
	case 'A' <= b && b <= 'Z':
		return int(b - 'A')
	case '2' <= b && b <= '7':
		return int(b + 26 - '2')
	default:
		return -1
	}
}

// luhn32 computes Syncthing's base-32 check character for a 13-character group.
func luhn32(group string) (byte, error) {
	const base = 32
	factor := 1
	sum := 0

	for i := range len(group) {
		cp := luhn32Codepoint(group[i])
		if cp < 0 {
			return 0, fmt.Errorf("invalid base32 character %q", group[i])
		}
		addend := factor * cp
		if factor == 2 {
			factor = 1
		} else {
			factor = 2
		}
		sum += (addend / base) + (addend % base)
	}

	checkCodepoint := (base - (sum % base)) % base
	return luhnAlphabet[checkCodepoint], nil
}

func appendLuhn(base32Body string) string {
	out := make([]byte, 56)
	for i := range 4 {
		group := base32Body[i*13 : (i+1)*13]
		copy(out[i*14:], group)
		check, err := luhn32(group)
		if err != nil {
			panic(err)
		}
		out[i*14+13] = check
	}
	return string(out)
}

func stripAndVerifyLuhn(full string) (string, error) {
	out := make([]byte, 52)
	for i := range 4 {
		group := full[i*14 : i*14+13]
		wantCheck := full[i*14+13]
		gotCheck, err := luhn32(group)
		if err != nil {
			return "", err
		}
		if wantCheck != gotCheck {
			return "", fmt.Errorf("check digit mismatch in group %d (got %q, expected %q)", i+1, wantCheck, gotCheck)
		}
		copy(out[i*13:], group)
	}
	return string(out), nil
}

func chunkBySeven(s string) string {
	const chunkLen = 7
	chunks := len(s) / chunkLen
	out := make([]byte, chunks*(chunkLen+1)-1)
	for i := range chunks {
		if i > 0 {
			out[i*(chunkLen+1)-1] = '-'
		}
		copy(out[i*(chunkLen+1):], s[i*chunkLen:(i+1)*chunkLen])
	}
	return string(out)
}
