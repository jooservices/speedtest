package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"time"

	"github.com/jooservices/speedtest/internal/center/notify"
	"github.com/jooservices/speedtest/internal/shared/config"
)

// mailPreflightInputLimit bounds the stdin JSON object {"recipient","password"}.
const mailPreflightInputLimit = 4096

// mailPreflightDeadline is the single end-to-end deadline for the whole command: reading stdin, loading the
// configuration and the SMTP session. Tests shorten it by passing a shorter parent context, never by mutation.
const mailPreflightDeadline = 20 * time.Second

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
	ctx, cancel := context.WithTimeout(ctx, mailPreflightDeadline)
	defer cancel()
	in, ok := readMailPreflightInput(ctx, stdin)
	if !ok || ctx.Err() != nil {
		return invalid
	}
	cfg, err := load()
	if err != nil {
		return invalid
	}
	transport := notify.Transport{SMTPAddr: cfg.SMTPAddr, SMTPFrom: cfg.SMTPFrom, SMTPUser: cfg.SMTPUser}
	return transport.Preflight(ctx, in.Recipient, in.Password)
}

// readMailPreflightInput accepts exactly one JSON object with known fields and an explicit recipient. The read runs
// in a goroutine so a silent stdin cannot outlive ctx: on cancellation or the deadline the command-owned stdin is
// closed, which unblocks pipes, and the read is abandoned. The result channel is buffered, so the goroutine never
// blocks on send. A blocking read on an inherited descriptor can only linger until the process exits, which the CLI
// does right after printing the result.
func readMailPreflightInput(ctx context.Context, stdin io.Reader) (mailPreflightInput, bool) {
	var in mailPreflightInput
	type readResult struct {
		raw []byte
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		raw, err := io.ReadAll(io.LimitReader(stdin, mailPreflightInputLimit+1))
		done <- readResult{raw, err}
	}()
	var read readResult
	select {
	case read = <-done:
	case <-ctx.Done():
		if closer, ok := stdin.(io.Closer); ok {
			_ = closer.Close()
		}
		return in, false
	}
	if read.err != nil || len(read.raw) > mailPreflightInputLimit {
		return in, false
	}
	decoder := json.NewDecoder(bytes.NewReader(read.raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF || in.Recipient == "" {
		return in, false
	}
	return in, true
}
