// Package mailer provides outbound email delivery for authentication flows.
//
// The mailer is intentionally small: the server only ever needs to deliver a
// short magic-link email and a pairing code fallback. Self-hosters usually
// provide SMTP credentials for a transactional account (Gmail, Mailgun,
// SES-SMTP, etc.).  If no SMTP host is configured the server falls back to
// returning the token in the API response (see auth_handlers.go).
package mailer

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"mysync-server/internal/config"
)

// Timeouts bound a hung or hostile SMTP server: dialing gets
// smtpDialTimeout, the whole conversation smtpTotalTimeout.
const (
	smtpDialTimeout  = 15 * time.Second
	smtpTotalTimeout = 30 * time.Second
)

// Mailer sends authentication-related emails via SMTP.
type Mailer struct {
	host     string
	port     int
	username string
	password string
	from     string
	// tlsMode is config.SMTPTLS: auto, starttls, implicit or none.
	tlsMode string
	appName string

	// tlsConfigOverride replaces the default TLS config in tests
	// (self-signed fake servers); nil in production.
	tlsConfigOverride *tls.Config
}

// New creates a Mailer using the server config. If SMTP is not configured
// the returned mailer is still usable but `SendMagicLink` will return an
// error; callers should branch on `cfg.IsSMTPEnabled()` first.
func New(cfg *config.Config) *Mailer {
	return &Mailer{
		host:     cfg.SMTPHost,
		port:     cfg.SMTPPort,
		username: cfg.SMTPUsername,
		password: cfg.SMTPPassword,
		from:     cfg.SMTPFrom,
		tlsMode:  strings.ToLower(strings.TrimSpace(cfg.SMTPTLS)),
		appName:  "MySync",
	}
}

// SendMagicLink delivers a magic-link activation email. The `link` argument is
// a fully-formed URL the recipient can open in a browser; `token` is included
// as plain text so users can paste it into the extension options if their
// email client strips HTML links.
func (m *Mailer) SendMagicLink(to, link, token string) error {
	if m.host == "" {
		return fmt.Errorf("smtp not configured")
	}

	subject := m.appName + ": your sign-in link"
	body := strings.Join([]string{
		"Hi there,",
		"",
		"Click the link below to activate your device:",
		link,
		"",
		"Or, if you prefer, paste this code into the extension:",
		token,
		"",
		"This link/code expires in 15 minutes. If you didn't request it, you can ignore this email.",
		"",
		"— " + m.appName,
	}, "\r\n")

	return m.send(to, subject, body)
}

// SendWebLoginLink delivers the account-page sign-in email. This link
// opens a web session only; it cannot pair a device, and the copy says
// so, because the same inbox also receives device magic links.
func (m *Mailer) SendWebLoginLink(to, link string) error {
	if m.host == "" {
		return fmt.Errorf("smtp not configured")
	}
	subject := m.appName + ": sign in to your account"
	body := strings.Join([]string{
		"Hi there,",
		"",
		"Click the link below to sign in to your MySync account page,",
		"where you can see your devices and clean up duplicate bookmarks:",
		link,
		"",
		"This link expires in 15 minutes and can be used once. It signs",
		"you in on the web only — it does not pair a browser. If you",
		"didn't request it, you can ignore this email.",
		"",
		"— " + m.appName,
	}, "\r\n")
	return m.send(to, subject, body)
}

// send delivers one message honouring the configured TLS mode:
//
//   - auto: STARTTLS when the server advertises it (the old
//     smtp.SendMail behaviour). PlainAuth still refuses to send
//     credentials over a plaintext connection to a non-localhost
//     server, so auto never leaks them silently.
//   - starttls: require the upgrade; fail if not advertised.
//   - implicit: TLS from the first byte (port-465 style), for
//     providers that offer no STARTTLS.
//   - none: plaintext, explicit operator opt-in; credentials are
//     sent unencrypted (config validation warns at startup).
//
// Certificates are verified against the SMTP hostname in every TLS
// mode.
func (m *Mailer) send(to, subject, body string) error {
	mode := m.tlsMode
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "starttls", "implicit", "none":
	default:
		return fmt.Errorf("invalid SMTP_TLS mode %q", m.tlsMode)
	}

	msg := m.buildMessage(to, subject, body)
	addr := net.JoinHostPort(m.host, strconv.Itoa(m.port))
	dialer := &net.Dialer{Timeout: smtpDialTimeout}

	var conn net.Conn
	var err error
	if mode == "implicit" {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, m.tlsConfig())
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(smtpTotalTimeout))

	client, err := smtp.NewClient(conn, m.host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp greeting: %w", err)
	}
	defer client.Close()

	if mode == "starttls" || mode == "auto" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(m.tlsConfig()); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		} else if mode == "starttls" {
			return fmt.Errorf("smtp server %s does not advertise STARTTLS but SMTP_TLS=starttls requires it", addr)
		}
	}

	if m.username != "" {
		if ok, _ := client.Extension("AUTH"); ok {
			var auth smtp.Auth
			if mode == "none" {
				// Explicit plaintext opt-in: smtp.PlainAuth would
				// refuse a non-localhost server, which is exactly
				// what the operator asked to allow.
				auth = plainAuth{username: m.username, password: m.password}
			} else {
				auth = smtp.PlainAuth("", m.username, m.password, m.host)
			}
			if err := client.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}

	if err := client.Mail(m.from); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("smtp rcpt: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp data close: %w", err)
	}
	return client.Quit()
}

func (m *Mailer) tlsConfig() *tls.Config {
	if m.tlsConfigOverride != nil {
		return m.tlsConfigOverride
	}
	return &tls.Config{
		ServerName: m.host,
		MinVersion: tls.VersionTLS12,
	}
}

// plainAuth is PLAIN authentication without smtp.PlainAuth's
// transport check, used only when the operator explicitly set
// SMTP_TLS=none.
type plainAuth struct {
	username string
	password string
}

func (a plainAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, fmt.Errorf("unexpected server challenge")
	}
	return nil, nil
}

func (m *Mailer) buildMessage(to, subject, body string) []byte {
	headers := []string{
		"From: " + m.from,
		"To: " + to,
		"Subject: " + subject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
	}
	return []byte(strings.Join(headers, "\r\n") + "\r\n\r\n" + body)
}
