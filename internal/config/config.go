package config

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultPort           = "8080"
	DefaultBaseURL        = "http://localhost:8080"
	DefaultDataDir        = "/data"
	DefaultFFmpegPath     = "ffmpeg"
	DefaultOwnerUsername  = "owner"
	DefaultTrustedProxies = "127.0.0.1/8,::1/128,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"
)

type Config struct {
	Port                string
	BaseURL             string
	DataDir             string
	FFmpegPath          string
	TrustedProxies      []netip.Prefix
	EncryptionKey       []byte
	OwnerUsername       string
	OwnerPassword       string
	SvilaEmail          string
	SvilaPassword       string
	YouTubeClientID     string
	YouTubeClientSecret string
}

func Load() (*Config, error) {
	port := envOrDefault("PORT", DefaultPort)
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, fmt.Errorf("invalid PORT %q: must be an integer between 1 and 65535", port)
	}
	port = strconv.Itoa(portNum)

	baseURL := strings.TrimRight(envOrDefault("BASE_URL", DefaultBaseURL), "/")
	parsedURL, err := url.Parse(baseURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("invalid BASE_URL %q: must be a valid http or https URL with host", baseURL)
	}

	dataDir := LoadDataDir()

	rawProxies, hasProxies := os.LookupEnv("TRUSTED_PROXIES")
	if !hasProxies {
		rawProxies = DefaultTrustedProxies
	}
	trustedProxies, err := ParseTrustedProxies(rawProxies)
	if err != nil {
		return nil, fmt.Errorf("invalid TRUSTED_PROXIES: %w", err)
	}

	encKey, err := ParseEncryptionKey(os.Getenv("ENCRYPTION_KEY"))
	if err != nil {
		return nil, fmt.Errorf("invalid ENCRYPTION_KEY: %w", err)
	}

	ownerUsername := envOrDefault("OWNER_USERNAME", DefaultOwnerUsername)
	ffmpegPath := envOrDefault("FFMPEG_PATH", DefaultFFmpegPath)

	return &Config{
		Port:                port,
		BaseURL:             baseURL,
		DataDir:             dataDir,
		FFmpegPath:          ffmpegPath,
		TrustedProxies:      trustedProxies,
		EncryptionKey:       encKey,
		OwnerUsername:       ownerUsername,
		OwnerPassword:       os.Getenv("OWNER_PASSWORD"),
		SvilaEmail:          strings.TrimSpace(os.Getenv("SVILA_EMAIL")),
		SvilaPassword:       os.Getenv("SVILA_PASSWORD"),
		YouTubeClientID:     strings.TrimSpace(os.Getenv("YOUTUBE_CLIENT_ID")),
		YouTubeClientSecret: strings.TrimSpace(os.Getenv("YOUTUBE_CLIENT_SECRET")),
	}, nil
}

// Intended for CLI commands such as reset-password that do not require ENCRYPTION_KEY.
func LoadDataDir() string {
	return envOrDefault("DATA_DIR", DefaultDataDir)
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func (c *Config) DBPath() string {
	return filepath.Join(c.DataDir, "app.db")
}

func (c *Config) JobsDir() string {
	return filepath.Join(c.DataDir, "jobs")
}

func (c *Config) ListenAddr() string {
	return ":" + c.Port
}

// ParseEncryptionKey validates and decodes a 32-byte encryption key from
// 64-character hex or base64 (standard, raw standard, URL, or raw URL).
func ParseEncryptionKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("key is required (expected 32-byte base64 or 64-char hex)")
	}

	if len(s) == 64 {
		// Try 64-char hex first; fall through to base64 length validation on error.
		if decoded, err := hex.DecodeString(s); err == nil && len(decoded) == 32 {
			return decoded, nil
		}
	}

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		decoded, err := enc.DecodeString(s)
		if err == nil {
			if len(decoded) == 32 {
				return decoded, nil
			}
			return nil, fmt.Errorf("decoded key length is %d bytes, expected 32 bytes", len(decoded))
		}
	}

	return nil, errors.New("must be 32-byte base64 or 64-char hex")
}

func ParseTrustedProxies(raw string) ([]netip.Prefix, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	parts := strings.Split(trimmed, ",")
	prefixes := make([]netip.Prefix, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			return nil, errors.New("empty entry in list")
		}
		if strings.Contains(token, "/") {
			prefix, err := netip.ParsePrefix(token)
			if err != nil {
				return nil, fmt.Errorf("bad CIDR %q: %w", token, err)
			}
			addr := prefix.Addr().Unmap()
			// Preserve prefix length adjusted if mapped IPv6 was supplied, otherwise keep masked canonical prefix.
			if prefix.Addr().Is4In6() {
				bits := prefix.Bits() - 96
				if bits < 0 {
					return nil, fmt.Errorf("bad IPv4-mapped CIDR %q", token)
				}
				prefixes = append(prefixes, netip.PrefixFrom(addr, bits).Masked())
			} else {
				prefixes = append(prefixes, prefix.Masked())
			}
			continue
		}

		addr, err := netip.ParseAddr(token)
		if err != nil {
			return nil, fmt.Errorf("bad IP %q: %w", token, err)
		}
		addr = addr.Unmap()
		prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
	}

	return prefixes, nil
}
