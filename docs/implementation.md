# Implementation

This section is for developers: where each feature lives, and how a request travels through the code.

## Overview

cbshare is one Go program. It serves a small single-page web application (plain HTML, CSS and JavaScript, embedded in the executable) and a JSON API, over HTTPS. Everything persistent is in one encrypted SQLite file; everything about who is signed in is kept in memory.

```mermaid
flowchart LR
    B["Browser<br/>runs index.html, app.js, style.css<br/>served from web/static"]
    subgraph cbshare["cbshare executable"]
        direction LR
        M["Middleware<br/>security headers, same origin"] --> R["Routes + session checks<br/>withSession / withUser / withAdmin"]
        R --> H["Handlers<br/>auth, chat, events, admin"]
        H --> A["auth<br/>sessions, lockout, TOTP<br/>(in memory)"]
        H --> S["store<br/>encrypted SQLite"]
        H --> E["hub<br/>wakes event streams"]
    end
    B -- "HTTPS: JSON API, Server-Sent Events" --> M
    S --> F[("cbshare.db<br/>settings, messages, files")]
```

## Repository layout

```text
cmd/cbshare/          entry point: startup sequence, console output
  main.go              parse config, open or create the database, load TLS, serve
  main_test.go         end-to-end test of the built binary
internal/
  config/            settings: defaults < YAML file < flags; LAN IP detection
  crypto/            key derivation and display format, password hashing, PINs, tokens
  store/             encrypted SQLite database: settings, users, messages, files, retention
  tlsutil/           self-signed certificate (kept in the database) or your own
  auth/              building blocks without HTTP: lockout, sessions, TOTP secrets
  server/            HTTPS server and JSON API
    server.go          Server type, routes, startup and shutdown, JSON helpers
    security.go        security headers, same-origin and anti-CSRF checks
    auth.go            setup (PIN, admin QR code), sign-in, session middleware
    users.go           user management by the admin: create, new QR code, revoke, delete
    chat.go            messages and files
    events.go          live updates (Server-Sent Events)
    admin.go           admin unlock, moderation, the admin's own QR code
web/
  embed.go           embeds static/ into the executable
  static/            the front end: index.html (all screens), app.js, style.css
docs/                user documentation (MkDocs site)
.github/workflows/   CI (tests, builds), release, documentation site
```

Dependencies only go "downwards": `server` uses `auth`, `store`, `crypto`, `config` and `web`; `auth` uses `crypto` for random tokens; `config`, `crypto`, `store` and `tlsutil` depend on no other cbshare package. Only `server` knows about HTTP. `cmd/cbshare` assembles everything (and passes the store to `tlsutil` to keep the certificate).

## Startup sequence

`run()` in [cmd/cbshare/main.go](https://github.com/pycloux/cbshare/blob/main/cmd/cbshare/main.go):

1. **Configuration.** `config.Parse` starts from `config.Default()`, applies the YAML file given with `--config`, then only the flags actually typed. The bind address is auto-detected if not set.
2. **Database.**
   - First start (`--password`): `crypto.DeriveKey` derives a 256-bit key from the password, a random salt and the time, `store.Create` creates the encrypted file, and an Argon2id hash of the password is saved for the admin unlock. The key is printed once.
   - Restart (`--key`): `crypto.DecodeKey` checks the key's checksum, and `store.Open` decrypts the database (a wrong key is detected immediately).
3. **TLS.** `tlsutil.Load` uses your certificate, or reuses the self-signed one stored in the database, or creates and stores a new one.
4. **Server.** `server.New` looks for the admin account in the database. If there is none, setup has never been done, and it generates the setup PIN that `main` prints.
5. **Serve** until Ctrl+C or SIGTERM, then shut down gracefully (open event streams are closed first).

## How a request is handled

```text
securityHeaders      adds CSP, nosniff, frame and referrer policies to every response
 └ sameOrigin        rejects state-changing requests coming from another site
    └ ServeMux       routes "METHOD /path" to a handler
       └ withUser      finds the session from its cookie (every session belongs to a user)
                        and checks the anti-CSRF token, or
          withAdmin     also requires the admin account with admin rights unlocked
          └ handler    validates input, calls store / auth, writes JSON
             └ changed()  after a write: bumps the chat revision, wakes event streams
```

Handlers read the session with `sessionFrom(r)`. Errors are always JSON: `{"error": "sentence to show", "code": "stable_identifier"}`. The front end displays `error` and reacts to `code` (for example `unauthenticated` returns to the sign-in screen).

## Authentication

```mermaid
sequenceDiagram
    participant Op as Operator console
    participant B as Browser
    participant S as Server
    Op->>S: cbshare --password …
    S-->>Op: database key + setup PIN
    Note over B,S: First-time setup (once)
    B->>S: POST /api/setup/pin {pin}
    S-->>B: QR code of the admin account (+ setup cookie)
    B->>S: POST /api/setup/confirm
    S->>S: create the user "admin" with that secret
    Note over B,S: The admin adds users
    B->>S: POST /api/admin/users {name}
    S-->>B: the user's QR code, shown once
    Note over B,S: Every visit
    B->>S: POST /api/login {username, 6-digit code}
    S-->>B: session cookie + CSRF token
    B->>S: chat requests (cookie + X-CSRF-Token)
```

- **One secret per user** ([internal/auth/totp.go](https://github.com/pycloux/cbshare/blob/main/internal/auth/totp.go), [internal/server/users.go](https://github.com/pycloux/cbshare/blob/main/internal/server/users.go)): a valid code proves who someone is, and the account name is shown next to their messages. `handleLogin` checks the code against the named user's secret only; an unknown name is checked against a dummy secret, so every failure looks the same. `RecordLogin` ([internal/store/users.go](https://github.com/pycloux/cbshare/blob/main/internal/store/users.go)) then decides, on the account as it is at that moment, and refuses a code of a time step the user already signed in with. A new QR code waits 24 hours for its first sign-in (`firstSignInWindow`), then expires (`expireEnrolments`, also run by the janitor).
- **Sessions** ([internal/auth/sessions.go](https://github.com/pycloux/cbshare/blob/main/internal/auth/sessions.go)) live only in memory. Each has a random token (in an HttpOnly cookie), a CSRF token, the user's id and name, whether it is the admin account, an admin-rights flag, and a `Done` channel closed when it ends. `EndUser` ends all of one user's sessions when their access changes. `accessMu` ([internal/server/server.go](https://github.com/pycloux/cbshare/blob/main/internal/server/server.go)) makes such changes final: a handler that writes checks its session again under it (`holdSession`, `holdAdmin`), after reading the request. Requests marked `touch` reset the 6-hour inactivity timer; background requests (polling, event stream) don't.
- **Lockout** ([internal/auth/limiter.go](https://github.com/pycloux/cbshare/blob/main/internal/auth/limiter.go)) counts failures per IP, and for the server as a whole, for the PIN, the code and the admin password. A success clears only the failures its IP made on the same account or credential. Each check first reads the request, then reserves an attempt (`beginAttempt` in [internal/server/auth.go](https://github.com/pycloux/cbshare/blob/main/internal/server/auth.go)), which counts against both limits until it is settled as a failure (`authFailed`, which also posts a system message with the IP), a success, or cancelled; so parallel requests cannot get more guesses checked than allowed. Admin password checks (Argon2id) also wait for one of two slots (`acquireHashSlot` in [internal/server/admin.go](https://github.com/pycloux/cbshare/blob/main/internal/server/admin.go)), which bounds CPU and memory use.
- **Admin** ([internal/server/admin.go](https://github.com/pycloux/cbshare/blob/main/internal/server/admin.go)) is a flag on a session of the admin account, set after checking the password hash; other accounts are refused before the password is checked. **Rotation** replaces the admin's own secret in two steps (show, then confirm) and ends only the admin's sessions.

## Data model

All in the encrypted database ([internal/store](https://github.com/pycloux/cbshare/tree/main/internal/store)):

| Table | Content |
| --- | --- |
| `settings` | key/value: `admin_password_hash`, `tls_cert_pem`, `tls_key_pem` |
| `users` | `id`, `name`, `name_key` (lower case, unique), `is_admin` (one row at most), `status` (`pending`, `active`, `revoked`, `expired`), `totp_secret` (erased once revoked or expired), `enrol_expires_at`, `created_at`, `activated_at`, `last_login_at`, `last_totp_step` (30-second step of the last code used) |
| `messages` | `id`, `kind` (`text`, `file` or `system`), `user_id` (NULL for system messages and deleted users), `author`, `body`, `created_at`, `edited_at` |
| `files` | `message_id`, `name`, `mime`, `size`, `data` — deleted with their message |

**Retention:** every insert runs in a transaction that also deletes all but the newest `max_messages` text and file messages or, for a system message, all but the newest `max_system_messages` system messages; their files go with them through `ON DELETE CASCADE`.

**Ownership:** a message belongs to its `user_id`, not its name, since a deleted user's name can be reused. `loadOwnMessage` in [internal/server/chat.go](https://github.com/pycloux/cbshare/blob/main/internal/server/chat.go) allows edit and delete for that user or the admin; system messages can only be deleted, by the admin. Deleting a user sets `user_id` to NULL (`ON DELETE SET NULL`): the message stays, marked `authorDeleted`.

**Schema version:** `PRAGMA user_version` is 3. Databases in the old shared-code format (version 1, written only by cpsync v0.2, the project cbshare grew out of) are refused with `store.ErrOldSchema`; there is no migration.

## Live updates

The server keeps a **revision** number that `changed()` increments after every write. Browsers never receive message data through live updates, only the revision; when it differs from theirs, they fetch the whole list with `GET /api/messages`. So there is one way of loading messages, shared by both modes:

- **SSE mode** (default): `GET /api/events` keeps a stream open. The `hub` in [internal/server/events.go](https://github.com/pycloux/cbshare/blob/main/internal/server/events.go) wakes each stream on change; the stream sends `event: rev`. When the session ends, it sends `event: logout`.
- **Polling mode** (`--mode polling`): the browser calls `GET /api/messages?since=<rev>` every few seconds and gets `{"unchanged": true}` when nothing changed.

## Front end

[web/static/app.js](https://github.com/pycloux/cbshare/blob/main/web/static/app.js) is organised in sections (API, screens, setup and sign-in, chat, live updates, rendering, composer, admin). The key ideas:

- **[index.html](https://github.com/pycloux/cbshare/blob/main/web/static/index.html) holds every screen**; `show()` displays one. `route()` asks `GET /api/state` which one to show, so the server is always the source of truth.
- **`api()`** wraps `fetch`: it sends the CSRF token, parses JSON, throws `ApiError`, and returns to the sign-in screen on a 401.
- **`render()`** updates the message list in place, rebuilding only messages whose version changed and leaving a message being edited alone. Text is always inserted with `textContent`, never as HTML.
- **[style.css](https://github.com/pycloux/cbshare/blob/main/web/static/style.css)** defines colour tokens as CSS variables, with dark-mode overrides. The eight `--cable-N` colours identify authors.

The Content Security Policy forbids inline scripts and styles, so all behaviour lives in `app.js` and all styling in `style.css`.

## HTTP API

All endpoints return JSON. "Session" means a valid session cookie; state-changing requests with a session also need the `X-CSRF-Token` header, and JSON bodies need `Content-Type: application/json`.

| Method and path | Access | Purpose |
| --- | --- | --- |
| `GET /api/health` | anyone | Liveness check and version |
| `GET /api/state` | anyone | Which screen to show, limits, mode, your session's CSRF token |
| `POST /api/setup/pin` | anyone, before setup | `{pin}` → QR code and secret of the admin account |
| `POST /api/setup/confirm` | the browser that entered the PIN | Create the admin account, end setup |
| `POST /api/login` | anyone, after setup | `{username, code}` → session cookie and `csrf`; one `invalid` error for every failure |
| `POST /api/logout` | anyone | End the session |
| `GET /api/messages[?since=rev]` | session | Message list and revision, or `{unchanged: true}` |
| `POST /api/messages` | session | `{text}` → new message |
| `PUT /api/messages/{id}` | author or admin | `{text}` → edited message |
| `DELETE /api/messages/{id}` | author or admin | Delete a message and its file |
| `POST /api/files` | session | Multipart `file` and optional `caption` → new message |
| `GET /api/files/{id}` | session | Download a file |
| `GET /api/events` | session | Server-Sent Events: `rev`, `logout` (SSE mode only) |
| `POST /api/admin/login` | admin account | `{password}` → admin rights for this session (`admin_only` for other users) |
| `POST /api/admin/logout` | session | Drop admin rights |
| `POST /api/admin/rotate` | admin | Show a new QR code for the admin account (not active yet) |
| `POST /api/admin/rotate/confirm` | admin | Switch to it; only the admin's sessions end |
| `POST /api/admin/rotate/cancel` | admin | Keep the current code |
| `GET /api/admin/users` | admin | Users with status, dates and open sessions; `count` and `max` |
| `POST /api/admin/users` | admin | `{name}` → the user and their QR code (shown once); `invalid_username`, `name_taken`, `user_limit` |
| `POST /api/admin/users/{id}/qr` | admin | New QR code for a user: the old one stops working, their sessions end |
| `POST /api/admin/users/{id}/revoke` | admin | Revoke a user's access; their sessions end |
| `DELETE /api/admin/users/{id}` | admin | Delete a user; their messages stay |

## Tests

| Where | What |
| --- | --- |
| `internal/*/..._test.go` | Unit tests of each package (key format, lockout rules, retention, certificates, …) |
| `internal/server/*_test.go` | API tests against a real server with real cookies; helpers in [harness_test.go](https://github.com/pycloux/cbshare/blob/main/internal/server/harness_test.go) |
| `cmd/cbshare/main_test.go` | Builds the binary and runs first start, setup, sign-in, restart with the key |
| [`tests/e2e`](https://github.com/pycloux/cbshare/tree/main/tests/e2e) | External tests in Python (pytest + Playwright): the test plan's cases against the built program and real browsers, named by case ID |
| [`tests/manual-plan.md`](https://github.com/pycloux/cbshare/blob/main/tests/manual-plan.md) | The cases a machine can't check (real phones, Windows, arm64, screen readers, the real 24-hour QR window), run by hand before each release |

Run the Go tests with `make test` (race detector included) or `go test ./...`; CI runs them on Linux and Windows. The external tests are described in [tests/e2e/README.md](https://github.com/pycloux/cbshare/blob/main/tests/e2e/README.md); CI runs their P1 cases on every pull request, and every release runs them all. The few cases that need a person (real phones, Windows, arm64) are in the [manual test plan](https://github.com/pycloux/cbshare/blob/main/tests/manual-plan.md).

## Common changes

- **New setting:** follow the checklist at the top of [internal/config/config.go](https://github.com/pycloux/cbshare/blob/main/internal/config/config.go).
- **New endpoint:** add the handler to the matching file in `internal/server`, register it in `routes()` in [internal/server/server.go](https://github.com/pycloux/cbshare/blob/main/internal/server/server.go) with the right access wrapper, call `s.changed()` if it modifies the chat, and add a test.
- **New screen or button:** add the markup to `index.html`, the behaviour to the matching section of `app.js`, and styles to `style.css` using the existing tokens.

