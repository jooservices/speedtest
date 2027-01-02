package notify

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// probeHangUp makes the relay close the connection instead of answering a command.
const (
	probeHangUp = "hang-up"
	probeSilent = "silent"
)

// probeRelay serves one SMTP session on loopback and reports the command verbs it received.
func probeRelay(t *testing.T, replies map[string]string) (string, <-chan string) {
	t.Helper()
	return probeRelayTLS(t, replies, nil)
}

func probeRelayTLS(t *testing.T, replies map[string]string, cert *tls.Certificate) (string, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	seen := make(chan string, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			seen <- ""
			return
		}
		seen <- probeExchange(conn, replies, cert, nil)
	}()
	return listener.Addr().String(), seen
}

func probeExchange(conn net.Conn, replies map[string]string, cert *tls.Certificate, onQuit func()) string {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if !writeProbeAnswer(conn, "greeting", probeReply("greeting", "220 fixture\r\n", replies)) {
		return ""
	}
	var commands []string
	reader := bufio.NewReader(conn)
	secure := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return strings.Join(commands, " ")
		}
		verb, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		verb = strings.ToUpper(verb)
		commands = append(commands, verb)
		if verb == "QUIT" && onQuit != nil {
			onQuit()
		}
		answer := probeCommandReply(verb, secure, replies)
		if !writeProbeAnswer(conn, verb, answer) {
			return strings.Join(commands, " ")
		}
		if verb == "STARTTLS" && strings.HasPrefix(answer, "220 ") {
			upgraded := upgradeProbeConn(conn, cert)
			if upgraded == nil {
				return strings.Join(commands, " ")
			}
			conn, reader, secure = upgraded, bufio.NewReader(upgraded), true
		}
	}
}

func probeReply(key, fallback string, replies map[string]string) string {
	if answer, ok := replies[key]; ok {
		return answer
	}
	return fallback
}

func probeCommandReply(verb string, secure bool, replies map[string]string) string {
	if secure && verb == "EHLO" {
		return probeReply("secure-EHLO", probeFallback(verb), replies)
	}
	return probeReply(verb, probeFallback(verb), replies)
}

func writeProbeAnswer(conn net.Conn, verb, answer string) bool {
	switch answer {
	case probeHangUp:
		return false
	case probeSilent:
		_, _ = io.Copy(io.Discard, conn)
		return false
	}
	_, err := io.WriteString(conn, answer)
	return err == nil && verb != "QUIT"
}

func upgradeProbeConn(conn net.Conn, cert *tls.Certificate) net.Conn {
	if cert == nil {
		return nil
	}
	upgraded := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12})
	if upgraded.Handshake() != nil {
		return nil
	}
	return upgraded
}

// probeFallback returns the default reply for an upper-cased verb when no override is set.
func probeFallback(verb string) string {
	switch verb {
	case "EHLO":
		return "250-fixture\r\n250 AUTH PLAIN\r\n"
	case "AUTH":
		return "235 ok\r\n"
	case "DATA":
		return "554 no data in a preflight\r\n"
	case "QUIT":
		return "221 bye\r\n"
	}
	return "250 ok\r\n"
}

func TestAC1MailPreflightClassification(t *testing.T) {
	const envelope = "EHLO MAIL RCPT RSET QUIT"
	for _, tc := range []struct {
		name, user, password string
		replies              map[string]string
		want, commands       string
	}{
		{name: "envelope accepted without DATA", want: "envelope_accepted", commands: envelope},
		{name: "authenticated envelope", user: "probe-user", password: "probe-secret", want: "envelope_accepted", commands: "EHLO AUTH MAIL RCPT RSET QUIT"},
		{name: "HELO fallback", replies: map[string]string{"EHLO": "502 no EHLO\r\n"}, want: "envelope_accepted", commands: "EHLO HELO MAIL RCPT RSET QUIT"},
		{name: "disconnected during greeting", replies: map[string]string{"greeting": probeHangUp}, want: "connection_failed"},
		{name: "disconnected during EHLO", replies: map[string]string{"EHLO": probeHangUp}, want: "connection_failed", commands: "EHLO"},
		{name: "disconnected during STARTTLS", replies: map[string]string{"EHLO": "250-fixture\r\n250 STARTTLS\r\n", "STARTTLS": probeHangUp}, want: "connection_failed", commands: "EHLO STARTTLS"},
		{name: "disconnected during AUTH", user: "probe-user", password: "probe-secret", replies: map[string]string{"AUTH": probeHangUp}, want: "connection_failed", commands: "EHLO AUTH"},
		{name: "greeting rejected", replies: map[string]string{"greeting": "554 no service\r\n"}, want: "smtp_greeting"},
		{name: "EHLO and HELO rejected", replies: map[string]string{"EHLO": "502 no EHLO\r\n", "HELO": "554 no HELO\r\n"}, want: "smtp_greeting", commands: "EHLO HELO"},
		{name: "STARTTLS rejected", replies: map[string]string{"EHLO": "250-fixture\r\n250 STARTTLS\r\n", "STARTTLS": "454 TLS unavailable\r\n"}, want: "tls_failed", commands: "EHLO STARTTLS"},
		{name: "authentication rejected", user: "probe-user", password: "probe-secret", replies: map[string]string{"AUTH": "535 bad credentials\r\n"}, want: "authentication_failed", commands: "EHLO AUTH * QUIT"},
		{name: "sender rejected", replies: map[string]string{"MAIL": "550 sender refused\r\n"}, want: "sender_rejected", commands: "EHLO MAIL RSET QUIT"},
		{name: "recipient rejected", replies: map[string]string{"RCPT": "550 recipient refused\r\n"}, want: "recipient_rejected", commands: envelope},
		{name: "closed before RSET reply", replies: map[string]string{"RSET": probeHangUp}, want: "connection_failed", commands: "EHLO MAIL RCPT RSET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, seen := probeRelay(t, tc.replies)
			tr := Transport{SMTPAddr: addr, SMTPFrom: "sender@example.com", SMTPUser: tc.user}
			got := tr.Preflight(t.Context(), "recipient@example.test", tc.password)
			want := PreflightResult{Result: tc.want, OK: tc.want == "envelope_accepted"}
			if got != want {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
			if commands := <-seen; commands != tc.commands {
				t.Fatalf("commands = %q, want %q", commands, tc.commands)
			}
		})
	}
}

func TestSMTPStageErrorText(t *testing.T) {
	for stage, text := range map[smtpStage]string{
		errConnection: "connection_failed",
		errGreeting:   "smtp_greeting",
		errTLS:        "tls_failed",
		errAuth:       "authentication_failed",
		errSender:     "sender_rejected",
		errRecipient:  "recipient_rejected",
	} {
		if stage.Error() != text {
			t.Fatalf("%q.Error() = %q, want %q", string(stage), stage.Error(), text)
		}
	}
}

func TestAC1MailPreflightMissingListener(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	tr := Transport{SMTPAddr: addr, SMTPFrom: "sender@example.com"}
	if got := tr.Preflight(t.Context(), "recipient@example.test", ""); got != (PreflightResult{Result: "connection_refused"}) {
		t.Fatalf("result = %+v", got)
	}
}

func TestAC1MailPreflightInvalidConfig(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tr           Transport
		to, password string
	}{
		{"display-name sender", Transport{SMTPAddr: "127.0.0.1:1", SMTPFrom: "Sender <sender@example.com>"}, "recipient@example.test", ""},
		{"injected recipient", Transport{SMTPAddr: "127.0.0.1:1", SMTPFrom: "sender@example.com"}, "recipient@example.test\r\nRCPT TO:<x@example.test>", ""},
		{"address without port", Transport{SMTPAddr: "relay.example.test", SMTPFrom: "sender@example.com"}, "recipient@example.test", ""},
		{"user without password", Transport{SMTPAddr: "127.0.0.1:1", SMTPFrom: "sender@example.com", SMTPUser: "probe-user"}, "recipient@example.test", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tr.Preflight(t.Context(), tc.to, tc.password); got != (PreflightResult{Result: "invalid_config"}) {
				t.Fatalf("result = %+v", got)
			}
		})
	}
}

func TestAC1MailPreflightCanceled(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tr := Transport{SMTPFrom: "sender@example.com"}
	if got := tr.preflightConn(ctx, client, "localhost", "recipient@example.test", ""); got != (PreflightResult{Result: "connection_failed"}) {
		t.Fatalf("canceled probe must not be healthy: %+v", got)
	}
}

// envJoost241RelayAddr carries the loopback relay address into the TLS subprocess; its presence selects the child branch.
const envJoost241RelayAddr = "JOOST241_TLS_RELAY_ADDR"

// receiveWithin waits for one value with an explicit upper bound so a hung session fails the test instead of the run.
func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish within the test bound", what)
	}
	var zero T
	return zero
}

func TestJOOST241PreflightSTARTTLSHandshakeFailure(t *testing.T) {
	addr, seen := probeRelayTLS(t, map[string]string{"EHLO": "250-fixture\r\n250 STARTTLS\r\n", "STARTTLS": "220 ready\r\n"}, nil)
	tr := Transport{SMTPAddr: addr, SMTPFrom: "sender@example.com"}
	got := tr.Preflight(t.Context(), "recipient@example.test", "")
	if want := (PreflightResult{Result: "tls_failed"}); got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
	if commands := receiveWithin(t, seen, "relay session"); commands != "EHLO STARTTLS" {
		t.Fatalf("commands = %q, want %q", commands, "EHLO STARTTLS")
	}
}

// probeBrokenTLSRelay accepts STARTTLS, reads a complete ClientHello record, then ends the
// handshake with either a TCP FIN or RST. Reading the record before closing keeps the
// EOF case distinct from a reset caused by unread client bytes.
func probeBrokenTLSRelay(t *testing.T, reset bool) (string, <-chan error) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	observed := make(chan error, 1)
	go func() {
		observed <- serveBrokenTLSRelay(listener, reset)
	}()
	return listener.Addr().String(), observed
}

func serveBrokenTLSRelay(listener net.Listener, reset bool) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	if err := acceptProbeSTARTTLS(conn, reader); err != nil {
		return err
	}
	if err := readProbeClientHello(reader); err != nil {
		return err
	}
	if reset {
		return conn.(*net.TCPConn).SetLinger(0)
	}
	return nil
}

func acceptProbeSTARTTLS(conn net.Conn, reader *bufio.Reader) error {
	if _, err := io.WriteString(conn, "220 fixture\r\n"); err != nil {
		return err
	}
	hello, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(hello, "EHLO ") {
		return fmt.Errorf("expected EHLO command")
	}
	if _, err := io.WriteString(conn, "250-fixture\r\n250 STARTTLS\r\n"); err != nil {
		return err
	}
	start, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	if start != "STARTTLS\r\n" {
		return fmt.Errorf("expected STARTTLS command")
	}
	_, err = io.WriteString(conn, "220 ready\r\n")
	return err
}

func readProbeClientHello(reader *bufio.Reader) error {
	var header [5]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return err
	}
	if header[0] != 22 { // TLS handshake record, not just an arbitrary client byte.
		return fmt.Errorf("expected a TLS handshake record")
	}
	length := int(header[3])<<8 | int(header[4])
	if length == 0 || length > 16*1024 {
		return fmt.Errorf("invalid TLS record length")
	}
	_, err := io.CopyN(io.Discard, reader, int64(length))
	return err
}

func TestAC1JOOST324AcceptedSTARTTLSHandshakeFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset bool
	}{
		{name: "EOF after ClientHello"},
		{name: "RST after ClientHello", reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, observed := probeBrokenTLSRelay(t, tc.reset)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			got := (&Transport{SMTPAddr: addr, SMTPFrom: "sender@example.com"}).Preflight(ctx, "recipient@example.test", "")
			if err := receiveWithin(t, observed, "accepted STARTTLS relay"); err != nil {
				t.Fatalf("relay failed to observe ClientHello: %v", err)
			}
			if want := (PreflightResult{Result: "tls_failed"}); got != want {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
		})
	}
}

type cappedDeadlineConn struct {
	net.Conn
	max time.Duration
}

func (conn cappedDeadlineConn) SetDeadline(deadline time.Time) error {
	if cap := time.Now().Add(conn.max); deadline.After(cap) {
		deadline = cap
	}
	return conn.Conn.SetDeadline(deadline)
}

func TestAC2JOOST324AcceptedSTARTTLSTimeout(t *testing.T) {
	client, relay := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = relay.Close()
	})
	observed := make(chan error, 1)
	release := make(chan struct{})
	defer close(release)
	go func() {
		reader := bufio.NewReader(relay)
		err := acceptProbeSTARTTLS(relay, reader)
		if err == nil {
			err = readProbeClientHello(reader)
		}
		observed <- err
		<-release // Keep the accepted connection silent until the client deadline expires.
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	got := (&Transport{SMTPFrom: "sender@example.com"}).preflightConn(ctx, cappedDeadlineConn{client, 500 * time.Millisecond}, "localhost", "recipient@example.test", "")
	if err := receiveWithin(t, observed, "accepted stalled STARTTLS relay"); err != nil {
		t.Fatalf("relay failed to observe ClientHello: %v", err)
	}
	if want := (PreflightResult{Result: "connection_failed"}); got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
}

// acceptedSTARTTLSPipe returns the client end of a pipe whose relay accepted STARTTLS (220) and read the whole
// ClientHello, then stays silent. The returned channel reports that point; the test cancels the context afterwards.
func acceptedSTARTTLSPipe(t *testing.T) (net.Conn, <-chan error) {
	t.Helper()
	client, relay := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = relay.Close()
	})
	observed := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(relay)
		err := acceptProbeSTARTTLS(relay, reader)
		if err == nil {
			err = readProbeClientHello(reader)
		}
		observed <- err
		_, _ = io.Copy(io.Discard, relay) // Stay silent until the pipe is closed.
	}()
	return client, observed
}

func TestAC2JOOST324AcceptedSTARTTLSCancellation(t *testing.T) {
	client, observed := acceptedSTARTTLSPipe(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan string, 1)
	go func() {
		tr := Transport{SMTPFrom: "sender@example.com"}
		done <- tr.preflightConn(ctx, client, "localhost", "recipient@example.test", "").Result
	}()
	if err := receiveWithin(t, observed, "accepted STARTTLS relay"); err != nil {
		t.Fatalf("relay failed to observe ClientHello: %v", err)
	}
	cancel()
	if got, want := receiveWithin(t, done, "canceled session"), "connection_failed"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

// serveClosedBeforeSTARTTLSReply reads the STARTTLS command and ends the connection (FIN or RST) without sending 220.
func serveClosedBeforeSTARTTLSReply(listener net.Listener, reset bool) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	if _, err := io.WriteString(conn, "220 fixture\r\n"); err != nil {
		return err
	}
	if _, err := reader.ReadString('\n'); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, "250-fixture\r\n250 STARTTLS\r\n"); err != nil {
		return err
	}
	if _, err := reader.ReadString('\n'); err != nil {
		return err
	}
	if reset {
		return conn.(*net.TCPConn).SetLinger(0)
	}
	return nil
}

func TestAC2JOOST324BeforeSTARTTLSAcceptanceDropIsConnectionFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset bool
	}{
		{name: "EOF before 220"},
		{name: "RST before 220", reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			observed := make(chan error, 1)
			go func() { observed <- serveClosedBeforeSTARTTLSReply(listener, tc.reset) }()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			got := (&Transport{SMTPAddr: listener.Addr().String(), SMTPFrom: "sender@example.com"}).Preflight(ctx, "recipient@example.test", "")
			if err := receiveWithin(t, observed, "pre-220 relay"); err != nil {
				t.Fatalf("relay failed to observe STARTTLS: %v", err)
			}
			if want := (PreflightResult{Result: "connection_failed"}); got != want {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
		})
	}
}

// Re-run the real client in a child to keep root-certificate test settings local to that process.
func TestJOOST241PreflightSTARTTLSTrustAndEnvelope(t *testing.T) {
	if addr := os.Getenv(envJoost241RelayAddr); addr != "" {
		verifyPreflightTLSChild(t, addr)
		return
	}
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	cert := server.TLS.Certificates[0]
	roots := t.TempDir()
	certFile := filepath.Join(roots, "relay-cert.pem")
	emptyFile := filepath.Join(roots, "empty.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	emptyDir := t.TempDir()
	for _, tt := range []struct {
		name, result, roots, mail, auth, secureHello, transcript string
		negotiated                                               bool
	}{
		{name: "untrusted handshake", result: "tls_failed", roots: emptyFile, transcript: "EHLO STARTTLS"},
		{name: "trusted handshake with refused encrypted EHLO", result: "tls_failed", roots: certFile, secureHello: "550 secure EHLO refused\r\n", transcript: "EHLO STARTTLS EHLO", negotiated: true},
		{name: "sender refused", result: "sender_rejected", roots: certFile, mail: "550 sender refused\r\n", transcript: "EHLO STARTTLS EHLO MAIL RSET QUIT", negotiated: true},
		{name: "trusted handshake with AUTH refused", result: "authentication_failed", roots: certFile, auth: "535 authentication refused\r\n", transcript: "EHLO STARTTLS EHLO AUTH * QUIT", negotiated: true},
		{name: "envelope accepted", result: "envelope_accepted", roots: certFile, transcript: "EHLO STARTTLS EHLO MAIL RCPT RSET QUIT", negotiated: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			replies := map[string]string{"EHLO": "250-fixture\r\n250 STARTTLS\r\n", "STARTTLS": "220 ready\r\n"}
			if tt.mail != "" {
				replies["MAIL"] = tt.mail
			}
			if tt.secureHello != "" {
				replies["secure-EHLO"] = tt.secureHello
			}
			password := ""
			if tt.auth != "" {
				replies["AUTH"] = tt.auth
				password = "fixture-password"
			}
			addr, seen := probeRelayTLS(t, replies, &cert)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestJOOST241PreflightSTARTTLSTrustAndEnvelope$", "-test.count=1")
			cmd.Env = []string{"SSL_CERT_FILE=" + tt.roots, "SSL_CERT_DIR=" + emptyDir, envJoost241RelayAddr + "=" + addr, "JOOST241_TLS_EXPECT=" + tt.result, "JOOST241_TLS_STARTTLS=" + strconv.FormatBool(tt.negotiated), "JOOST241_TLS_PASSWORD=" + password}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child preflight failed: %v\n%s", err, out)
			}
			if commands := receiveWithin(t, seen, "relay session"); commands != tt.transcript {
				t.Fatalf("commands = %q, want %q", commands, tt.transcript)
			}
		})
	}
}

func verifyPreflightTLSChild(t *testing.T, addr string) {
	t.Helper()
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		t.Fatal("SMTP TLS fixture must be on IPv4 loopback")
	}
	result := os.Getenv("JOOST241_TLS_EXPECT")
	want := PreflightResult{Result: result, OK: result == "envelope_accepted", STARTTLS: os.Getenv("JOOST241_TLS_STARTTLS") == "true"}
	password := os.Getenv("JOOST241_TLS_PASSWORD")
	tr := Transport{SMTPAddr: addr, SMTPFrom: "sender@example.com"}
	if password != "" {
		tr.SMTPUser = "fixture-user"
	}
	if got := tr.Preflight(t.Context(), "recipient@example.test", password); got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
}

func TestAC2JOOST241PreflightStageDeadlines(t *testing.T) {
	for _, tt := range []struct {
		name, user, password, transcript string
		replies                          map[string]string
	}{
		{"EHLO", "", "", "EHLO", map[string]string{"EHLO": probeSilent}},
		{"STARTTLS", "", "", "EHLO STARTTLS", map[string]string{"EHLO": "250-fixture\r\n250 STARTTLS\r\n", "STARTTLS": probeSilent}},
		{"AUTH", "fixture", "fixture", "EHLO AUTH", map[string]string{"AUTH": probeSilent}},
		{"MAIL", "", "", "EHLO MAIL", map[string]string{"MAIL": probeSilent}},
		{"RCPT", "", "", "EHLO MAIL RCPT", map[string]string{"RCPT": probeSilent}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr, seen := probeRelay(t, tt.replies)
			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			tr := Transport{SMTPAddr: addr, SMTPFrom: "sender@example.com", SMTPUser: tt.user}
			want := PreflightResult{Result: "connection_failed"}
			if got := tr.Preflight(ctx, "recipient@example.test", tt.password); got != want {
				t.Fatalf("result = %+v, want %+v", got, want)
			}
			if commands := receiveWithin(t, seen, "deadline relay session"); commands != tt.transcript {
				t.Fatalf("commands = %q, want %q", commands, tt.transcript)
			}
		})
	}
}

func TestJOOST241PreflightSilentRelayHitsDeadline(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan PreflightResult, 1)
	go func() {
		tr := Transport{SMTPFrom: "sender@example.com"}
		done <- tr.preflightConn(ctx, client, "localhost", "recipient@example.test", "")
	}()
	got := receiveWithin(t, done, "preflight against a silent relay")
	if want := (PreflightResult{Result: "connection_failed"}); got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
	deadline, _ := ctx.Deadline()
	if time.Now().Before(deadline) {
		t.Fatal("preflight returned before the deadline expired")
	}
}

func TestAC2JOOST241PreflightCancelAfterEHLO(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	ehlo := make(chan string, 1)
	go func() {
		if _, err := io.WriteString(server, "220 fixture\r\n"); err != nil {
			ehlo <- ""
			return
		}
		line, _ := bufio.NewReader(server).ReadString('\n')
		ehlo <- strings.TrimSpace(line)
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan PreflightResult, 1)
	go func() {
		tr := Transport{SMTPFrom: "sender@example.com"}
		done <- tr.preflightConn(ctx, client, "localhost", "recipient@example.test", "")
	}()
	if line := receiveWithin(t, ehlo, "EHLO from the probe"); !strings.HasPrefix(strings.ToUpper(line), "EHLO") {
		t.Fatalf("first command = %q, want EHLO", line)
	}
	cancel()
	got := receiveWithin(t, done, "canceled preflight")
	if want := (PreflightResult{Result: "connection_failed"}); got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
}

func TestJOOST241PreflightQuitStallKeepsEnvelopeRefusal(t *testing.T) {
	for _, tc := range []struct{ name, mail, rcpt, want, commands string }{
		{"sender refused", "550 sender refused\r\n", "250 ok\r\n", "sender_rejected", "EHLO MAIL RSET QUIT"},
		{"recipient refused", "250 ok\r\n", "550 recipient refused\r\n", "recipient_rejected", "EHLO MAIL RCPT RSET QUIT"},
		{"accepted envelope", "250 ok\r\n", "250 ok\r\n", "connection_failed", "EHLO MAIL RCPT RSET QUIT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			commands := make(chan string, 1)
			go func() {
				replies := map[string]string{"MAIL": tc.mail, "RCPT": tc.rcpt, "QUIT": probeSilent}
				commands <- probeExchange(server, replies, nil, cancel)
			}()
			tr := Transport{SMTPFrom: "sender@example.com"}
			got := tr.preflightConn(ctx, client, "localhost", "recipient@example.test", "")
			if want := (PreflightResult{Result: tc.want}); got != want {
				t.Errorf("result = %+v, want %+v", got, want)
			}
			if seen := receiveWithin(t, commands, "relay session"); seen != tc.commands {
				t.Fatalf("commands = %q, want %q", seen, tc.commands)
			}
		})
	}
}
