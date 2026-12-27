package config

import (
	"strings"
	"testing"
	"time"
)

// clearEnv blanks every variable Load reads so defaults are exercised
// regardless of the environment the test runs in. Load treats an empty
// value as unset for every variable.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"SERVER_ADDRESS", "DATABASE_URL", "DOMAIN",
		"SMTP_HOST", "SMTP_PORT", "SMTP_USERNAME", "SMTP_PASSWORD", "SMTP_FROM", "SMTP_TLS",
		"JWT_SECRET", "QUOTA_LIMIT_MB", "TOKEN_TTL", "ALLOWED_ORIGINS",
		"DEV_MODE", "TRUST_PROXY", "MAX_BODY_BYTES", "RATE_LIMIT_PER_MINUTE",
		"BOOTSTRAP_EMAIL",
	} {
		t.Setenv(key, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ServerAddress != ":8787" {
		t.Errorf("ServerAddress=%q, want :8787", cfg.ServerAddress)
	}
	if cfg.DatabaseURL != "./data/mysync.db" {
		t.Errorf("DatabaseURL=%q, want ./data/mysync.db", cfg.DatabaseURL)
	}
	if cfg.QuotaLimitMB != 100 {
		t.Errorf("QuotaLimitMB=%d, want 100", cfg.QuotaLimitMB)
	}
	if cfg.TokenTTL != DefaultTokenTTL {
		t.Errorf("TokenTTL=%v, want %v (~10 years)", cfg.TokenTTL, DefaultTokenTTL)
	}
	if DefaultTokenTTL < 9*365*24*time.Hour || DefaultTokenTTL > 11*365*24*time.Hour {
		t.Errorf("DefaultTokenTTL=%v, want about ten years", DefaultTokenTTL)
	}
	if cfg.MaxBodyBytes != 2*1024*1024 {
		t.Errorf("MaxBodyBytes=%d, want 2MiB", cfg.MaxBodyBytes)
	}
	if cfg.RateLimitPerMinute != 120 {
		t.Errorf("RateLimitPerMinute=%d, want 120", cfg.RateLimitPerMinute)
	}
	if len(cfg.AllowedOrigins) != 0 {
		t.Errorf("AllowedOrigins=%v, want empty", cfg.AllowedOrigins)
	}
	if cfg.DevMode || cfg.TrustProxy {
		t.Errorf("DevMode=%v TrustProxy=%v, want both false", cfg.DevMode, cfg.TrustProxy)
	}
	if cfg.SMTPPort != 587 || cfg.SMTPFrom != "noreply@localhost" {
		t.Errorf("SMTPPort=%d SMTPFrom=%q, want 587/noreply@localhost", cfg.SMTPPort, cfg.SMTPFrom)
	}
	if cfg.SMTPTLS != "auto" {
		t.Errorf("SMTPTLS=%q, want auto", cfg.SMTPTLS)
	}
	if cfg.BootstrapEmail != "admin@localhost" {
		t.Errorf("BootstrapEmail=%q, want admin@localhost", cfg.BootstrapEmail)
	}
	// No secret in the environment: Load succeeds, Validate refuses.
	if cfg.JWTSecret != "" {
		t.Errorf("JWTSecret=%q, want empty", cfg.JWTSecret)
	}
	if err := cfg.Validate(); err == nil {
		t.Error("Validate with no JWT_SECRET should fail")
	}
}

func TestLoadFromEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv("SERVER_ADDRESS", ":9999")
	t.Setenv("JWT_SECRET", strings.Repeat("s", 40))
	t.Setenv("QUOTA_LIMIT_MB", "250")
	t.Setenv("TOKEN_TTL", "48h")
	t.Setenv("ALLOWED_ORIGINS", "https://a.example.com, https://b.example.com ,")
	t.Setenv("BOOTSTRAP_EMAIL", "  Admin@Example.COM ")
	t.Setenv("DEV_MODE", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ServerAddress != ":9999" || cfg.QuotaLimitMB != 250 || cfg.TokenTTL != 48*time.Hour {
		t.Errorf("env values not applied: %+v", cfg)
	}
	if len(cfg.AllowedOrigins) != 2 ||
		cfg.AllowedOrigins[0] != "https://a.example.com" ||
		cfg.AllowedOrigins[1] != "https://b.example.com" {
		t.Errorf("AllowedOrigins=%v, want two trimmed origins", cfg.AllowedOrigins)
	}
	if cfg.BootstrapEmail != "admin@example.com" {
		t.Errorf("BootstrapEmail=%q, want lowercased/trimmed admin@example.com", cfg.BootstrapEmail)
	}
	if !cfg.DevMode {
		t.Error("DevMode should be true")
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate with 40-char secret: %v", err)
	}

	// Unparseable numeric/duration/bool values fall back to defaults
	// rather than failing startup.
	t.Setenv("QUOTA_LIMIT_MB", "not-a-number")
	t.Setenv("TOKEN_TTL", "not-a-duration")
	t.Setenv("DEV_MODE", "not-a-bool")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load with garbage values: %v", err)
	}
	if cfg.QuotaLimitMB != 100 || cfg.TokenTTL != DefaultTokenTTL || cfg.DevMode {
		t.Errorf("garbage env should fall back to defaults: quota=%d ttl=%v dev=%v",
			cfg.QuotaLimitMB, cfg.TokenTTL, cfg.DevMode)
	}
}

func TestValidateJWTSecretLength(t *testing.T) {
	cases := []struct {
		name    string
		secret  string
		wantErr bool
	}{
		{"missing", "", true},
		{"whitespace only", "   ", true},
		{"15 chars", strings.Repeat("a", 15), true},
		// 16-31 chars: warning only, must not refuse to start — an
		// existing deployment with a shorter secret keeps running.
		{"16 chars", strings.Repeat("a", 16), false},
		{"31 chars", strings.Repeat("a", 31), false},
		{"32 chars", strings.Repeat("a", 32), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{JWTSecret: tc.secret}
			err := cfg.Validate()
			if tc.wantErr && err == nil {
				t.Errorf("Validate(%d-char secret) = nil, want error", len(tc.secret))
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Validate(%d-char secret) = %v, want nil (warning only)", len(tc.secret), err)
			}
		})
	}
}

func TestValidateWildcardOriginsProductionNoError(t *testing.T) {
	// ALLOWED_ORIGINS=* in production warns and is ignored by the router
	// (router-level fallback is covered in server/tests); Validate itself
	// must not refuse to start, or an upgrade crash-loops the deployment.
	cfg := &Config{
		JWTSecret:      strings.Repeat("a", 32),
		AllowedOrigins: []string{"*"},
		DevMode:        false,
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate wildcard origins in production: %v, want nil", err)
	}
	cfg.DevMode = true
	if err := cfg.Validate(); err != nil {
		t.Errorf("Validate wildcard origins in dev mode: %v, want nil", err)
	}
}

func TestIsSMTPEnabled(t *testing.T) {
	base := Config{
		SMTPHost:     "smtp.example.com",
		SMTPUsername: "relay@example.com",
		SMTPPassword: "real-password",
	}
	if !base.IsSMTPEnabled() {
		t.Fatal("fully configured SMTP should be enabled")
	}

	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"blank host", func(c *Config) { c.SMTPHost = "" }},
		{"blank username", func(c *Config) { c.SMTPUsername = "" }},
		{"blank password", func(c *Config) { c.SMTPPassword = "" }},
		{"example gmail username", func(c *Config) { c.SMTPUsername = "your-email@gmail.com" }},
		{"example gmail username case/space", func(c *Config) { c.SMTPUsername = "  Your-Email@Gmail.com " }},
		{"yourdomain username", func(c *Config) { c.SMTPUsername = "noreply@yourdomain.com" }},
		{"your- password", func(c *Config) { c.SMTPPassword = "your-password" }},
		{"placeholder password", func(c *Config) { c.SMTPPassword = "placeholder-value" }},
		{"change-me password", func(c *Config) { c.SMTPPassword = "change-me-please" }},
		{"changeme password", func(c *Config) { c.SMTPPassword = "changeme" }},
		{"change-me password case/space", func(c *Config) { c.SMTPPassword = "  CHANGE-ME " }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if cfg.IsSMTPEnabled() {
				t.Errorf("IsSMTPEnabled with %s = true, want false (fail closed)", tc.name)
			}
		})
	}
}

func TestLoadTokenTTLNonPositiveFallsBack(t *testing.T) {
	clearEnv(t)
	for _, value := range []string{"0s", "-48h"} {
		t.Setenv("TOKEN_TTL", value)
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load TOKEN_TTL=%s: %v", value, err)
		}
		if cfg.TokenTTL != DefaultTokenTTL {
			t.Errorf("TOKEN_TTL=%s: TokenTTL=%v, want default %v", value, cfg.TokenTTL, DefaultTokenTTL)
		}
	}
	// A positive override is honoured exactly, however short.
	t.Setenv("TOKEN_TTL", "1h")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TokenTTL != time.Hour {
		t.Errorf("TOKEN_TTL=1h: TokenTTL=%v, want 1h", cfg.TokenTTL)
	}
}

func TestCredentialEmailConfigured(t *testing.T) {
	base := Config{
		SMTPHost:     "smtp.example.com",
		SMTPUsername: "relay@example.com",
		SMTPPassword: "real-password",
		Domain:       "mysync.example.com",
	}
	if !base.CredentialEmailConfigured() {
		t.Fatal("SMTP + DOMAIN should allow credential email")
	}
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"DOMAIN unset", func(c *Config) { c.Domain = "" }},
		{"DOMAIN blank", func(c *Config) { c.Domain = "  " }},
		{"SMTP unset", func(c *Config) { c.SMTPHost = "" }},
		{"placeholder SMTP", func(c *Config) { c.SMTPUsername = "your-email@gmail.com" }},
		// DEV_MODE signs in directly and never emails, so it must not
		// relax the gate if the email path is ever reached.
		{"DEV_MODE without DOMAIN", func(c *Config) { c.DevMode = true; c.Domain = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if cfg.CredentialEmailConfigured() {
				t.Errorf("CredentialEmailConfigured with %s = true, want false (fail closed)", tc.name)
			}
		})
	}
}

func TestSMTPTLSModes(t *testing.T) {
	for _, mode := range []string{"auto", "starttls", "implicit", "none"} {
		clearEnv(t)
		t.Setenv("JWT_SECRET", strings.Repeat("s", 40))
		t.Setenv("SMTP_TLS", " "+strings.ToUpper(mode)+" ")
		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load SMTP_TLS=%s: %v", mode, err)
		}
		if cfg.SMTPTLS != mode {
			t.Errorf("SMTPTLS=%q, want %q (normalised)", cfg.SMTPTLS, mode)
		}
		if err := cfg.Validate(); err != nil {
			t.Errorf("Validate SMTP_TLS=%s: %v", mode, err)
		}
	}

	clearEnv(t)
	t.Setenv("JWT_SECRET", strings.Repeat("s", 40))
	t.Setenv("SMTP_TLS", "sometimes")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load invalid SMTP_TLS: %v", err)
	}
	if err := cfg.Validate(); err == nil {
		t.Error("Validate with SMTP_TLS=sometimes should fail")
	}
}
