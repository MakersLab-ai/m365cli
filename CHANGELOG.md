# Changelog

## v0.3.1 (unreleased)

### calendar: Outlook categories

- `m365 calendar create` and `update` take `--category <name>` (repeatable;
  names are trimmed, empty names are refused). `update --clear-categories`
  removes all categories (sends `"categories": []`); it cannot be combined with
  `--category`. Graph: `categories` on the event payload / PATCH.
- `calendar list` and `get` (Graph) now `$select` `categories`, so the JSON
  carries a `categories` array — additive.
- EWS refuses `--category` / `--clear-categories` with `ErrUnsupported`
  instead of dropping them silently; EWS list/get are unchanged.
- Use the exact name of an existing Outlook category (e.g. `Privat`); an
  unknown name is saved but shows without colour. No extra permission —
  `Calendars.ReadWrite` as for create/update.

Why: a customer's assistant wanted to colour-code Outlook events.

### mail: `--bcc` on send, draft and reply

- `m365 mail send`, `draft` and `reply` take `--bcc` (repeatable or
  comma-separated). Graph: `bccRecipients` on the message, on the `reply`
  payload (`message.bccRecipients` next to `comment`) and in the reply-draft
  PATCH. EWS: `BccRecipients` in `CreateItem` and in `ReplyToItem`.
- **BCC passes the send guardrail like To/Cc.** One BCC outside `send_allow`
  turns a send or reply into a draft (`blocked` lists it). The guardrail is fed
  from `Message.AllRecipients()` / `mail.WithBcc`, so it cannot see To/Cc only.
- JSON envelopes report `bcc`.
- Skill: use `--bcc` only when the user asked for it; never send mail through
  your own script or a direct Graph/EWS call (that skips the guardrail).

Why: an agent needed "BCC to my principal on every external mail", m365 could
not do it, and the agent wrote its own Graph `sendMail` script, which skipped
`send_allow` entirely.

## v0.3.0-rc (unreleased)

### mail watch: state v2 (Graph)

The Graph watcher is rebuilt around measured Graph behaviour (one delta
sync-state generation per page, only a few kept). It no longer kills its own
cursor when the hook fails. See [docs/watch.md](docs/watch.md).

- **State v2** (`watch/<mailbox>__<folder>.v2.json`): atomic writes (temp,
  fsync, rename, dir fsync), schema version, cursor or resume link, capped seen
  list (newest kept), pending ids, success/prime timestamps, error class and
  counter. Corrupt or truncated files are moved aside and re-primed.
- **Cursor persisted after every delta page.** A 5xx or crash mid-pagination
  resumes from the saved page.
- **IDs-only delta** (`changeType=created&$select=id`,
  `Prefer: odata.maxpagesize=200`); `@removed` ignored. Messages are fetched
  one by one for delivery with the production field list; `404` is skipped.
- **One message per hook POST**, oldest first, up to 20 per poll (receivers
  that render only `messages[0]` see every mail).
- **Delivery no longer holds the cursor.** Undelivered ids stay pending, the
  queue backs off on hook failures (order kept), and ids are dropped with a
  log line only by age (24 h). A message the hook rejects with 4xx five times
  is dropped as `rejected` instead of blocking the queue.
- **Age guard:** mail received more than 24 h ago is never delivered (a valid
  cursor after a long stop does not replay days of mail); the 48 h rule is
  also applied when a stalled prime completes.
- **Dropped-mail counters** in the state file: `dropped_total`,
  `last_dropped_at`, `last_dropped_count`, `dropped_by_reason` (`expired_24h`,
  `too_old`, `rejected`, `pending_cap`, `fetch_404`, `fetch_400`,
  `state_reset`). A corrupt state reset carries the counters over.
- A prime whose own links keep dying keeps its original `prime_started_at`;
  `prime_restarts` counts the restarts.
- A still-valid cursor unpolled for > 48 h is handled like a lost one: the
  newest 10 of the last 24 h are delivered, the rest counted as `too_old`.
- Message fetch `401`/`403` end the poll; a `400` skips that message (dropped
  as `fetch_400` after 3). Negative duration flags are rejected.
- Message fetch `5xx`/timeouts stop the poll's deliveries; the poll deadline
  bounds delivery even when nothing is posted.
- **Self-healing on token loss.** Any 410, or a 4xx with
  `syncStateNotFound`/`resyncRequired`/`syncStateInvalid`, triggers an
  automatic, memory-bounded IDs-only re-prime plus a bounded catch-up (10
  messages, 24 h; anchored at the prime start if the last good state is older
  than 48 h). Backstop: a stored link answering non-transient 4xx (not
  401/403/429) for 30 min and at least 3 polls re-primes too. Every prime is followed by a catch-up, so mail
  arriving during a first-run prime is delivered.
- **Single-instance lock** (flock) per mailbox; `Retry-After` capped at 10 min.
- **v1 → v2 migration** without touching the v1 file; seen ids are seeded
  from v1, catch-up anchored on the v1 file's mtime. A rollback is **not**
  guaranteed safe: the v1 token is probably evicted by the v2 prime, so
  v0.2.x may need its full-body re-prime (OOM risk on large mailboxes); see
  docs/watch.md.
- **`watch_mailboxes`** in `config.toml` narrows `poll --all` to a subset of
  `allowed_mailboxes` (default: all concrete entries, as before);
  case-insensitive, deduplicated.
- **Logging:** ISO timestamps on every line, links/tokens/bodies redacted,
  identical errors rate-limited to one line per minute.
- **Graph client:** typed `*graph.APIError` (status, `error.code`, parsed
  `Retry-After`); errors never include the request query string.

Unchanged: the hook payload shape (byte-compatible per message), the EWS watcher, and
`--include-changed` / `--include-deleted` (both keep using the v1 engine).
