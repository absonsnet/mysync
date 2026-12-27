package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultTokenTTL is the device-token lifetime when TOKEN_TTL is unset:
// about ten years. A paired browser is a long-lived credential the user
// revokes explicitly; a 30-day expiry silently unpaired idle browsers
// (the extension can only rotate while it runs). Operators who want a
// shorter lifetime set TOKEN_TTL (a Go duration, e.g. 720h) — the
// extension rotates before expiry and can heal an expired-but-not-revoked
// token via POST /devices/refresh-token either way.
const DefaultTokenTTL = 10 * 365 * 24 * time.Hour

// Config holds all configuration for the server
type Config struct {
	ServerAddress string
	DatabaseURL   string
	Domain        string
	SMTPHost      string
	SMTPPort      int
	SMTPUsername  string
	SMTPPassword  string
	SMTPFrom      string

	// SMTPTLS selects how the mailer secures the SMTP connection:
	// "auto" (default; STARTTLS when the server advertises it, as
	// smtp.SendMail behaved), "starttls" (require the upgrade, fail
	// if not advertised), "implicit" (TLS from the first byte, the
	// port-465 style), or "none" (plaintext, explicit opt-in only —
	// credentials and links cross the network readable).
	SMTPTLS        string
	JWTSecret      string
	QuotaLimitMB   int64
	TokenTTL       time.Duration
	AllowedOrigins []string
	DevMode        bool

	// TrustProxy controls whether X-Forwarded-For is honoured when deriving
	// the client IP for rate limiting and the localhost-only /metrics gate.
	// Enable ONLY when the server sits behind a reverse proxy that appends
	// to X-Forwarded-For (e.g. nginx proxy_add_x_forwarded_for) or sets it
	// to a single value, and the server port is not directly reachable by
	// clients — otherwise anyone can spoof their apparent IP.
	TrustProxy bool

	// MaxBodyBytes is the largest request body the server will accept. This
	// primarily protects `/tabs/*` endpoints from oversized payloads.
	MaxBodyBytes int64

	// RateLimit is the max requests per device per minute for authenticated
	// endpoints. Unauthenticated auth endpoints have their own fixed
	// per-IP/per-email limits in the API router.
	RateLimitPerMinute int

	// BootstrapEmail is the identity attached to the auto-generated invite
	// token printed at first boot (when the devices table is empty). Admins
	// can override this via the env var; falls back to "admin@localhost" so
	// a zero-config startup still works.
	BootstrapEmail string

	// RegistrationMode: "open" (default; any email can create an
	// account via magic link) or "invite" (only existing accounts and
	// admin-issued invites; magic/web login for a new email is a
	// silent no-op so account existence is not leaked).
	RegistrationMode string

	// MaxDevicesPerUser caps active devices per account (default 50).
	// Bounds disk/abuse from one account minting devices without limit.
	MaxDevicesPerUser int
}

// Load reads configuration from environment variables with sensible defaults
func Load() (*Config, error) {
	config := &Config{
		ServerAddress:      getEnv("SERVER_ADDRESS", ":8787"),
		DatabaseURL:        getEnv("DATABASE_URL", "./data/mysync.db"),
		Domain:             getEnv("DOMAIN", ""),
		SMTPHost:           getEnv("SMTP_HOST", ""),
		SMTPPort:           getEnvInt("SMTP_PORT", 587),
		SMTPUsername:       getEnv("SMTP_USERNAME", ""),
		SMTPPassword:       getEnv("SMTP_PASSWORD", ""),
		SMTPFrom:           getEnv("SMTP_FROM", "noreply@localhost"),
		SMTPTLS:            strings.ToLower(strings.TrimSpace(getEnv("SMTP_TLS", "auto"))),
		JWTSecret:          getEnv("JWT_SECRET", ""),
		QuotaLimitMB:       getEnvInt64("QUOTA_LIMIT_MB", 100),
		TokenTTL:           getEnvDuration("TOKEN_TTL", DefaultTokenTTL),
		AllowedOrigins:     getEnvSlice("ALLOWED_ORIGINS", []string{}),
		DevMode:            getEnvBool("DEV_MODE", false),
		TrustProxy:         getEnvBool("TRUST_PROXY", false),
		MaxBodyBytes:       getEnvInt64("MAX_BODY_BYTES", 2*1024*1024),
		RateLimitPerMinute: getEnvInt("RATE_LIMIT_PER_MINUTE", 120),
		BootstrapEmail:     strings.ToLower(strings.TrimSpace(getEnv("BOOTSTRAP_EMAIL", "admin@localhost"))),
		RegistrationMode:   strings.ToLower(strings.TrimSpace(getEnv("REGISTRATION_MODE", "open"))),
		MaxDevicesPerUser:  getEnvInt("MAX_DEVICES_PER_USER", 50),
	}

	if config.TokenTTL <= 0 {
		// A zero/negative TTL mints already-expired tokens and would put
		// every client into a heal loop. Treat it as a typo and fall back
		// to the default rather than crash-looping the deployment.
		log.Printf("WARNING: TOKEN_TTL=%v is not positive; using default %v", config.TokenTTL, DefaultTokenTTL)
		config.TokenTTL = DefaultTokenTTL
	}

	return config, nil
}

// Validate enforces security-critical invariants after loading. It must be
// called after Load() and before the server starts accepting traffic.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.JWTSecret) == "" {
		return fmt.Errorf("JWT_SECRET is required — set a strong secret (32+ characters recommended) via environment variable")
	}

	if len(c.JWTSecret) < 16 {
		return fmt.Errorf("JWT_SECRET must be at least 16 characters for adequate entropy")
	}
	for _, placeholder := range []string{
		"your-super-secret", "change-me", "changeme", "secret-secret",
	} {
		if strings.Contains(strings.ToLower(c.JWTSecret), placeholder) {
			return fmt.Errorf("JWT_SECRET is still the shipped placeholder; set a real random secret (32+ characters)")
		}
	}
	if c.RegistrationMode != "" && c.RegistrationMode != "open" &&
		c.RegistrationMode != "invite" {
		return fmt.Errorf("REGISTRATION_MODE must be 'open' or 'invite'")
	}
	switch c.SMTPTLS {
	case "", "auto", "starttls", "implicit", "none":
	default:
		return fmt.Errorf("SMTP_TLS must be 'auto', 'starttls', 'implicit' or 'none'")
	}
	if c.SMTPTLS == "none" && c.IsSMTPEnabled() {
		log.Printf("WARNING: SMTP_TLS=none; SMTP credentials and sign-in links will cross the network in plaintext. Use only on a trusted local network.")
	}
	if c.QuotaLimitMB < 0 || c.QuotaLimitMB > 1024*1024 {
		return fmt.Errorf("QUOTA_LIMIT_MB out of range")
	}
	if !c.DevMode && c.IsSMTPEnabled() && strings.TrimSpace(c.Domain) == "" {
		// Emailed credential links must never be built from the request
		// Host header, which an attacker can poison. The server still
		// starts (sync, pairing codes and invite tokens keep working),
		// but credential email fails closed with 503 until DOMAIN is
		// set to the public hostname.
		log.Printf("WARNING: SMTP is enabled but DOMAIN is unset; emailed sign-in links are refused (503) until DOMAIN is set to this server's public hostname.")
	}

	// Warn loudly below 32 chars but do not refuse to start: an existing
	// deployment with a shorter secret must keep running after upgrade.
	// Rotating the secret invalidates every paired device token, so this
	// is an operator decision, not something to force via a crash loop.
	if len(c.JWTSecret) < 32 {
		log.Printf("WARNING: JWT_SECRET is only %d characters; 32+ is strongly recommended. "+
			"Rotating it will unpair all devices, so plan the change.", len(c.JWTSecret))
	}

	if !c.DevMode {
		for _, origin := range c.AllowedOrigins {
			if strings.TrimSpace(origin) == "*" {
				// Do not refuse to start: an existing deployment may carry
				// ALLOWED_ORIGINS=* from before this check existed, and a
				// crash loop on upgrade helps nobody. The router ignores
				// the wildcard outside dev mode and falls back to
				// extension-origins-only; warn loudly so the operator
				// removes it.
				log.Printf("WARNING: ALLOWED_ORIGINS contains '*', which is ignored in production. " +
					"Only browser-extension origins (plus any exact origins listed) are allowed. " +
					"Remove '*' from ALLOWED_ORIGINS — leave it empty or list exact origins.")
			}
		}
	}

	return nil
}

// getEnv gets an environment variable with a default value
func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// getEnvInt gets an environment variable as int with a default value
func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// getEnvInt64 gets an environment variable as int64 with a default value
func getEnvInt64(key string, defaultValue int64) int64 {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// getEnvDuration gets an environment variable as duration with a default value
func getEnvDuration(key string, defaultValue time.Duration) time.Duration {
	if value := os.Getenv(key); value != "" {
		if parsed, err := time.ParseDuration(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// getEnvSlice gets an environment variable as a string slice with a default
// value. Values are split on commas and surrounding whitespace is trimmed so
// entries like "ALLOWED_ORIGINS=https://a.example.com, https://b.example.com"
// parse into two discrete origins.
func getEnvSlice(key string, defaultValue []string) []string {
	value := os.Getenv(key)
	if value == "" {
		return defaultValue
	}

	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		result = append(result, trimmed)
	}

	if len(result) == 0 {
		return defaultValue
	}
	return result
}

// getEnvBool gets an environment variable as bool with a default value
func getEnvBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

// IsSMTPEnabled returns true if SMTP configuration is available. The
// placeholder values shipped in .env.example count as NOT configured: a
// deployment that copied the example unedited must fail closed on
// magic-link (503, no token returned) rather than attempt to send with
// fake credentials.
func (c *Config) IsSMTPEnabled() bool {
	if c.SMTPHost == "" || c.SMTPUsername == "" || c.SMTPPassword == "" {
		return false
	}
	username := strings.ToLower(strings.TrimSpace(c.SMTPUsername))
	password := strings.ToLower(strings.TrimSpace(c.SMTPPassword))
	if username == "your-email@gmail.com" ||
		strings.Contains(username, "yourdomain") ||
		strings.Contains(password, "your-") ||
		strings.Contains(password, "placeholder") ||
		strings.Contains(password, "change-me") ||
		strings.Contains(password, "changeme") {
		return false
	}
	return true
}

// CredentialEmailConfigured reports whether credential-bearing email
// (device magic links and web sign-in links) may be sent: SMTP must be
// configured AND DOMAIN must name this server's public hostname, because
// the emailed link is built from DOMAIN. Without DOMAIN the only
// alternative would be the request Host header, which an attacker can
// poison to point a victim's sign-in link at a hostile host — so sending
// fails closed instead. DEV_MODE never reaches the email path (it signs
// in directly), so it does not relax this check.
func (c *Config) CredentialEmailConfigured() bool {
	return c.IsSMTPEnabled() && strings.TrimSpace(c.Domain) != ""
}
