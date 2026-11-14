package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	cipherVersionByte byte = 0x01

	argonMemory  uint32 = 64 * 1024
	argonTime    uint32 = 3
	argonThreads uint8  = 1
	argonSaltLen        = 16
	argonKeyLen  uint32 = 32
)

type Sealer struct {
	aead cipher.AEAD
}

func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("encryption key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create AES cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create GCM: %w", err)
	}
	return &Sealer{aead: aead}, nil
}

// Encrypt seals plaintext using wire format [0x01][12-byte nonce][GCM ciphertext + tag].
func (s *Sealer) Encrypt(plaintext []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	out := make([]byte, 1+nonceSize, 1+nonceSize+len(plaintext)+s.aead.Overhead())
	out[0] = cipherVersionByte
	if _, err := io.ReadFull(rand.Reader, out[1:1+nonceSize]); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	aad := []byte{cipherVersionByte}
	return s.aead.Seal(out, out[1:1+nonceSize], plaintext, aad), nil
}

func (s *Sealer) Decrypt(blob []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	if len(blob) < 1+nonceSize+s.aead.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	if blob[0] != cipherVersionByte {
		return nil, fmt.Errorf("unsupported ciphertext version %d", blob[0])
	}
	nonce := blob[1 : 1+nonceSize]
	ciphertext := blob[1+nonceSize:]
	aad := []byte{cipherVersionByte}
	plaintext, err := s.aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("decrypt ciphertext: %w", err)
	}
	if plaintext == nil {
		return []byte{}, nil
	}
	return plaintext, nil
}

func (s *Sealer) EncryptString(plaintext string) ([]byte, error) {
	return s.Encrypt([]byte(plaintext))
}

func (s *Sealer) DecryptString(blob []byte) (string, error) {
	plaintext, err := s.Decrypt(blob)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

func HashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf(
		"$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		argonMemory,
		argonTime,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// VerifyPassword verifies a plaintext password against an Argon2id PHC hash in constant time.
func VerifyPassword(password, encodedHash string) (bool, error) {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, errors.New("invalid argon2id hash format")
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return false, fmt.Errorf("parse argon2 version: %w", err)
	}
	if version != argon2.Version {
		return false, fmt.Errorf("unsupported argon2 version %d", version)
	}

	memCost, timeCost, threads, err := parseArgonParams(parts[3])
	if err != nil {
		return false, err
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return false, errors.New("invalid argon2 salt")
	}
	expectedHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expectedHash) == 0 {
		return false, errors.New("invalid argon2 digest")
	}

	derived := argon2.IDKey([]byte(password), salt, timeCost, memCost, threads, uint32(len(expectedHash)))
	return subtle.ConstantTimeCompare(derived, expectedHash) == 1, nil
}

func parseArgonParams(raw string) (mem uint32, timeCost uint32, threads uint8, err error) {
	var seenM, seenT, seenP bool
	for _, field := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			return 0, 0, 0, errors.New("malformed argon2 parameter")
		}
		n, parseErr := strconv.ParseUint(v, 10, 32)
		if parseErr != nil || n == 0 {
			return 0, 0, 0, fmt.Errorf("invalid argon2 parameter %s", k)
		}
		switch k {
		case "m":
			if n > 512*1024 {
				return 0, 0, 0, errors.New("argon2 memory parameter out of bounds")
			}
			mem = uint32(n)
			seenM = true
		case "t":
			if n > 20 {
				return 0, 0, 0, errors.New("argon2 time parameter out of bounds")
			}
			timeCost = uint32(n)
			seenT = true
		case "p":
			if n > 16 {
				return 0, 0, 0, errors.New("argon2 parallelism parameter out of bounds")
			}
			threads = uint8(n)
			seenP = true
		default:
			return 0, 0, 0, fmt.Errorf("unknown argon2 parameter %q", k)
		}
	}
	if !seenM || !seenT || !seenP {
		return 0, 0, 0, errors.New("incomplete argon2 parameters")
	}
	return mem, timeCost, threads, nil
}

func GenerateToken(numBytes int) (string, error) {
	if numBytes < 16 {
		return "", fmt.Errorf("token length %d too small, minimum 16 bytes", numBytes)
	}
	buf := make([]byte, numBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func HashToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}
