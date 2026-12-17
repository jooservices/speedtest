package notify

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jooservices/speedtest/internal/center/catalog"
)

// sendFailure keeps the public ErrSend contract. Only fixed phase codes from
// this package may cross the boundary from the sender to the worker's logs.
type sendFailure string

func (sendFailure) Error() string { return ErrSend.Error() }
func (sendFailure) Unwrap() error { return ErrSend }

func sendReason(err error) string {
	code, _ := errors.AsType[sendFailure](err)
	// Wrappers can provide a custom As method. Reject any value outside the
	// fixed phases even when the error advertises the expected type.
	switch code {
	case "channel_configuration", "render_failed",
		"http_configuration", "http_connection", "http_endpoint", "http_payload", "http_rejected", "telegram_response",
		"smtp_sender", "smtp_recipient", "smtp_endpoint", "smtp_connect", "smtp_greeting", "smtp_tls", "smtp_auth",
		"smtp_mail", "smtp_rcpt", "smtp_data", "smtp_body", "smtp_quit":
		return string(code)
	}
	return "transport_failed"
}

func (s *Store) logDelivery(ctx context.Context, d Delivery, o settleOutcome, committed bool) {
	if s.Logger == nil {
		return
	}
	level, message, reason := deliveryMessage(d, o, committed)
	if message == "" || !s.Logger.Enabled(ctx, level) {
		return
	}
	channel, _ := catalog.LookupChannel(d.Channel)
	attrs := []slog.Attr{
		slog.String("channel", channel.Name), slog.Int("attempt", o.attempts),
		slog.Time("created_at", d.CreatedAt), slog.Any("last_attempt", o.last),
	}
	if committed {
		attrs = append(attrs, slog.String("status", o.status))
		if o.status == "pending" || o.status == "submitted" {
			attrs = append(attrs, slog.Time("next_attempt_at", o.next))
		}
	} else {
		attrs = append(attrs, slog.Bool("recorded", false))
	}
	if reason != "" {
		attrs = append(attrs, slog.String("error", reason))
	}
	s.Logger.LogAttrs(ctx, level, message, attrs...)
}

func deliveryMessage(d Delivery, o settleOutcome, committed bool) (slog.Level, string, string) {
	if committed {
		level, msg := committedMessage(d, o)
		return level, msg, o.reason
	}
	if o.attemptErr != nil {
		return slog.LevelWarn, "notification delivery attempt failed", o.reason
	}
	// Holds and staging do not contact the provider or advance the attempt counter.
	if o.attempts > d.Attempts {
		return slog.LevelWarn, "notification delivery record failed", "record_failed"
	}
	return 0, "", ""
}

func committedMessage(d Delivery, o settleOutcome) (slog.Level, string) {
	switch o.status {
	case "failed":
		return slog.LevelWarn, "notification delivery abandoned"
	case "uncertain":
		return slog.LevelWarn, "notification delivery uncertain"
	}
	if o.attemptErr != nil {
		return slog.LevelWarn, "notification delivery attempt failed"
	}
	if o.reason != "" {
		return holdMessage(d, o)
	}
	if o.status == "submitted" && d.Status != "submitted" {
		return slog.LevelInfo, "notification delivery submitted"
	}
	return 0, ""
}

func holdMessage(d Delivery, o settleOutcome) (slog.Level, string) {
	if o.reason == "quiet_hours" {
		return slog.LevelDebug, "notification delivery held"
	}
	if d.Error != nil && o.safeError != nil && *d.Error == *o.safeError {
		return 0, ""
	}
	return slog.LevelWarn, "notification delivery held"
}
