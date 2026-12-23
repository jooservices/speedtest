package notify

import (
	"bufio"
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// probeHangUp makes the relay close the connection instead of answering a command.
const probeHangUp = "hang-up"

// probeRelay serves one SMTP session on loopback and reports the command verbs it received.
func probeRelay(t *testing.T, replies map[string]string) (string, <-chan string) {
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
		seen <- probeExchange(conn, replies)
	}()
	return listener.Addr().String(), seen
}

func probeExchange(conn net.Conn, replies map[string]string) string {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	reply := func(key, fallback string) string {
		if r, ok := replies[key]; ok {
			return r
		}
		return fallback
	}
	var commands []string
	if _, err := io.WriteString(conn, reply("greeting", "220 fixture\r\n")); err != nil {
		return ""
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return strings.Join(commands, " ")
		}
		verb, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		verb = strings.ToUpper(verb)
		commands = append(commands, verb)
		answer := reply(verb, probeFallback(verb))
		if answer == probeHangUp {
			return strings.Join(commands, " ")
		}
		if _, err := io.WriteString(conn, answer); err != nil || verb == "QUIT" {
			return strings.Join(commands, " ")
		}
	}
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
