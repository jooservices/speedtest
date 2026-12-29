package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jooservices/speedtest/internal/shared/config"
)

const (
	cliSender    = "ops-sender@example.com"
	cliRecipient = "oncall@example.net"
	cliUser      = "ops-user"
	cliPassword  = "hunter2-secret"
	cliInput     = `{"recipient":"oncall@example.net","password":"hunter2-secret"}`
	invalidLine  = `{"result":"invalid_config","ok":false,"starttls_negotiated":false}` + "\n"
)

// cliRelay serves one SMTP session on loopback; a non-empty rcpt replaces the RCPT reply.
func cliRelay(t *testing.T, rcpt string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = io.WriteString(conn, "220 relay.internal.example ready\r\n")
		reader := bufio.NewReader(conn)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			verb, _, _ := strings.Cut(strings.TrimSpace(line), " ")
			reply := cliRelayReply(verb, rcpt)
			if _, err := io.WriteString(conn, reply); err != nil || strings.EqualFold(verb, "QUIT") {
				return
			}
		}
	}()
	return listener.Addr().String()
}

// cliRelayReply picks the reply for one SMTP verb; a non-empty rcpt replaces the RCPT reply.
func cliRelayReply(verb, rcpt string) string {
	switch strings.ToUpper(verb) {
	case "EHLO":
		return "250-relay.internal.example\r\n250 AUTH PLAIN\r\n"
	case "AUTH":
		return "235 ok\r\n"
	case "RCPT":
		if rcpt != "" {
			return rcpt
		}
	case "QUIT":
		return "221 bye\r\n"
	}
	return "250 ok\r\n"
}

func cliConfig(addr string) func() (config.CenterConfig, error) {
	return func() (config.CenterConfig, error) {
		return config.CenterConfig{SMTPAddr: addr, SMTPFrom: cliSender, SMTPUser: cliUser}, nil
	}
}

func runPreflightCLI(t *testing.T, args []string, stdin string, load func() (config.CenterConfig, error)) (int, string) {
	t.Helper()
	var stdout bytes.Buffer
	code := runMailPreflight(t.Context(), args, strings.NewReader(stdin), &stdout, load)
	return code, stdout.String()
}

func TestAC1MailPreflightCLIAccepted(t *testing.T) {
	code, out := runPreflightCLI(t, nil, cliInput, cliConfig(cliRelay(t, "")))
	if code != 0 || out != `{"result":"envelope_accepted","ok":true,"starttls_negotiated":false}`+"\n" {
		t.Fatalf("code = %d, stdout = %q", code, out)
	}
}

func TestAC1MailPreflightCLISanitized(t *testing.T) {
	addr := cliRelay(t, "550 5.1.1 <oncall@example.net> unknown for ops-user hunter2-secret\r\n")
	code, out := runPreflightCLI(t, nil, cliInput, cliConfig(addr))
	if code != 1 || out != `{"result":"recipient_rejected","ok":false,"starttls_negotiated":false}`+"\n" {
		t.Fatalf("code = %d, stdout = %q", code, out)
	}
	for _, secret := range []string{cliSender, cliRecipient, cliUser, cliPassword, addr, "550", "5.1.1", "relay.internal.example"} {
		if strings.Contains(out, secret) {
			t.Fatal("stdout leaked a configured or untrusted value")
		}
	}
}

func TestAC1MailPreflightCLIInvalidInput(t *testing.T) {
	unused := cliConfig("127.0.0.1:1")
	failing := func() (config.CenterConfig, error) {
		return config.CenterConfig{}, errors.New("SMTP password hunter2-secret for ops-user")
	}
	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
		load  func() (config.CenterConfig, error)
	}{
		{"arguments", []string{"--to", cliRecipient}, cliInput, unused},
		{"empty input", nil, "", unused},
		{"malformed", nil, `{"recipient":`, unused},
		{"unknown field", nil, `{"recipient":"oncall@example.net","password":"x","user":"ops-user"}`, unused},
		{"trailing value", nil, cliInput + `{}`, unused},
		{"oversized", nil, `{"recipient":"oncall@example.net","password":"` + strings.Repeat("x", 5000) + `"}`, unused},
		{"missing recipient", nil, `{"password":"hunter2-secret"}`, unused},
		{"invalid recipient", nil, `{"recipient":"On Call <oncall@example.net>","password":"x"}`, unused},
		{"missing password with SMTP user", nil, `{"recipient":"oncall@example.net"}`, unused},
		{"config error", nil, cliInput, failing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, out := runPreflightCLI(t, tc.args, tc.stdin, tc.load); code != 1 || out != invalidLine {
				t.Fatalf("code = %d, stdout = %q", code, out)
			}
		})
	}
}

func TestAC1MailPreflightDispatchSkipsLogging(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := mainRun([]string{"mail-preflight", "unexpected"}, &stdout, &stderr); code != 1 || stdout.String() != invalidLine || stderr.Len() != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

// idlePipe returns a stdin pipe that never completes its JSON input; the writer is closed on cleanup.
func idlePipe(t *testing.T) (*io.PipeReader, *io.PipeWriter) {
	t.Helper()
	reader, writer := io.Pipe()
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})
	return reader, writer
}

// requirePipeClosed proves the command closed its end of the pipe. The probe write runs in a goroutine and is
// bounded by a timeout, so a reader that unexpectedly stays open fails the test instead of hanging the suite.
func requirePipeClosed(t *testing.T, writer *io.PipeWriter) {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		_, err := writer.Write([]byte("x"))
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("stdin pipe was not closed by the command: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = writer.Close() // releases the blocked probe goroutine
		t.Fatal("stdin pipe reader was still open")
	}
}

type preflightOutcome struct {
	code int
	out  string
}

func TestAC1MailPreflightCLIStdinCancel(t *testing.T) {
	reader, writer := idlePipe(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	load := func() (config.CenterConfig, error) {
		t.Error("configuration loaded after cancellation")
		return config.CenterConfig{}, nil
	}
	finished := make(chan preflightOutcome, 1)
	go func() {
		var stdout bytes.Buffer
		code := runMailPreflight(ctx, nil, reader, &stdout, load)
		finished <- preflightOutcome{code, stdout.String()}
	}()
	cancel()
	select {
	case got := <-finished:
		if got.code != 1 || got.out != invalidLine {
			t.Fatalf("code = %d, stdout = %q", got.code, got.out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mail-preflight did not return after cancellation with an idle stdin")
	}
	requirePipeClosed(t, writer)
}

// TestAC1MailPreflightCLIStdinDeadline shortens the deadline through the parent context; the 20-second constant
// can only be shortened by a parent, never extended.
func TestAC1MailPreflightCLIStdinDeadline(t *testing.T) {
	reader, writer := idlePipe(t)
	parent, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	load := func() (config.CenterConfig, error) {
		t.Error("configuration loaded after the deadline")
		return config.CenterConfig{}, nil
	}
	finished := make(chan preflightOutcome, 1)
	started := time.Now()
	go func() {
		var stdout bytes.Buffer
		code := runMailPreflight(parent, nil, reader, &stdout, load)
		finished <- preflightOutcome{code, stdout.String()}
	}()
	select {
	case got := <-finished:
		if got.code != 1 || got.out != invalidLine {
			t.Fatalf("code = %d, stdout = %q, elapsed = %s", got.code, got.out, time.Since(started))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mail-preflight ignored the shorter parent deadline with an idle stdin")
	}
	requirePipeClosed(t, writer)
}

func TestAC1MailPreflightCLICanceledSkipsConfig(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stdout bytes.Buffer
	load := func() (config.CenterConfig, error) {
		t.Error("configuration loaded after cancellation")
		return config.CenterConfig{}, nil
	}
	if code := runMailPreflight(ctx, nil, strings.NewReader(cliInput), &stdout, load); code != 1 || stdout.String() != invalidLine {
		t.Fatalf("code = %d, stdout = %q", code, stdout.String())
	}
}
