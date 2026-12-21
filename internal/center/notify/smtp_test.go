package notify

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/center/settings"
)

type smtpReceipts struct {
	sessions, accepted, rejectedQuit int
	body                             string
}

// smtpRelay accepts every retry until finish closes the listener and joins the fixture.
func smtpRelay(t *testing.T, fail string) (*Transport, func() smtpReceipts) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan smtpReceipts, 1)
	go func() {
		var r smtpReceipts
		for {
			conn, err := listener.Accept()
			if err != nil {
				done <- r
				return
			}
			r.exchange(conn, fail)
		}
	}()
	finish := sync.OnceValue(func() smtpReceipts {
		_ = listener.Close()
		return <-done
	})
	t.Cleanup(func() { finish() })
	return &Transport{SMTPAddr: listener.Addr().String(), SMTPFrom: "sender@example.com"}, finish
}

func (r *smtpReceipts) exchange(conn net.Conn, fail string) {
	r.sessions++
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if fail == "greeting" {
		_, _ = io.WriteString(conn, "500 unavailable\r\n")
		return
	}
	_, _ = io.WriteString(conn, "220 fixture\r\n")
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if _, err = io.WriteString(conn, smtpReply(command, fail)); err != nil {
			return
		}
		switch command {
		case "QUIT":
			if fail == "quit" {
				r.rejectedQuit++
			}
			return
		case "DATA":
			if fail == "data" || !r.receive(conn, reader, fail) {
				return
			}
		}
	}
}

// receive returns whether the relay should wait for QUIT.
func (r *smtpReceipts) receive(conn net.Conn, reader *bufio.Reader, fail string) bool {
	if fail == "write" {
		return false
	}
	var body strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return false
		}
		if line == ".\r\n" {
			break
		}
		body.WriteString(line)
	}
	r.body = body.String()
	switch fail {
	case "drop-before":
		return false
	case "body":
		_, _ = io.WriteString(conn, "500 body failed\r\n")
		return false
	default:
		if _, err := io.WriteString(conn, "250 accepted\r\n"); err == nil {
			r.accepted++
		}
	}
	return fail != "drop-after"
}

func smtpReply(command, fail string) string {
	switch command {
	case "EHLO":
		if fail == "tls" {
			return "250-fixture\r\n250 STARTTLS\r\n"
		}
		return "250-fixture\r\n250 AUTH PLAIN\r\n"
	case "AUTH", "STARTTLS":
		return "500 rejected\r\n"
	case "MAIL", "RCPT", "DATA", "QUIT":
		if strings.EqualFold(command, fail) {
			return "500 rejected\r\n"
		}
		if command == "DATA" {
			return "354 send\r\n"
		}
		if command == "QUIT" {
			return "221 bye\r\n"
		}
	}
	return "250 ok\r\n"
}

// pipeSMTP substitutes only the dialed connection for the in-memory scenarios.
type pipeSMTP struct {
	conn net.Conn
}

func (p pipeSMTP) Send(ctx context.Context, _, to, password, message string) error {
	tr := Transport{SMTPFrom: "sender@example.com"}
	return tr.sendSMTP(ctx, p.conn, "localhost", to, password, message)
}

func newSMTPPipe(t *testing.T, scenario string) (net.Conn, <-chan smtpReceipts) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	done := make(chan smtpReceipts, 1)
	go func() {
		var r smtpReceipts
		r.exchange(server, scenario)
		done <- r
	}()
	return client, done
}

func smtpPreferences() preferenceStub {
	var view settings.Settings
	view.Notify.Email = settings.ChannelConfig{On: true, To: "recipient@example.test"}
	return preferenceStub{view: view}
}

func TestAC1AC2SMTPAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		scenario               string
		accepted, rejectedQuit int
	}{
		{"success", 1, 0},
		{"quit", 1, 1},
		{"drop-after", 1, 0},
		{"body", 0, 0},
		{"drop-before", 0, 0},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			client, done := newSMTPPipe(t, tc.scenario)
			now := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
			worker := Store{Settings: smtpPreferences(), Sender: pipeSMTP{client}}
			delivery := Delivery{Channel: "email", Status: "pending", CreatedAt: now}
			o := worker.attemptOutcome(t.Context(), nil, delivery, now, now.Add(24*time.Hour))
			relay := <-done
			t.Logf("accepted=%d quit_rejected=%d status=%s attempts=%d delay=%s", relay.accepted, relay.rejectedQuit, o.status, o.attempts, o.next.Sub(now))
			if !strings.Contains(relay.body, "Test notification") || relay.accepted != tc.accepted || relay.rejectedQuit != tc.rejectedQuit {
				t.Fatal("unexpected SMTP exchange")
			}
			if o.attempts != 1 || o.last == nil || !o.last.Equal(now) {
				t.Fatal("unexpected attempt count or time")
			}
			checkSMTPOutcome(t, o, now, tc.accepted == 1)
			checkSMTPLog(t, delivery, o, tc.accepted == 1)
		})
	}
}

func checkSMTPOutcome(t *testing.T, o settleOutcome, now time.Time, accepted bool) {
	t.Helper()
	if accepted {
		if o.status != "sent" || o.attemptErr != nil || o.safeError != nil || !o.next.Equal(now) {
			t.Error("relay acceptance must finish the delivery")
		}
		return
	}
	if o.status != "pending" || !errors.Is(o.attemptErr, ErrSend) || !o.next.Equal(now.Add(time.Minute)) {
		t.Error("unconfirmed DATA must retain the first retry")
	}
}

func TestAC2SMTPCancelAndDeadline(t *testing.T) {
	client, server := net.Pipe()
	defer func() { _ = client.Close() }()
	defer func() { _ = server.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	sender := pipeSMTP{client}
	done := make(chan error, 1)
	go func() {
		done <- sender.Send(ctx, "email", "recipient@example.invalid", "", "test")
	}()
	// A partial greeting synchronizes with the client's read before cancellation.
	if err := server.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(server, "2"); err != nil {
		t.Fatal("SMTP client did not read the greeting")
	}
	cancel()
	select {
	case err := <-done:
		checkSMTPFailure(t, err, "smtp_greeting")
	case <-time.After(time.Second):
		t.Fatal("cancellation did not close the SMTP connection")
	}
	// The canceled connection is closed, so a new deadline cannot be set.
	err := sender.Send(t.Context(), "email", "recipient@example.invalid", "", "test")
	checkSMTPFailure(t, err, "smtp_connect")
}

func TestAC2SMTPBodyWriteFailure(t *testing.T) {
	client, done := newSMTPPipe(t, "write")
	// Exceed the SMTP writer buffer so a disconnect after 354 fails during Write.
	err := (pipeSMTP{client}).Send(t.Context(), "email", "recipient@example.invalid", "", strings.Repeat("marker", 2048))
	checkSMTPFailure(t, err, "smtp_body")
	if relay := <-done; relay.sessions != 1 || relay.body != "" || relay.accepted != 0 {
		t.Fatal("unexpected SMTP body or acceptance")
	}
}

func checkSMTPLog(t *testing.T, d Delivery, o settleOutcome, accepted bool) {
	t.Helper()
	var logs bytes.Buffer
	worker := Store{Logger: deliveryLogger(&logs)}
	worker.logDelivery(t.Context(), d, o, true)
	if accepted {
		if logs.Len() != 0 {
			t.Error("accepted SMTP delivery generated a warning")
		}
		return
	}
	checkDeliveryLog(t, &logs, map[string]any{
		"level": "WARN", "channel": "email", "error": "smtp_body", "attempt": float64(1),
		"status": "pending", "next_attempt_at": o.next.Format(time.RFC3339),
	})
}
