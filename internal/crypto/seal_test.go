package crypto

import (
	"bytes"
	"strings"
	"testing"
)

func testKey(b byte) []byte {
	return bytes.Repeat([]byte{b}, 32)
}

func TestSealer_KeyLength(t *testing.T) {
	for _, size := range []int{0, 16, 31, 33, 64} {
		if _, err := NewSealer(make([]byte, size)); err == nil {
			t.Fatalf("expected error for key size %d", size)
		}
	}
	if _, err := NewSealer(testKey(0x11)); err != nil {
		t.Fatalf("unexpected error for 32-byte key: %v", err)
	}
}

func TestSealer_EncryptDecrypt(t *testing.T) {
	sealer, err := NewSealer(testKey(0x2a))
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}

	t.Run("roundtrip_bytes_and_empty", func(t *testing.T) {
		for _, pt := range [][]byte{
			[]byte("super-secret-svila-password"),
			{},
			bytes.Repeat([]byte("padel"), 200),
		} {
			blob, err := sealer.Encrypt(pt)
			if err != nil {
				t.Fatalf("Encrypt: %v", err)
			}
			if blob[0] != cipherVersionByte {
				t.Fatalf("expected version byte 0x01, got 0x%02x", blob[0])
			}
			got, err := sealer.Decrypt(blob)
			if err != nil {
				t.Fatalf("Decrypt: %v", err)
			}
			if !bytes.Equal(got, pt) {
				t.Fatalf("plaintext mismatch: got %q, want %q", got, pt)
			}
		}
	})

	t.Run("roundtrip_string", func(t *testing.T) {
		want := "p@d3l-clüb-secret-🔑"
		blob, err := sealer.EncryptString(want)
		if err != nil {
			t.Fatalf("EncryptString: %v", err)
		}
		got, err := sealer.DecryptString(blob)
		if err != nil {
			t.Fatalf("DecryptString: %v", err)
		}
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("unique_nonce_per_encryption", func(t *testing.T) {
		blob1, err := sealer.EncryptString("same-secret")
		if err != nil {
			t.Fatalf("EncryptString 1: %v", err)
		}
		blob2, err := sealer.EncryptString("same-secret")
		if err != nil {
			t.Fatalf("EncryptString 2: %v", err)
		}
		if bytes.Equal(blob1, blob2) {
			t.Fatal("expected distinct ciphertexts for identical plaintexts")
		}
	})

	t.Run("tamper_and_wrong_key_fail", func(t *testing.T) {
		blob, err := sealer.EncryptString("sensitive-token")
		if err != nil {
			t.Fatalf("EncryptString: %v", err)
		}

		// Tamper version byte (authenticated via AAD)
		badVer := append([]byte(nil), blob...)
		badVer[0] = 0x02
		if _, err := sealer.Decrypt(badVer); err == nil {
			t.Fatal("expected error for tampered version byte")
		}

		// Tamper ciphertext byte
		badCT := append([]byte(nil), blob...)
		badCT[len(badCT)-1] ^= 0xff
		if _, err := sealer.Decrypt(badCT); err == nil {
			t.Fatal("expected error for tampered ciphertext")
		}

		// Truncated blob
		if _, err := sealer.Decrypt(blob[:10]); err == nil {
			t.Fatal("expected error for truncated ciphertext")
		}

		// Wrong key
		other, _ := NewSealer(testKey(0x99))
		if _, err := other.Decrypt(blob); err == nil {
			t.Fatal("expected error for wrong key")
		}
	})
}

func TestArgon2idPasswordHashAndVerify(t *testing.T) {
	hash1, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	hash2, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword 2: %v", err)
	}
	if hash1 == hash2 {
		t.Fatal("expected distinct salts per hash")
	}
	if !strings.HasPrefix(hash1, "$argon2id$v=19$m=65536,t=3,p=1$") {
		t.Fatalf("unexpected hash prefix: %q", hash1)
	}

	ok, err := VerifyPassword("correct-horse-battery-staple", hash1)
	if err != nil || !ok {
		t.Fatalf("expected valid password to verify, ok=%v err=%v", ok, err)
	}

	ok, err = VerifyPassword("wrong-password", hash1)
	if err != nil {
		t.Fatalf("unexpected error verifying wrong password: %v", err)
	}
	if ok {
		t.Fatal("expected wrong password to fail verification")
	}

	ok, err = VerifyPassword("", hash1)
	if err != nil || ok {
		t.Fatalf("expected empty password not to verify, ok=%v err=%v", ok, err)
	}

	for _, bad := range []string{
		"",
		"$bcrypt$v=19$m=65536,t=3,p=1$abc$def",
		"$argon2id$v=18$m=65536,t=3,p=1$abc$def",
		"$argon2id$v=19$m=65536,t=3$abc$def",
		"$argon2id$v=19$m=65536,t=3,p=1$!bad!$def",
	} {
		if _, err := VerifyPassword("pw", bad); err == nil {
			t.Fatalf("expected error for malformed hash %q", bad)
		}
	}
}

func TestTokens(t *testing.T) {
	if _, err := GenerateToken(8); err == nil {
		t.Fatal("expected error for short token length")
	}
	t1, err := GenerateToken(32)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	t2, err := GenerateToken(32)
	if err != nil {
		t.Fatalf("GenerateToken 2: %v", err)
	}
	if t1 == t2 || len(t1) < 40 {
		t.Fatalf("unexpected tokens: %q / %q", t1, t2)
	}
	h1 := HashToken(t1)
	h2 := HashToken(t1)
	if len(h1) != 64 || h1 != h2 {
		t.Fatalf("unexpected token hash: %q", h1)
	}
	if h1 == HashToken(t2) {
		t.Fatal("distinct tokens should not share hash")
	}
}
