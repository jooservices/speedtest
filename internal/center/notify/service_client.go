package notify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ServiceClient is the producer side of the shared Telegram notification API.
// It never exposes credentials or provider response bodies to callers.
type ServiceClient struct {
	URL, Key, DestinationID string
	HTTP                    *http.Client
}

type serviceReceipt struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

var errServiceResponse = errors.New("shared notification service returned an invalid response")

func (c *ServiceClient) enabled() bool { return c != nil && c.URL != "" }

func (c *ServiceClient) bindingHash() [32]byte {
	return sha256.Sum256([]byte(strings.TrimRight(c.URL, "/") + "\x00" + c.Key))
}

func (c *ServiceClient) client() *http.Client {
	if c.HTTP != nil {
		client := *c.HTTP
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if client.Timeout == 0 {
			client.Timeout = 10 * time.Second
		}
		return &client
	}
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (c *ServiceClient) request(ctx context.Context, method, path, key string, body []byte) (serviceReceipt, int, error) {
	endpoint := strings.TrimRight(c.URL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return serviceReceipt{}, 0, errServiceResponse
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return serviceReceipt{}, 0, ErrSend
	}
	defer func() { _ = resp.Body.Close() }()
	if (method == http.MethodPost && resp.StatusCode != http.StatusAccepted) || (method == http.MethodGet && resp.StatusCode != http.StatusOK) {
		return serviceReceipt{}, resp.StatusCode, ErrSend
	}
	receipt, err := decodeServiceReceipt(resp.Body)
	return receipt, resp.StatusCode, err
}

func decodeServiceReceipt(body io.Reader) (serviceReceipt, error) {
	var receipt serviceReceipt
	if err := json.NewDecoder(io.LimitReader(body, 4096)).Decode(&receipt); err != nil {
		return serviceReceipt{}, errServiceResponse
	}
	if _, err := uuid.Parse(receipt.ID); err != nil {
		return serviceReceipt{}, errServiceResponse
	}
	switch receipt.Status {
	case "accepted", "processing", "delivered", "failed", "uncertain":
	default:
		return serviceReceipt{}, errServiceResponse
	}
	return receipt, nil
}

func (c *ServiceClient) Submit(ctx context.Context, key, destinationID, text string) (serviceReceipt, int, error) {
	if _, err := uuid.Parse(key); err != nil {
		return serviceReceipt{}, 0, errServiceResponse
	}
	if _, err := uuid.Parse(destinationID); err != nil {
		return serviceReceipt{}, 0, errServiceResponse
	}
	body, err := json.Marshal(struct {
		DestinationID string `json:"destination_id"`
		Text          string `json:"text"`
	}{destinationID, text})
	if err != nil {
		return serviceReceipt{}, 0, errServiceResponse
	}
	return c.request(ctx, http.MethodPost, "/v1/producer/notifications", key, body)
}

func (c *ServiceClient) Receipt(ctx context.Context, id string) (serviceReceipt, int, error) {
	if _, err := uuid.Parse(id); err != nil {
		return serviceReceipt{}, 0, errServiceResponse
	}
	return c.request(ctx, http.MethodGet, "/v1/producer/notifications/"+url.PathEscape(id), "", nil)
}
