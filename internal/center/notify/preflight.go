package notify

import (
	"context"
	"errors"
	"io"
	"net"
	"net/smtp"
	"net/textproto"
	"syscall"
	"time"
)

// smtpStage names the SMTP step that failed. Its text is a fixed classification and never carries a server reply.
type smtpStage string

func (e smtpStage) Error() string { return string(e) }

const (
	errConnection smtpStage = "connection_failed"
	errGreeting   smtpStage = "smtp_greeting"
	errTLS        smtpStage = "tls_failed"
	errAuth       smtpStage = "authentication_failed"
	errSender     smtpStage = "sender_rejected"
	errRecipient  smtpStage = "recipient_rejected"
)

// preflightTimeout bounds the dial and the session; withSMTP caps the session itself at 10 seconds.
const preflightTimeout = 15 * time.Second

// PreflightResult is the complete, sanitized outcome of a preflight. Only envelope_accepted is OK. STARTTLS reports
// whether the TLS handshake completed in this session, also when a later step failed.
type PreflightResult struct {
	Result   string `json:"result"`
	OK       bool   `json:"ok"`
	STARTTLS bool   `json:"starttls_negotiated"`
}

// Preflight checks the SMTP path used by email delivery without sending a message: it dials, runs the shared
// handshake (STARTTLS and AUTH policy), issues MAIL and RCPT for the explicit recipient, then RSET and QUIT. DATA is
// never sent.
func (s *Transport) Preflight(ctx context.Context, to, password string) PreflightResult {
	host, ok := s.smtpTarget(to)
	if !ok || (s.SMTPUser != "" && password == "") {
		return PreflightResult{Result: "invalid_config"}
	}
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", s.SMTPAddr)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, syscall.ECONNREFUSED) {
			return PreflightResult{Result: "connection_refused"}
		}
		return PreflightResult{Result: string(errConnection)}
	}
	defer func() { _ = conn.Close() }()
	return s.preflightConn(ctx, conn, host, to, password)
}

func (s *Transport) preflightConn(ctx context.Context, conn net.Conn, host, to, password string) PreflightResult {
	negotiated, _, err := s.withSMTP(ctx, conn, host, password, func(client *smtp.Client) error {
		probeErr := probeEnvelope(client, s.SMTPFrom, to)
		_ = client.Quit()
		return probeErr
	})
	var stage smtpStage
	if err != nil && !errors.As(err, &stage) {
		stage = errConnection
	}
	// Cleanup can outlast the deadline after the relay has already refused the envelope.
	// Keep that observed refusal, but never report success after cancellation.
	if ctx.Err() != nil && stage != errSender && stage != errRecipient {
		stage = errConnection
	}
	if stage != "" {
		return PreflightResult{Result: string(stage), STARTTLS: negotiated}
	}
	return PreflightResult{Result: "envelope_accepted", OK: true, STARTTLS: negotiated}
}

// sessionStage separates a dropped or timed-out connection from an SMTP or TLS stage failure.
func sessionStage(err error, stage smtpStage) smtpStage {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return errConnection
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return errConnection
	}
	return stage
}

// probeEnvelope exercises MAIL and RCPT and always resets the transaction. A reply code is a rejection; anything else
// is a broken connection.
func probeEnvelope(client *smtp.Client, from, to string) error {
	if err := client.Mail(from); err != nil {
		_ = client.Reset()
		return replyStage(err, errSender)
	}
	if err := client.Rcpt(to); err != nil {
		_ = client.Reset()
		return replyStage(err, errRecipient)
	}
	if client.Reset() != nil {
		return errConnection
	}
	return nil
}

func replyStage(err error, rejected smtpStage) error {
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return rejected
	}
	return errConnection
}
