# Changelog

## Unreleased

### fix(ews-watch): IDs-only sync, honour server backoff, isolate bad mail, health in state (GC 39c28a94)

Incident: an on-prem Exchange mailbox never finished its first watch sync.
Every 30 s poll asked SyncFolderItems for the whole inbox with bodies (512 per
page, up to 500 pages); Exchange answered `ErrorServerBusy` ~2,300 times over
4 days, and the agent's own `mail list` / `calendar list` failed with it.

- **EWS runs the v2 watch engine.** IdOnly SyncFolderItems (no properties, no
  body), 100 ids per page, at most 10 pages per poll; a prime records ids only
  and delivers nothing. New mail is fetched one `GetItem` at a time through
  the existing pending / delivery / drop machinery; the hook payload keeps its
  fields. A v1 state file is migrated as on Graph and never modified.
  `--include-changed` / `--include-deleted` stay on v1.
- **Circuit breaker (EWS).** `ErrorServerBusy` (HTTP 500 fault or HTTP 200
  inner code) is a typed error carrying `BackOffMilliseconds`. Any transient
  failure (busy, 429, 5xx, timeout, network) ends the poll; no request to that
  mailbox before `backoff_until` = max(server backoff, poll interval doubling
  per failure − ≤20 % jitter, cap 30 min). The first poll after it is a
  single probe request. Persisted across restarts. One log line when the
  breaker opens and one when it closes.
- **Bad mail is isolated.** Characters illegal in XML 1.0 (raw or `&#x1;`
  style) are replaced with U+FFFD before any EWS response is parsed. An item
  that still cannot be read is dropped as `fetch_400` after 3 attempts.
- **Interactive commands first.** On EWS they never wait for the watcher's
  breaker; on `ErrorServerBusy` they wait the server's backoff once if ≤ 10 s
  and retry once, else fail with `Exchange is busy (ErrorServerBusy), retry in
  N s`. They touch `watch/<mailbox>.interactive`; the watcher skips its poll
  for 60 s after that.
- **Review round 1.** Only item-specific EWS codes drop mail (`fetch_400`);
  every other code, including unknown ones and `ErrorExceededConnectionCount`
  & co., backs off and never re-primes. `ErrorInternalServerError` with an
  inner `ErrorServerBusy` is throttling; a non-SOAP HTTP 200 (proxy page) is
  transient. A good probe clears only `backoff_until`; the counter and
  `error_class` reset after a full good poll. Yielding is capped at 5 min in a
  row and logged; the marker is keyed by the lowercased mailbox. Transient
  failures don't use up catch-up attempts; `backoff_until` is clamped to 30
  min on load; a cancelled probe leaves the breaker as it was.
- **Review round 2.** A message whose fetch keeps failing transiently no
  longer blocks newer mail: after it opens the breaker it waits past the
  backoff, and repeated failures while other fetches succeed are counted and
  dropped as `fetch_failed` (5×) without opening the breaker. If every fetch
  fails nothing is dropped and the breaker grows. A forced yield poll inside a
  backoff no longer restarts the 5-min streak.
- **State v2 health keys** (still `version: 2`, omitted while zero):
  `backoff_until`, `consecutive_failures`; `error_class` is `throttled` for
  `ErrorServerBusy` and HTTP 503 on EWS. Graph state files are unchanged.

## v0.4.0 (proposed, unreleased)

### mail: folders, `--folder`, `move` — and deliberately no delete

- **`m365 mail folders [--mailbox X]`** lists the whole visible folder tree:
  `id`, `displayName`, `path` (e.g. `Posteingang/Projekte/2026`),
  `parentFolderId`, `totalItemCount`, `unreadItemCount`, `childFolderCount`,
  and `wellKnownName` where it is a standard folder. Graph only returns the
  top level of `mailFolders`, so the CLI walks `childFolders` on every level
  and follows `@odata.nextLink` on each page (nextLinks get the same host +
  mailbox check as delta links). Hidden folders are left out. `wellKnownName`
  comes from looking up the six standard names, since Graph v1.0 has no such
  property.
- **`--folder <name|path|id>` on `mail list` and `mail search`** reads
  `mailFolders/{id}/messages`. Accepted: `inbox`, `sentitems`, `drafts`,
  `deleteditems`, `archive`, `junkemail`; a display path (case-insensitive;
  the first segment may be a well-known name, so `Inbox/Projekte` matches
  `Posteingang/Projekte`); or a folder id. An ambiguous path fails and names
  each candidate's path and id; a missing one fails too. **Without `--folder`
  nothing changes** (same request, byte for byte).
- **`m365 mail move <message-id> --to <name|path|id>`** — Graph
  `POST messages/{id}/move`. The envelope reports the **new** id (a move
  creates a new item) plus `previousId` and `parentFolderId`. Targets under
  `recoverableitems*` and `searchfolders` are refused before any request; ids
  are only accepted if they belong to the visible tree, so a recoverable-items
  folder id cannot be used either. `--to deleteditems` is how mail is
  "deleted".
- **No delete.** There is no `mail delete`, no `DELETE` on messages and no
  `permanentDelete`. Tests enforce it: the fake mailbox fails on any DELETE or
  permanentDelete, and a source scan fails if `permanentDelete` appears or
  `DeleteForMailbox` is used for anything other than calendar events.
- `allowed_mailboxes` applies to `folders`, `move` and `--folder` like
  everywhere else (refused before any request).
- **EWS:** `folders`, `move` and `--folder` return `operation not supported`
  (instead of silently listing the inbox). No EWS move without a separate
  decision.
- **Permissions:** move needs `Mail.ReadWrite` (RBAC `Application
  Mail.ReadWrite`); there is no smaller role, and Microsoft-side it would
  also allow deleting — the CLI is the lock. Reading folders alone works with
  `Mail.ReadBasic.All` / `Mail.Read`.
- Skill: new verbs, plus the rule "move/sort mail only through `m365`, never
  through your own Graph script; delete = move to deleteditems".

Why: a customer's agent has to pick and search folders in two mailboxes and
sort mail into them, where "delete" may only mean "into Deleted Items".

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
