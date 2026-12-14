---
name: m365
description: "m365 CLI: app-only Microsoft 365 / Graph automation — mail, calendar, contacts, OneDrive, SharePoint. Stable JSON, hard allowlists, no user login."
homepage: https://github.com/MakersLab-ai/m365cli
metadata:
  openclaw:
    emoji: 📧
    requires:
      bins: ["m365"]
    install:
      - id: go
        kind: shell
        command: go install github.com/MakersLab-ai/m365cli/cmd/m365@latest
        bins: ["m365"]
        label: "Install m365 (go install)"
---

# m365

Use `m365` to read and act on Microsoft 365 data (mail, calendar, contacts,
OneDrive, SharePoint) from the shell when you need stable JSON, scoped app-only
access, or automation without a signed-in user.

`m365` is app-only: there is **no login and no consent flow**. An administrator
has already placed a certificate and a config file; you just run commands.

## Fast Path

```bash
m365 --help
m365 doctor --json          # config + certificate + allowlist health
m365 doctor --live --json   # also acquire a real Graph token
m365 mail list --json       # uses default_mailbox
```

Prefer `--json` for parsing. Data goes to stdout; human hints/progress go to
stderr — read stdout for results.

## Safety Rules

- Do not print or echo the certificate, the token cache, or any config secret.
- `m365` is scoped by **allowlists** in config (`allowed_mailboxes`,
  `allowed_sites`). A mailbox or site that is not listed is refused — do not try
  to work around it; tell the user it is out of scope.
- **Sending mail is guarded.** `m365 mail send`/`reply` to a recipient outside
  `send_allow` does **not** send — it creates a **draft** for human review. Don't
  try to force a direct send; if the user truly wants unrestricted send, that is
  an operator config change (`send_unrestricted`), not something you set per call.
  **Never send mail any other way** (your own script, a direct Graph/EWS call):
  that skips the guardrail. If `m365` lacks something you need, say so.
- **`--bcc` only when the user asked for it.** BCC recipients are invisible to
  everyone else on the mail, so a wrong one goes unnoticed. They pass the same
  `send_allow` check as `--to`/`--cc`: one BCC outside it turns the send into a
  draft.
- Compose bodies with **`--body-file`**, never an inline body flag (avoids shell
  escaping and accidental content corruption).
- **Write the body as plain text with normal blank lines.** The CLI keeps that
  layout on every path, replies included — you do not need HTML for readable
  paragraphs. If you *do* write HTML into the body file, pass `--html`; a body
  that starts with a tag is recognised without the flag too, but say it
  explicitly rather than relying on that.
- **Mail is never deleted.** There is no delete command for mail and you must
  not build one. "Delete" / "in den Papierkorb" means
  `m365 mail move <id> --to deleteditems`. **Move and sort mail only through
  `m365 mail move`** — never with your own script or a direct Graph/EWS call. If
  `m365` cannot do what is asked, say so instead of finding another way.
- `calendar delete` and similar mutations are irreversible — only run them when
  the user asked for that exact change.
- Run `m365 doctor` first if anything is misconfigured; it explains what's wrong
  without touching data.

## Auth

App-only, certificate-based. Unlike a delegated CLI, there is nothing
interactive to do:

```bash
m365 doctor --live --json   # verifies cert + tenant + token acquisition
```

If `doctor --live` fails:

- `AADSTS90002 Tenant not found` → wrong `tenant_id` in config.
- cert errors (`AADSTS700027`) → the uploaded certificate doesn't match the key
  in `cert_path`, or it expired.
- token works but mailbox calls return 403 → the mailbox isn't in the app's RBAC
  scope yet (changes take up to ~2h), or it's missing from `allowed_mailboxes`.

Config lives at `~/.config/m365cli/config.toml` (or `--config <path>`); the
certificate is at the `cert_path` it points to. Do not read or print them unless
diagnosing, and never print their contents.

## Common Reads

```bash
m365 mail list --mailbox user@contoso.com --max 10 --json
m365 mail read <message-id> --json
m365 mail search 'quarterly report' --json
m365 mail attachments <message-id> --json

# Folders: the whole tree with path, id, counts and wellKnownName.
m365 mail folders --json
# List/search ONE folder — well-known name (inbox, sentitems, drafts,
# deleteditems, archive, junkemail), display path, or folder id. A path's first
# segment may be a well-known name. Ambiguous path → error listing the ids.
# Without --folder the whole mailbox is listed/searched (as before).
m365 mail list --folder inbox --max 20 --json
m365 mail search 'Rechnung' --folder 'Inbox/Projekte/2026' --json

m365 calendar list --start 2026-06-10T00:00:00 --end 2026-06-11T00:00:00 --json
m365 calendar get <event-id> --json
m365 calendar freebusy --schedule a@contoso.com --schedule b@contoso.com \
  --start 2026-06-10T09:00:00 --end 2026-06-10T17:00:00 --json

m365 contacts list --json
m365 drive ls --path /Reports --json
m365 sp sites contoso --json          # discover site IDs
m365 sp items <site-id> --json
```

## Writes

Before any write, confirm the mailbox/site, the target id, and the exact change.
Bodies come from a file.

```bash
# Move a message into a folder (well-known name, path or folder id). The
# message gets a NEW id — use the returned "id" for anything afterwards.
m365 mail move <message-id> --to 'Inbox/Projekte/2026' --json
# → {"moved":true,"id":"<new id>","previousId":"<old id>",…}
# "Delete" = move to Deleted Items. Nothing else deletes mail:
m365 mail move <message-id> --to deleteditems --json
# Graph backend only. recoverableitems* and searchfolders are refused.

# Send — becomes a draft automatically if a recipient is outside send_allow:
m365 mail send --mailbox agent@contoso.com \
  --to person@contoso.com --subject "Update" --body-file ./body.txt --json

m365 mail draft --to person@contoso.com --subject "WIP" --body-file ./body.txt --json

# Hidden copy (only when the user asked for one) — send, draft and reply:
m365 mail send --to kunde@extern.at --bcc chef@contoso.com \
  --subject "Angebot" --body-file ./body.txt --json
m365 mail reply <message-id> --bcc chef@contoso.com --body-file ./reply.txt --json
m365 mail reply <message-id> --body-file ./reply.txt --json
m365 mail reply <message-id> --reply-all --body-file ./reply.txt --json

# "Allen antworten, aber nur als Entwurf speichern" — never sends, keeps the
# quoted thread and its inline images, body arrives as HTML:
m365 mail reply <message-id> --reply-all --draft --body-file ./reply.txt --json
# → {"sent":false,"draft":true,"draft_id":"…","draftReason":"draft requested"}

# Inline images (e.g. signature logos) referenced from the body as cid:
m365 mail reply <message-id> --reply-all --draft --html --body-file ./reply.html \
  --inline-image "logo@sig=./logo.png" --json

m365 calendar create --subject "Sync" \
  --start 2026-06-10T10:00:00 --end 2026-06-10T10:30:00 \
  --attendee a@contoso.com --body-file ./agenda.txt --json
m365 calendar update <event-id> --subject "Renamed" --json   # only given fields change

# All-day events (Outlook "Ganztägig" — shown as a header, no time of day).
# --start/--end are DATES; --end is the last day (inclusive) and optional.
# Always pass the user's time zone, or the day can shift in Outlook:
m365 calendar create --subject "Urlaub" --all-day \
  --start 2026-06-10 --end 2026-06-12 --timezone "Europe/Vienna" --json
m365 calendar update <event-id> --all-day --start 2026-06-10 --timezone "Europe/Vienna" --json
m365 calendar update <event-id> --all-day=false \
  --start 2026-06-10T09:00:00 --end 2026-06-10T10:00:00 --timezone "Europe/Vienna" --json

# Categories (Outlook colour categories). Use the EXACT name of a category that
# already exists in the user's Outlook (e.g. "Privat"); a name not in their
# category list is still saved but shows without colour. Repeatable. Needs only
# Calendars.ReadWrite (same as create/update). `calendar list/get` return a
# `categories` array. Graph backend only — EWS refuses these flags.
m365 calendar create --subject "Zahnarzt" --category "Privat" \
  --start 2026-06-10T10:00:00 --end 2026-06-10T11:00:00 --timezone "Europe/Vienna" --json
m365 calendar update <event-id> --category "Privat" --category "Kunde" --json   # replaces the set
m365 calendar update <event-id> --clear-categories --json                       # removes all
m365 calendar delete <event-id> --json

m365 contacts add --email ada@contoso.com --given Ada --surname Lovelace --json

m365 drive upload ./report.pdf --dest Reports/report.pdf --json
m365 drive download <item-id> --out ./report.pdf --json
m365 sp download <site-id> <item-id> --out ./file.docx --json

# SharePoint / shared OneDrive writes — paths are relative to the library root.
# Upload fails if the file already exists; --overwrite replaces it on purpose:
m365 sp upload <site-id> ./rechnung.pdf --path "Team/postausgang" --json
# Move an item into an EXISTING folder of the same library (never overwrites,
# never deletes; a name clash in the target fails with 409):
m365 sp move <site-id> --path "Team/postausgang/rechnung.pdf" \
  --to "Team/postausgang/gesendet" --json
```

`m365 drive …` is the *user's own* OneDrive (`/users/<mbx>/drive`). A folder
shared to the app via `allowed_sites` (incl. someone else's OneDrive) is only
reachable with `m365 sp …` — use `sp items/download/upload/move` there.

The send guardrail also applies to `reply`/`reply-all`: recipients are read from
the original message (plus any `--bcc`), and if any is outside `send_allow` the
result is a reply-draft, not a sent reply. The JSON envelope reports `sent`/`draft` and any
`blocked` recipients.

**Reply-draft as an intent, not an accident:** `--draft` always produces the
draft, whoever the recipients are. Prefer it whenever a human is meant to review
before sending — without it, a reply to recipients that are all inside
`send_allow` goes out immediately. The draft keeps what Outlook's own "Reply
All" keeps: the quoted thread below the answer, its inline images, HTML body.

## Discovery

```bash
m365 <domain> --help          # mail | calendar | contacts | drive | sp | doctor
m365 <domain> <verb> --help   # flags for a specific verb
```

Docs and layout:

- Setup (admin): `docs/azure-setup.md`
- CLI entrypoint: `cmd/m365/`
- Command wiring: `internal/cli/`
- Auth (cert + token cache): `internal/auth/`
- Scoped Graph client (allowlist choke point): `internal/graph/`
- Domain logic + guardrails: `internal/{config,mail,calendar,contacts}/`
