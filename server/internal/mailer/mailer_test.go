package mailer

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTP is a minimal one-connection SMTP server for TLS-mode tests.
type fakeSMTP struct {
	advertiseStartTLS bool
	cert              *tls.Certificate
	authFail          bool

	mu       sync.Mutex
	commands []string
	authUser string
	data     string
	sawTLS   bool
}

func (f *fakeSMTP) record(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, line)
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, isTLS := conn.(*tls.Conn); isTLS {
		f.mu.Lock()
		f.sawTLS = true
		f.mu.Unlock()
	}
	r := bufio.NewReader(conn)
	fmt.Fprintf(conn, "220 fake.example ESMTP\r\n")
	inTLS := false
	if _, ok := conn.(*tls.Conn); ok {
		inTLS = true
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		f.record(line)
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			fmt.Fprintf(conn, "250-fake.example\r\n")
			if f.advertiseStartTLS && !inTLS {
				fmt.Fprintf(conn, "250-STARTTLS\r\n")
			}
			fmt.Fprintf(conn, "250 AUTH PLAIN\r\n")
		case upper == "STARTTLS":
			fmt.Fprintf(conn, "220 Ready to start TLS\r\n")
			tlsConn := tls.Server(conn, &tls.Config{
				Certificates: []tls.Certificate{*f.cert},
				MinVersion:   tls.VersionTLS12,
			})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			inTLS = true
			f.mu.Lock()
			f.sawTLS = true
			f.mu.Unlock()
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			parts := strings.Fields(line)
			if len(parts) == 3 {
				if decoded, err := base64.StdEncoding.DecodeString(parts[2]); err == nil {
					fields := strings.Split(string(decoded), "\x00")
					if len(fields) == 3 {
						f.mu.Lock()
						f.authUser = fields[1]
						f.mu.Unlock()
					}
				}
			}
			if f.authFail {
				fmt.Fprintf(conn, "535 Authentication failed\r\n")
			} else {
				fmt.Fprintf(conn, "235 Authentication successful\r\n")
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			fmt.Fprintf(conn, "250 OK\r\n")
		case strings.HasPrefix(upper, "RCPT TO:"):
			fmt.Fprintf(conn, "250 OK\r\n")
		case upper == "DATA":
			fmt.Fprintf(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
			var body strings.Builder
			for {
				dl, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimRight(dl, "\r\n") == "." {
					break
				}
				body.WriteString(dl)
			}
			f.mu.Lock()
			f.data = body.String()
			f.mu.Unlock()
			fmt.Fprintf(conn, "250 Queued\r\n")
		case upper == "QUIT":
			fmt.Fprintf(conn, "221 Bye\r\n")
			return
		default:
			fmt.Fprintf(conn, "250 OK\r\n")
		}
	}
}

func testCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func startFake(t *testing.T, f *fakeSMTP, implicit bool) (*Mailer, *fakeSMTP) {
	t.Helper()
	var ln net.Listener
	var err error
	if implicit {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
			Certificates: []tls.Certificate{*f.cert},
			MinVersion:   tls.VersionTLS12,
		})
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			f.serve(conn)
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	m := &Mailer{
		host:     "127.0.0.1",
		port:     port,
		username: "relay@example.com",
		password: "secret",
		from:     "noreply@example.com",
		appName:  "MySync",
		// Fake server cert is self-signed; production verifies.
		tlsConfigOverride: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test only
	}
	return m, f
}

func TestSendNoneMode(t *testing.T) {
	m, f := startFake(t, &fakeSMTP{}, false)
	m.tlsMode = "none"
	if err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok"); err != nil {
		t.Fatalf("none mode send: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.authUser != "relay@example.com" {
		t.Errorf("auth user = %q", f.authUser)
	}
	if !strings.Contains(f.data, "https://example.com/link") {
		t.Errorf("data missing link: %q", f.data)
	}
	if f.sawTLS {
		t.Error("none mode must not use TLS")
	}
}

func TestSendStartTLSRequiredButNotAdvertised(t *testing.T) {
	m, f := startFake(t, &fakeSMTP{advertiseStartTLS: false}, false)
	m.tlsMode = "starttls"
	err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok")
	if err == nil || !strings.Contains(err.Error(), "does not advertise STARTTLS") {
		t.Fatalf("want STARTTLS-not-advertised error, got %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cmd := range f.commands {
		if strings.HasPrefix(strings.ToUpper(cmd), "AUTH") {
			t.Error("credentials must not be sent when required STARTTLS is unavailable")
		}
	}
}

func TestSendStartTLSUpgrade(t *testing.T) {
	cert := testCertificate(t)
	m, f := startFake(t, &fakeSMTP{advertiseStartTLS: true, cert: &cert}, false)
	m.tlsMode = "starttls"
	if err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok"); err != nil {
		t.Fatalf("starttls send: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.sawTLS {
		t.Error("connection was not upgraded to TLS")
	}
	if f.authUser != "relay@example.com" {
		t.Errorf("auth user = %q", f.authUser)
	}
}

func TestSendAutoUpgradesWhenAdvertised(t *testing.T) {
	cert := testCertificate(t)
	m, f := startFake(t, &fakeSMTP{advertiseStartTLS: true, cert: &cert}, false)
	m.tlsMode = "auto"
	if err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok"); err != nil {
		t.Fatalf("auto send: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.sawTLS {
		t.Error("auto mode should upgrade when STARTTLS is advertised")
	}
}

func TestSendImplicitTLS(t *testing.T) {
	cert := testCertificate(t)
	m, f := startFake(t, &fakeSMTP{cert: &cert}, true)
	m.tlsMode = "implicit"
	if err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok"); err != nil {
		t.Fatalf("implicit send: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.sawTLS {
		t.Error("implicit mode must speak TLS from the first byte")
	}
	if !strings.Contains(f.data, "tok") {
		t.Errorf("data missing token: %q", f.data)
	}
}

func TestSendImplicitVerifiesCertificateByDefault(t *testing.T) {
	cert := testCertificate(t)
	m, _ := startFake(t, &fakeSMTP{cert: &cert}, true)
	m.tlsMode = "implicit"
	m.tlsConfigOverride = nil // production verification against host
	err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok")
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("want certificate verification error, got %v", err)
	}
}

func TestSendAuthFailure(t *testing.T) {
	m, _ := startFake(t, &fakeSMTP{authFail: true}, false)
	m.tlsMode = "none"
	err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok")
	if err == nil || !strings.Contains(err.Error(), "smtp auth") {
		t.Fatalf("want auth error, got %v", err)
	}
}

func TestSendInvalidMode(t *testing.T) {
	m := &Mailer{host: "127.0.0.1", port: 587, tlsMode: "sometimes"}
	if err := m.SendMagicLink("user@example.com", "https://example.com/link", "tok"); err == nil {
		t.Fatal("invalid mode should error")
	}
}

// plainAuth (SMTP_TLS=none) must not apply smtp.PlainAuth's transport
// check: the operator explicitly opted into plaintext.
func TestPlainAuthAllowsPlaintextRemote(t *testing.T) {
	auth := plainAuth{username: "u", password: "p"}
	proto, resp, err := auth.Start(&smtp.ServerInfo{Name: "mail.example.com", TLS: false})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if proto != "PLAIN" || string(resp) != "\x00u\x00p" {
		t.Errorf("proto=%q resp=%q", proto, resp)
	}
}
