package config

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"net/netip"
	"path/filepath"
	"testing"
)

func TestParseEncryptionKey_ValidFormats(t *testing.T) {
	want := make([]byte, 32)
	for i := range want {
		want[i] = byte(i + 1)
	}
	want[31] = 0xff // ensure URL vs std base64 characters (+ or /) are exercised

	cases := []struct {
		name string
		raw  string
	}{
		{name: "hex", raw: hex.EncodeToString(want)},
		{name: "hex_uppercase_whitespace", raw: "  " + string(bytes.ToUpper([]byte(hex.EncodeToString(want)))) + "\n"},
		{name: "std_base64", raw: base64.StdEncoding.EncodeToString(want)},
		{name: "raw_std_base64", raw: base64.RawStdEncoding.EncodeToString(want)},
		{name: "url_base64", raw: base64.URLEncoding.EncodeToString(want)},
		{name: "raw_url_base64", raw: base64.RawURLEncoding.EncodeToString(want)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseEncryptionKey(tc.raw)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("decoded key mismatch: got %x, want %x", got, want)
			}
		})
	}
}

func TestParseEncryptionKey_InvalidFormats(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "whitespace", raw: "   \t\n"},
		{name: "placeholder", raw: "generate-with-openssl-rand-base64-32"},
		{name: "31_bytes_base64", raw: base64.StdEncoding.EncodeToString(make([]byte, 31))},
		{name: "33_bytes_base64", raw: base64.StdEncoding.EncodeToString(make([]byte, 33))},
		{name: "32_char_raw_ascii_non_base64", raw: "not-a-valid-32-byte-key-!@#$%^&*"},
		{name: "32_char_valid_base64_24_bytes", raw: "ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"},
		{name: "64_char_bad_hex", raw: "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"},
		{name: "62_char_hex_31_bytes", raw: hex.EncodeToString(make([]byte, 31))},
		{name: "66_char_hex_33_bytes", raw: hex.EncodeToString(make([]byte, 33))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseEncryptionKey(tc.raw); err == nil {
				t.Fatalf("expected error for %q, got nil", tc.raw)
			}
		})
	}
}

func TestParseTrustedProxies(t *testing.T) {
	t.Run("default_list", func(t *testing.T) {
		prefixes, err := ParseTrustedProxies(DefaultTrustedProxies)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(prefixes) != 5 {
			t.Fatalf("expected 5 default prefixes, got %d", len(prefixes))
		}
	})

	t.Run("explicit_empty", func(t *testing.T) {
		prefixes, err := ParseTrustedProxies("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(prefixes) != 0 {
			t.Fatalf("expected 0 prefixes, got %d", len(prefixes))
		}
	})

	t.Run("single_ips_and_cidrs", func(t *testing.T) {
		prefixes, err := ParseTrustedProxies("203.0.113.5, 10.20.0.0/16, ::ffff:192.168.1.9")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(prefixes) != 3 {
			t.Fatalf("expected 3 prefixes, got %d", len(prefixes))
		}
		if !prefixes[0].Contains(netip.MustParseAddr("203.0.113.5")) {
			t.Fatalf("expected single IP prefix to contain 203.0.113.5")
		}
		if !prefixes[1].Contains(netip.MustParseAddr("10.20.30.40")) {
			t.Fatalf("expected CIDR to contain 10.20.30.40")
		}
		if !prefixes[2].Contains(netip.MustParseAddr("192.168.1.9")) {
			t.Fatalf("expected unmapped IPv4 prefix to contain 192.168.1.9")
		}
	})

	t.Run("malformed_entries", func(t *testing.T) {
		for _, bad := range []string{"127.0.0.1/33", "not-an-ip", "127.0.0.1,,10.0.0.0/8"} {
			if _, err := ParseTrustedProxies(bad); err == nil {
				t.Fatalf("expected error for %q", bad)
			}
		}
	})
}

func TestLoad_ValidationAndDefaults(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))

	t.Run("defaults_with_valid_key", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", validKey)
		t.Setenv("PORT", "")
		t.Setenv("BASE_URL", "")
		t.Setenv("DATA_DIR", "")
		t.Setenv("FFMPEG_PATH", "")
		t.Setenv("OWNER_USERNAME", "")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.Port != DefaultPort || cfg.ListenAddr() != ":8080" {
			t.Fatalf("unexpected port/listen addr: %q / %q", cfg.Port, cfg.ListenAddr())
		}
		if cfg.BaseURL != DefaultBaseURL {
			t.Fatalf("unexpected BaseURL: %q", cfg.BaseURL)
		}
		if cfg.DataDir != DefaultDataDir {
			t.Fatalf("unexpected DataDir: %q", cfg.DataDir)
		}
		if cfg.FFmpegPath != DefaultFFmpegPath {
			t.Fatalf("unexpected FFmpegPath: %q", cfg.FFmpegPath)
		}
		if cfg.DBPath() != filepath.Join(DefaultDataDir, "app.db") {
			t.Fatalf("unexpected DBPath: %q", cfg.DBPath())
		}
		if cfg.JobsDir() != filepath.Join(DefaultDataDir, "jobs") {
			t.Fatalf("unexpected JobsDir: %q", cfg.JobsDir())
		}
		if cfg.OwnerUsername != DefaultOwnerUsername {
			t.Fatalf("unexpected OwnerUsername: %q", cfg.OwnerUsername)
		}
		if len(cfg.TrustedProxies) != 5 {
			t.Fatalf("expected 5 default trusted proxies, got %d", len(cfg.TrustedProxies))
		}
	})

	t.Run("ffmpeg_path_override", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", validKey)
		t.Setenv("FFMPEG_PATH", "  /usr/local/bin/ffmpeg-custom  ")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.FFmpegPath != "/usr/local/bin/ffmpeg-custom" {
			t.Fatalf("unexpected FFmpegPath: %q", cfg.FFmpegPath)
		}
	})

	t.Run("explicit_empty_trusted_proxies", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", validKey)
		t.Setenv("TRUSTED_PROXIES", "")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(cfg.TrustedProxies) != 0 {
			t.Fatalf("expected empty TrustedProxies when explicitly blank, got %d", len(cfg.TrustedProxies))
		}
	})

	t.Run("invalid_port_fails", func(t *testing.T) {
		for _, badPort := range []string{"0", "65536", "-1", "http"} {
			t.Setenv("ENCRYPTION_KEY", validKey)
			t.Setenv("PORT", badPort)
			if _, err := Load(); err == nil {
				t.Fatalf("expected Load() to fail for PORT=%q", badPort)
			}
		}
	})

	t.Run("invalid_base_url_fails", func(t *testing.T) {
		for _, badURL := range []string{"not-a-url", "ftp://example.com", "https://"} {
			t.Setenv("ENCRYPTION_KEY", validKey)
			t.Setenv("BASE_URL", badURL)
			if _, err := Load(); err == nil {
				t.Fatalf("expected Load() to fail for BASE_URL=%q", badURL)
			}
		}
	})

	t.Run("base_url_trailing_slash_trimmed", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", validKey)
		t.Setenv("BASE_URL", "https://svila.example.com/")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.BaseURL != "https://svila.example.com" {
			t.Fatalf("expected trimmed BaseURL, got %q", cfg.BaseURL)
		}
	})

	t.Run("load_data_dir_without_encryption_key", func(t *testing.T) {
		t.Setenv("ENCRYPTION_KEY", "")
		t.Setenv("DATA_DIR", "/tmp/custom-svila-data")
		if got := LoadDataDir(); got != "/tmp/custom-svila-data" {
			t.Fatalf("got %q, want /tmp/custom-svila-data", got)
		}
	})
}
