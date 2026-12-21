# On-premise Exchange (EWS) backend

For organizations whose mail lives on a **local Exchange server** rather than in
Microsoft 365, `m365` can talk **EWS** (Exchange Web Services) instead of the
Graph cloud API. Select it with `backend = "ews"` in `config.toml`.

> **Status: preview (validated against fixtures, not yet a live server).**
> Implemented on EWS: **mail** (`list`, `read`, `search`, `send`, `draft`,
> `reply`, `attachments`, `get-attachment`), **calendar** (`list`, `get`,
> `create`, `update`, `delete` — not yet `--all-day` or `--category`/`--clear-categories`), and **`mail watch poll`** (via SyncFolderItems).
> Not yet: `--attach` on `send`/`draft`/`reply` (Graph-only; refused up front).
> Not implemented: `calendar freebusy`/`find-times` (need the EWS
> GetUserAvailability service — deferred), `contacts`, and `drive`/`sp`
> (SharePoint/OneDrive are cloud-only and do not exist on on-premise Exchange).
> These return `operation not supported by this backend`.

## How it differs from the cloud (Graph) backend

| | Graph (cloud) | EWS (on-premise) |
| --- | --- | --- |
| Auth | app-only certificate (no secret) | **NTLM** with a domain **service account** (password) |
| Mailbox scoping | RBAC for Applications | **ExchangeImpersonation** (service account impersonates each mailbox) |
| Reachability | `graph.microsoft.com` | your EWS endpoint must be reachable (published externally **or** via VPN) |

`mail folders`, `mail move` and `--folder` on `mail list`/`search` are
Graph-only; on EWS they report `operation not supported by this backend`
(rather than silently listing the inbox). EWS move will not be added without a
separate decision.

The `allowed_mailboxes` allowlist is enforced exactly as on the cloud path — an
out-of-scope mailbox is refused before any network call.

## Configuration

```toml
backend           = "ews"
ews_url           = "https://mail.example.com/EWS/Exchange.asmx"
ews_user          = "EXAMPLE\\svc-agent"   # DOMAIN\user, or a UPN svc-agent@example.com
ews_password_file = "/etc/m365/ews.pass"   # 0600 file holding ONLY the password
default_mailbox   = "agent@example.com"
allowed_mailboxes = ["agent@example.com", "*@example.com"]
```

The password is read from `ews_password_file` (a `0600` file) — never put it in
`config.toml` or on the command line.

## What the Exchange admin must provide

1. A **domain service account** for the agent.
2. The **ApplicationImpersonation** RBAC role for that account, scoped to the
   mailboxes the agent may read (this is what lets it impersonate them via EWS).
3. An EWS endpoint reachable from where the agent runs (published or via VPN).

## Verify

```sh
m365 --config config.toml mail list --max 5
m365 --config config.toml mail read <message-id>
m365 --config config.toml mail search "subject:invoice"
m365 --config config.toml mail send --to user@example.com --subject Hi --body-file ./msg.txt
```

`send` honours the same `send_allow` guardrail as the cloud backend: a recipient
outside the allowlist downgrades the message to a draft for review.

```sh
m365 --config config.toml calendar list --start 2026-06-29T00:00:00 --end 2026-07-06T00:00:00
m365 --config config.toml mail watch poll --hook-url http://127.0.0.1:18789/hooks/m365 --hook-token <secret>
```

`mail watch poll` uses EWS SyncFolderItems (IdOnly); the opaque SyncState is
the cursor, persisted per mailbox under the config directory. EWS runs the v2
watch engine (state file `<mailbox>__<folder>.v2.json`) with a circuit breaker
that honours Exchange's `ErrorServerBusy` backoff, and yields to the agent's
own commands; see [watch.md → EWS](watch.md#ews-on-premise-exchange). An
existing v1 state file is migrated like on Graph (IDs-only re-prime, v1 file
left untouched). `--include-changed` / `--include-deleted` still use v1.

Interactive commands that hit `ErrorServerBusy` wait the server's backoff once
if it is at most 10 s and retry once; otherwise they fail with
`Exchange is busy (ErrorServerBusy), retry in N s`.

A `401` error means the service account credentials or impersonation rights are
wrong; an EWS `ResponseCode` (e.g. `ErrorImpersonateUserDenied`) points at the
RBAC scoping.
