# Mail preflight

`speedtest-center mail-preflight` checks whether the configured SMTP relay accepts an envelope from the center.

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

For the [systemd installation](deployment.md#install), a transient unit uses the same environment file and installed binary as the service.

```sh
mail_preflight() {
  systemd-run --user --quiet --wait --collect --pipe \
    --property="EnvironmentFile=$HOME/.local/opt/speedtest-center/.env" \
    "$HOME/.local/opt/speedtest-center/speedtest-center" mail-preflight
}

# Relay without authentication
printf '{"recipient":"oncall@example.net"}' | mail_preflight

# Relay with an SMTP user. Pass the password on stdin.
jq -nc --arg recipient oncall@example.net --rawfile password /path/to/smtp-password \
  '{recipient: $recipient, password: ($password | rtrimstr("\n"))}' | mail_preflight
```

For the documented Docker deployment, pipe the JSON into `docker exec -i speedtest-center speedtest-center mail-preflight`.
The command reads the service environment directly. A standalone shell must export the service settings before invoking the binary.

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
| `smtp_greeting` | the relay greeting or initial EHLO/HELO failed |
| `tls_failed` | the relay refused STARTTLS, the TLS handshake failed, or the encrypted EHLO failed |
| `authentication_failed` | AUTH was refused or not possible |
| `sender_rejected` | the relay refused `MAIL FROM` |
| `recipient_rejected` | the relay refused `RCPT TO` for the given recipient |
| `envelope_accepted` | the relay accepted the sender and the given recipient in this session |

`envelope_accepted` confirms that the relay accepted the envelope during the probe. Verify delivery separately with
a receiver receipt. `starttls_negotiated` reports whether the TLS handshake completed. It stays `true` if the
encrypted EHLO, AUTH, `MAIL FROM` or `RCPT TO` subsequently fails. A received envelope refusal remains reportable
if cleanup stalls. Cancellation before a refusal or after envelope acceptance reports `connection_failed`.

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
