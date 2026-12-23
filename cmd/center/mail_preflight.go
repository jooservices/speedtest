package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/jooservices/speedtest/internal/center/notify"
	"github.com/jooservices/speedtest/internal/shared/config"
)

// mailPreflightInputLimit bounds the stdin JSON object {"recipient","password"}.
const mailPreflightInputLimit = 4096

type mailPreflightInput struct {
	Recipient string `json:"recipient"`
	Password  string `json:"password"`
}

// dispatchMailPreflight runs mail-preflight ahead of the logger and error tracking: the command prints exactly one
// sanitized JSON line and nothing else leaves the process.
func dispatchMailPreflight(ctx context.Context, args []string, stdout io.Writer) (int, bool) {
	if len(args) == 0 || args[0] != "mail-preflight" {
		return 0, false
	}
	return runMailPreflight(ctx, args[1:], os.Stdin, stdout, config.LoadCenter), true
}

// runMailPreflight returns 0 only when the relay accepted the envelope.
func runMailPreflight(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, load func() (config.CenterConfig, error)) int {
	result := mailPreflight(ctx, args, stdin, load)
	if json.NewEncoder(stdout).Encode(result) != nil || !result.OK {
		return 1
	}
	return 0
}

func mailPreflight(ctx context.Context, args []string, stdin io.Reader, load func() (config.CenterConfig, error)) notify.PreflightResult {
	invalid := notify.PreflightResult{Result: "invalid_config"}
	if len(args) != 0 {
		return invalid
	}
	in, ok := readMailPreflightInput(stdin)
	if !ok {
		return invalid
	}
	cfg, err := load()
	if err != nil {
		return invalid
	}
	transport := notify.Transport{SMTPAddr: cfg.SMTPAddr, SMTPFrom: cfg.SMTPFrom, SMTPUser: cfg.SMTPUser}
	return transport.Preflight(ctx, in.Recipient, in.Password)
}

// readMailPreflightInput accepts exactly one JSON object with known fields and an explicit recipient.
func readMailPreflightInput(stdin io.Reader) (mailPreflightInput, bool) {
	var in mailPreflightInput
	raw, err := io.ReadAll(io.LimitReader(stdin, mailPreflightInputLimit+1))
	if err != nil || len(raw) > mailPreflightInputLimit {
		return in, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF || in.Recipient == "" {
		return in, false
	}
	return in, true
}
