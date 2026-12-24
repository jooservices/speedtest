# Mail preflight

`center mail-preflight` checks whether the configured SMTP relay accepts an envelope from the center.

- SMTP address, sender and user come from the center configuration (`config.LoadCenter()`), so run it with the same
  environment as the center service.
- Supply one JSON object on stdin with the recipient and optional SMTP password. Use `{"recipient":"...","password":"..."}`
  with a maximum of 4096 bytes. Supply a password when the center has a configured SMTP user.
- Reading stdin and the SMTP exchange share a 20-second deadline. SIGINT or SIGTERM cancels the command.
  Interrupted or incomplete input yields `invalid_config` before the command contacts the relay.
- It uses the delivery handshake: EHLO (falling back to HELO), STARTTLS whenever the relay offers it (system trust
  roots, TLS 1.2+), AUTH PLAIN when a password is given, then `MAIL FROM` and `RCPT TO` for the given recipient,
  followed by `RSET` and `QUIT`. The probe stops before sending a message body.

## Usage

```sh
# Relay without authentication
printf '{"recipient":"oncall@example.net"}' | center mail-preflight

# Relay with an SMTP user: pass the password on stdin, never as an argument
jq -nc --arg recipient oncall@example.net --rawfile password /path/to/smtp-password \
  '{recipient: $recipient, password: ($password | rtrimstr("\n"))}' | center mail-preflight
```

Output is one JSON line, for example:

```json
{"result":"envelope_accepted","ok":true,"starttls_negotiated":true}
```

The exit code is 0 only for `envelope_accepted`, otherwise 1.

| result | meaning |
| --- | --- |
| `invalid_config` | bad or missing input, configuration that cannot be loaded, invalid sender/recipient/address, or a configured user without a password |
| `connection_refused` | nothing is listening at the SMTP address |
| `connection_failed` | dial failure, timeout, dropped connection or cancellation |
| `smtp_greeting` | the relay greeting or EHLO/HELO failed |
| `tls_failed` | STARTTLS was offered but could not be completed |
| `authentication_failed` | AUTH was refused or not possible |
| `sender_rejected` | the relay refused `MAIL FROM` |
| `recipient_rejected` | the relay refused `RCPT TO` for the given recipient |
| `envelope_accepted` | the relay accepted the sender and the given recipient in this session |

`envelope_accepted` confirms that the relay accepted the envelope during the probe. Verify delivery separately with
a receiver receipt. `starttls_negotiated` reports whether STARTTLS completed in this session and stays `true`
when a later step such as AUTH, `MAIL FROM` or `RCPT TO` is rejected.

The probe reports the result code and TLS status on stdout. Inspect the relay logs for additional detail.

## SMTP preflight recovery handoff (JOOST-241)

Record before the change:

- Approved rollback owner: name the person who may restore the SMTP configuration.
- Initial preflight result and TLS: the `result` value and `starttls_negotiated`.
- Verified SMTP configuration backup reference and who checked it. Keep SMTP credentials in the approved secret store.
- Held and due counts at the start of the change.

If the preflight or the authorized mailbox receipt fails:

1. Stop the change.
2. Restore the verified previous SMTP configuration using the approved procedure.
3. Rerun the preflight and confirm it matches the original classification.
4. Confirm the probe produced no mailbox receipt.
5. Verify the next normal daily and weekly reporting windows separately, with one authorized receipt each.

Use the normal schedule for verification and leave the existing retry, expiry and Telegram settings in effect. The SMTP session may negotiate STARTTLS and authenticate. Its mail transaction stops at the envelope checks.
