package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Metadata retention can be configured as short as one day in the shared service.
// Stop POST replay before that key can expire.
const serviceSubmissionWindow = 23 * time.Hour

// serviceOutcome keeps the service's accepted state distinct from Telegram delivery.
// The committed service_text and delivery UUID make POST replay stable after a lost reply.
func (s *Store) serviceOutcome(ctx context.Context, tx pgx.Tx, d Delivery, now time.Time) (settleOutcome, error) {
	if !s.Service.enabled() {
		text := "shared notification service configuration unavailable"
		return settleOutcome{status: d.Status, reason: "service_unconfigured", safeError: &text, last: d.LastAttempt, next: now.Add(time.Hour), attempts: d.Attempts}, nil
	}
	if d.serviceText != nil || d.serviceReceiptID != nil {
		binding := s.Service.bindingHash()
		if d.serviceDestinationID == nil || len(d.serviceBindingHash) != len(binding) {
			text := "shared notification service binding is missing"
			return settleOutcome{status: "uncertain", reason: "binding_missing", safeError: &text, last: d.LastAttempt, next: now, attempts: d.Attempts}, nil
		}
		if !bytes.Equal(d.serviceBindingHash, binding[:]) {
			text := "shared notification service identity changed; restore original configuration"
			return settleOutcome{status: d.Status, reason: "identity_changed", safeError: &text, last: d.LastAttempt, next: now.Add(time.Hour), attempts: d.Attempts}, nil
		}
	}
	if d.Status == "pending" && d.serviceText == nil {
		return s.prepareServicePayload(ctx, tx, d, now)
	}
	if d.serviceReceiptID != nil {
		return s.pollServiceReceipt(ctx, d, now)
	}
	return s.submitServicePayload(ctx, tx, d, now)
}

func (s *Store) serviceQuietHold(ctx context.Context, tx pgx.Tx, d Delivery, now time.Time) (bool, error) {
	if d.EventID == nil {
		return false, nil
	}
	return heldByQuietHours(ctx, tx, *d.EventID, now)
}

func (s *Store) prepareServicePayload(ctx context.Context, tx pgx.Tx, d Delivery, now time.Time) (settleOutcome, error) {
	if !now.Before(d.CreatedAt.Add(serviceSubmissionWindow)) {
		text := "delivery expired before submission"
		return settleOutcome{status: "failed", reason: "submission_expired", safeError: &text, last: d.LastAttempt, next: now, attempts: d.Attempts}, nil
	}
	held, err := s.serviceQuietHold(ctx, tx, d, now)
	if err != nil {
		return settleOutcome{}, err
	}
	if held {
		return quietHold(d, now), nil
	}
	view, _, _, err := s.configurationTx(ctx, tx, d.Channel)
	if err != nil {
		return serviceLocalRetry(d, now), nil
	}
	body, err := s.renderDelivery(ctx, tx, d, view.CenterURL)
	if err != nil {
		return serviceLocalRetry(d, now), nil
	}
	plain := servicePlainText(body)
	if !validServiceText(plain) {
		text := "notification text is outside shared service limits"
		return settleOutcome{status: "failed", reason: "payload_invalid", safeError: &text, last: d.LastAttempt, next: now, attempts: d.Attempts}, nil
	}
	binding := s.Service.bindingHash()
	if _, err := tx.Exec(ctx, `UPDATE notification_deliveries SET service_text=$2,service_destination_id=$3,service_binding_hash=$4 WHERE id=$1`, d.ID, plain, s.Service.DestinationID, binding[:]); err != nil {
		return settleOutcome{}, err
	}
	return settleOutcome{status: "pending", last: d.LastAttempt, next: now, attempts: d.Attempts}, nil
}

func (s *Store) pollServiceReceipt(ctx context.Context, d Delivery, now time.Time) (settleOutcome, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	receipt, code, err := s.Service.Receipt(attemptCtx, *d.serviceReceiptID)
	if err != nil {
		if code == http.StatusNotFound {
			text := "shared notification receipt is no longer available"
			return settleOutcome{status: "uncertain", reason: "receipt_missing", safeError: &text, last: &now, next: now, attempts: d.Attempts + 1}, nil
		}
		return serviceRetry(d, now, err), nil
	}
	if receipt.ID != *d.serviceReceiptID {
		text := "shared notification receipt identity mismatch"
		return settleOutcome{status: "uncertain", reason: "receipt_mismatch", safeError: &text, last: &now, next: now, attempts: d.Attempts + 1}, nil
	}
	return serviceReceiptOutcome(d, now, receipt), nil
}

func (s *Store) submitServicePayload(ctx context.Context, tx pgx.Tx, d Delivery, now time.Time) (settleOutcome, error) {
	gate, stop, err := s.checkServiceSubmission(ctx, tx, d, now)
	if stop || err != nil {
		return gate, err
	}
	if !d.serviceMayHavePosted {
		if _, err := tx.Exec(ctx, `UPDATE notification_deliveries SET service_may_have_posted=true WHERE id=$1`, d.ID); err != nil {
			return settleOutcome{}, err
		}
		return settleOutcome{status: "pending", last: d.LastAttempt, next: now, attempts: d.Attempts}, nil
	}
	attemptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	receipt, code, err := s.Service.Submit(attemptCtx, d.ID, *d.serviceDestinationID, *d.serviceText)
	if err != nil {
		if code == http.StatusConflict {
			text := "shared notification idempotency conflict"
			return settleOutcome{status: "uncertain", reason: "idempotency_conflict", safeError: &text, last: &now, next: now, attempts: d.Attempts + 1}, nil
		}
		if serviceSubmissionRejected(code) {
			text := fmt.Sprintf("shared notification service rejected submission (HTTP %d); restore producer access", code)
			return settleOutcome{status: "pending", reason: "submission_rejected", safeError: &text, last: &now, next: now.Add(time.Hour), attempts: d.Attempts + 1, attemptErr: ErrSend}, nil
		}
		return serviceRetry(d, now, err), nil
	}
	o := serviceReceiptOutcome(d, now, receipt)
	o.receiptID = &receipt.ID
	return o, nil
}

func (s *Store) checkServiceSubmission(ctx context.Context, tx pgx.Tx, d Delivery, now time.Time) (settleOutcome, bool, error) {
	if outcome, expired := serviceSubmissionExpired(d, now); expired {
		return outcome, true, nil
	}
	held, err := s.serviceQuietHold(ctx, tx, d, now)
	if err != nil {
		return settleOutcome{}, false, err
	}
	if held {
		return quietHold(d, now), true, nil
	}
	if d.Status == "submitted" {
		text := "submitted notification has no receipt identity"
		return settleOutcome{status: "uncertain", reason: "receipt_id_missing", safeError: &text, last: &now, next: now, attempts: d.Attempts}, true, nil
	}
	if d.serviceText == nil || d.serviceDestinationID == nil {
		text := "shared notification payload missing"
		return settleOutcome{status: "uncertain", reason: "payload_missing", safeError: &text, last: &now, next: now, attempts: d.Attempts}, true, nil
	}
	if _, _, _, err := s.configurationTxForMode(ctx, tx, d.Channel, true); err != nil {
		if errors.Is(err, ErrUnconfigured) {
			text := "Telegram channel is disabled"
			return settleOutcome{status: "pending", reason: "channel_disabled", safeError: &text, last: d.LastAttempt, next: now.Add(time.Hour), attempts: d.Attempts}, true, nil
		}
		return settleOutcome{}, false, err
	}
	return settleOutcome{}, false, nil
}

func serviceSubmissionExpired(d Delivery, now time.Time) (settleOutcome, bool) {
	if d.Status != "pending" || now.Before(d.CreatedAt.Add(serviceSubmissionWindow)) {
		return settleOutcome{}, false
	}
	if !d.serviceMayHavePosted {
		text := "delivery expired before remote submission"
		return settleOutcome{status: "failed", reason: "submission_expired", safeError: &text, last: d.LastAttempt, next: now, attempts: d.Attempts}, true
	}
	text := "remote submission outcome uncertain after retry window"
	return settleOutcome{status: "uncertain", reason: "submission_unknown", safeError: &text, last: d.LastAttempt, next: now, attempts: d.Attempts}, true
}

func serviceLocalRetry(d Delivery, now time.Time) settleOutcome {
	text := "notification preparation unavailable"
	return settleOutcome{status: "pending", reason: "preparation_unavailable", safeError: &text, last: d.LastAttempt, next: now.Add(time.Minute), attempts: d.Attempts}
}

func serviceSubmissionRejected(code int) bool {
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusConflict && code != http.StatusTooEarly && code != http.StatusTooManyRequests
}

// Strip template markup before decoding escaped variables so literal user text
// such as "<router>" remains visible in the plain-text API message.
var telegramMarkup = regexp.MustCompile(`<[^>]+>`)
var telegramAnchor = regexp.MustCompile(`(?is)<a\s+[^>]*?href\s*=\s*(?:"([^"]*)"|'([^']*)')[^>]*>(.*?)</a>`)

func servicePlainText(rendered string) string {
	linked := telegramAnchor.ReplaceAllStringFunc(rendered, serviceAnchorText)
	return html.UnescapeString(telegramMarkup.ReplaceAllString(linked, ""))
}

func serviceAnchorText(anchor string) string {
	parts := telegramAnchor.FindStringSubmatch(anchor)
	label := telegramMarkup.ReplaceAllString(parts[3], "")
	href := parts[1] + parts[2]
	parsed, err := url.Parse(html.UnescapeString(href))
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http" && parsed.Scheme != "tg") {
		return label
	}
	if html.UnescapeString(label) == html.UnescapeString(href) {
		return label
	}
	return label + " (" + href + ")"
}

func validServiceText(text string) bool {
	return strings.TrimSpace(text) != "" && utf8.RuneCountInString(text) <= 4096
}

func serviceRetry(d Delivery, now time.Time, _ error) settleOutcome {
	text := "shared notification service unavailable"
	attempts := d.Attempts + 1
	next := now.Add(Backoff(attempts))
	if d.Status == "pending" && next.After(d.CreatedAt.Add(serviceSubmissionWindow)) {
		next = d.CreatedAt.Add(serviceSubmissionWindow)
	}
	return settleOutcome{status: d.Status, reason: "service_unavailable", safeError: &text, last: &now, next: next, attempts: attempts, attemptErr: ErrSend}
}

func serviceReceiptOutcome(d Delivery, now time.Time, receipt serviceReceipt) settleOutcome {
	o := settleOutcome{status: "submitted", last: &now, next: now.Add(time.Minute), attempts: d.Attempts + 1}
	switch receipt.Status {
	case "delivered":
		o.status = "sent"
		o.next = now
	case "failed":
		o.status = "failed"
		o.reason = "receipt_failed"
		o.attemptErr = ErrSend
		o.next = now
		text := "shared notification delivery failed"
		o.safeError = &text
	case "uncertain":
		o.status = "uncertain"
		o.reason = "receipt_uncertain"
		o.next = now
		text := "shared notification delivery outcome uncertain"
		o.safeError = &text
	}
	return o
}
