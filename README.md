# hubbub

**One authenticated endpoint to notify yourself, fanned out to every channel you care about.**

hubbub is a small self-hosted notification hub. A machine POSTs one JSON
notification; hubbub delivers it to your channels. Callers hold a revocable API
key and nothing else — no ntfy topics, no webhook URLs, no SMTP credentials
scattered across a dozen scripts.

Every send goes through a durable on-disk outbox, so a channel being down means
**late delivery, not lost alerts**.

```sh
curl -X POST https://hub.example.com/v1/notify \
  -H 'Authorization: Bearer nh_...' \
  -d '{"title":"Backup failed","message":"nightly borg run exited 1","priority":"high"}'
```

The same binary serves an operator dashboard and a browsable API reference:

<table>
<tr>
<td width="50%" valign="top">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/admin-dark.png">
  <img alt="The /admin dashboard listing four channels — phone over ntfy, email over smtp, sms over exec, and a paused desk-lamp — each naming the callers permitted to reach it" src="docs/screenshots/admin-light.png">
</picture>

<sub><a href="#the-dashboard"><code>/admin</code></a> — which channels are on, which callers may use them, and a Disable that pauses a channel without dropping its backlog.</sub>

</td>
<td width="50%" valign="top">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/docs-dark.png">
  <img alt="The /docs reference firing a real POST /v1/notify against the hub and showing the 200 OK body with a per-channel outcome map" src="docs/screenshots/docs-light.png">
</picture>

<sub><a href="#get-docs"><code>/docs</code></a> — the reference, rendered from this instance's own spec, with a panel that fires a real request and shows what came back.</sub>

</td>
</tr>
</table>

## Why

Every script and agent that wants to reach you normally has to know about a
specific channel and carry its credentials. Rotating an ntfy topic or a Discord
webhook then means hunting down every caller that embedded it.

hubbub inverts that. Channel credentials live in one place. Callers get their
own named key, and that key's channel list is its permission boundary. Adding a
channel is a config block; revoking a caller is deleting a line.

It is deliberately small: one static binary, flat files, a single dependency. No
database, no runtime to install, no build chain.

## Status

Early. The core vertical works end to end — authenticated notify, the outbox,
the ntfy, smtp and exec adapters, the full response contract, metrics, the
dead-man heartbeat, the served OpenAPI spec, `/v1/recent` and the `/admin`
dashboard — and is covered by tests. Not yet built: the Discord adapter,
bare-URL webhooks and per-key rate caps. See [Roadmap](#roadmap).

Expect breaking changes to config shapes before a tagged release.

## How it works

```mermaid
flowchart LR
    A["Caller<br>cron / script / agent"] -->|"POST /v1/notify<br>Bearer key"| B[hubbub]
    B --> C{{outbox<br>one spool + worker per channel}}
    C --> D[ntfy]
    C --> E["smtp<br>email, HTML + text"]
    C --> F["exec<br>your script, JSON on stdin"]
    C -.-> G["Discord<br>(planned)"]
```

A request is authenticated, validated, rate-capped, then enqueued into a
per-channel spool. Each channel has exactly one delivery worker, so its alerts go
out in order and its script never runs twice at once. The exception to the order is
an alert that has to be tried again: newer ones do not wait for it, so "recovered"
can arrive before "failed".

The HTTP handler waits a short **response window** (default 2.5s) and answers
with whatever is known by then: finished attempts report concretely, anything
still in flight reports `queued`. Retries, backoff and backlogs live *behind*
the response, so a blackholed channel can never hang a caller — the longest a
request takes is about the window, plus the time to write it to disk.

## Quick start

Requires Go 1.26+.

```sh
git clone https://github.com/ryanlewis/hubbub.git
cd hubbub
go build -o hubbub .
```

Point `example/channels.toml` at a real ntfy topic (pick an unguessable one —
on the public ntfy.sh instance the topic name *is* the secret), then:

```sh
./hubbub -config example/hubbub.toml
```

```sh
curl -s localhost:8080/health

curl -s -X POST localhost:8080/v1/notify \
  -H 'Authorization: Bearer nh_dev_key_change_me' \
  -d '{"title":"hello","message":"first message"}'
# {"result":"delivered","requestId":"r_...","channels":{"ntfy":"ok"}}
```

Fire a test send through one channel end to end, from the ops port:

```sh
curl -s -X POST localhost:2112/test/ntfy
```

On an email channel with several addresses, `ok` means at least one of them, so
look for the others in the log. The dashboard's test button says if one was refused.

The API describes itself, including the channel ids this instance has:

```sh
curl -s localhost:8080/openapi.json
```

A browser pointed at `http://localhost:8080/` gets a short human-readable
version of the same contract, `/docs` gets a browsable reference you can fire
requests from, and `/llms.txt` gets it condensed for an agent.

## Configuration

Three TOML files. All are hot-reloaded on change except `hubbub.toml`, which is
read at startup. Reloads are validate-before-swap: a broken hand-edit logs an
error and keeps the previous configuration rather than blanking your
credentials.

A hand edit is live within about four seconds: the files are read every two, and
a change loads once two reads in a row agree, so a file caught half-written is
left alone. A dashboard save is live at once, with one exception: after a channel is
disabled or deleted, the next change to `channels.toml` waits until the send that
channel was on is over, at most 18 seconds.

A blank file counts as broken, not as "remove everything", and the dashboard
will not edit one until you restore it. To remove every caller or channel by
hand, leave a comment in the file. A restart is the exception, because it has no
previous configuration to keep: a blank `keys.toml` then refuses every caller.

Messages queued for a channel you remove are dropped, with a log line. While no
channel is configured at all they are kept instead: they go out if their channel
comes back, are dropped as removed if other channels arrive without it, and
otherwise expire after `queue_ttl`.

TOML because these are files a human edits under pressure, and being able to
write down *why* a channel is parked or which machine a key belongs to — next
to the thing itself — is worth more than the config format being exotic. A typo'd
key fails the load rather than silently taking its default, and duplicate names
are rejected by the parser. Setting names match whatever their case, so `Type`
works where `type` does — but one table holding both fails the load, since
nothing says which was meant. Write them in lower case: the dashboard only edits
that spelling, and refuses a change that would add a second one. Caller and
channel ids are case-sensitive.

### `hubbub.toml`

```toml
public_port = 8080
rate_cap_per_hour = 60      # global blast-radius guard; must be >= 1
response_window = "2.5s"
queue_ttl = "6h"
spool_dir = "spool"
spool_cap_per_channel = 100
drain_pace = "2s"
attempt_timeout = "10s"
delivery_log = "delivery.log"
keys_file = "keys.toml"
channels_file = "channels.toml"

# Presence-enabled: delete the table and no ops listener comes up.
[ops]
port = 2112
bind = "100.64.0.1"         # optional; default is every interface

[heartbeat]
url = "https://hc-ping.com/..."
interval = "60s"

# Presence-enabled: delete the table and /admin is never registered.
[admin]
auth = "exe-dev"
allowed_emails = ["you@example.com"]
```

Relative paths, the defaults included, count from the directory hubbub is started
in, not from this file. Under the shipped systemd unit that is `/`, so write them in
full there: `/etc/hubbub/keys.toml`, `/var/lib/hubbub/spool`.

| Field | Default | Meaning |
|---|---|---|
| `public_port` | `8080` | Caller-facing API |
| `[ops]` | *(absent)* | Presence-enabled. Brings up a second listener for `/metrics`, `/health` and the test CTA |
| `ops.bind` | *(every interface)* | IP address the ops listener accepts on, such as the host's tailnet address. An address, not a hostname |
| `[admin]` | *(absent)* | Presence-enabled. Serves the [dashboard](#the-dashboard) on the public listener. `allowed_emails` must name at least one address — there is no "allow everyone" |
| `admin.allow_exec_channels` | `false` | Lets the dashboard write channels that name a command to run ([`exec`](#exec--a-channel-that-is-just-your-script)). Off, those are configured over SSH |
| `rate_cap_per_hour` | `60` | Global cap across all keys, on requests that pass validation: one answered `400`, `401` or `403` does not count. Must be ≥ 1 — there is no "unlimited" |
| `response_window` | `2.5s` | How long a request waits on delivery outcomes |
| `queue_ttl` | `6h` | How long an undeliverable message stays queued before it's dropped |
| `spool_cap_per_channel` | `100` | Pending messages per channel; over cap, the oldest is evicted. After you lower it, a longer backlog shrinks as new alerts arrive |
| `drain_pace` | `2s` | Gap between sends when draining a backlog |
| `attempt_timeout` | `10s` | Per-attempt timeout handed to the adapter. An email that has been handed over gets up to 60 s more for the mail server to confirm it, and the channel's queue waits meanwhile: a server that takes 40 s for each lets about 85 emails an hour through. If alerts keep coming faster than that, the backlog grows to `spool_cap_per_channel` and the oldest are dropped |
| `[heartbeat]` | *(absent)* | Dead-man's-switch ping target. Any provider works. Absent logs a startup warning — it is the only thing that notices a dead process, VM or outbound path |
| `heartbeat.interval` | `60s` | Time between pings |

Durations are strings (`"30s"`, `"2.5s"`, `"6h"`), since TOML has no duration
type. Unknown settings are rejected.

### `keys.toml` — callers and permissions

```toml
[cron]
key = "nh_..."
channels = ["ntfy", "email"]

# Mid-rotation: both keys valid until the caller is flipped over.
[backup-host]
key = ["nh_old...", "nh_new..."]
channels = ["ntfy"]
```

The `channels` list is the caller's **permission boundary and its delivery
set**. A key permitted `["ntfy","email"]` reaches both.

`key` accepts a string or an array, so rotation is add → flip → remove with no
outage window. Both map to the same caller id in the delivery log. Generate keys
from a CSPRNG (`openssl rand -hex 24`); they must be at least 16 characters.

`url_token`, `defaults` and `max_per_hour` are accepted but not used yet. At start,
and whenever a changed file is loaded, hubbub logs a warning for each caller that
sets one, and for each key that no request can match, such as one that ends in a
space. The warning gives the key's place in the list, never the key.

```toml
# A dashboard that reads the delivery log and sends nothing.
[glance]
key = "nh_..."
channels = []
recent = true
```

`recent` grants [`GET /v1/recent`](#get-v1recent) and nothing else. It is a
separate permission from sending because the log holds every caller's titles: a
send key that leaks must not also be a window onto everyone else's
notifications. A caller with `channels = []` can read and not send; the two
grants are independent in both directions.

### `channels.toml` — where credentials live

```toml
[ntfy]
type = "ntfy"
server = "https://ntfy.sh"
topic = "unguessable-topic"
token = "tk_..."

[email]
type = "smtp"
host = "smtp.mail.me.com"
port = 587
username = "you@icloud.com"
password = "app-specific-password"
from = "you@icloud.com"
from_name = "hubbub"
to = ["you@icloud.com"]

# Parked after the topic leaked. Credentials kept; re-enabling is one line.
[standby]
type = "ntfy"
enabled = false
```

#### Adapter types

| `type` | Settings |
|---|---|
| `ntfy` | `server` (default `https://ntfy.sh`), `topic` (required), `token` |
| `smtp` | `host` (required), `port`, `username`, `password`, `from` (required), `from_name`, `to` (required, a list), `tls`, `helo`, `rate_limit_cooldown` |
| `exec` | `command` (required, absolute path), `args` (a list) |

`smtp` is generic submission — iCloud, Fastmail, Gmail or a relay on localhost
are all just a `host`. It sends `multipart/alternative`: the caller's `html` (or
a mail hubbub composes from the notification) alongside `message` as the plain
part.

`tls` is `starttls` (default), `implicit` or `none`, and defaults from the port —
`465` means implicit, anything else means STARTTLS. A server that stops
advertising STARTTLS is refused rather than downgraded, because the alternative
is putting the password on the wire. `tls = "none"` with a `password` set fails
the config load: Go's SMTP client won't transmit credentials over a bare
connection, except to localhost, so the channel would look configured and fail
every send.

`rate_limit_cooldown` (default `15m`) is how long to park the channel after a
`4xx` that names a send limit, such as "too many messages" or "rate limited". A
full mailbox, a fault at the server or a bare "try again later" is retried with
the usual backoff, and holds back only its own message. SMTP has no
`Retry-After`, and the generic retry backoff tops out at five minutes — which
against a provider's daily quota is just a busier way to keep being refused. With
several addresses the channel is parked only if nobody got the mail.

With several addresses in `to`, `ok` means that the mail server accepted the mail
for at least one of them. An address it refuses does not get that alert later, not
even if the refusal was only for now: a second attempt would send everyone else a
second copy. So a server that turns a first mail away for a few minutes makes that
address miss it. Give an address that must not miss an alert a channel of its own.
There every refusal that can pass is retried.

As long as nobody has the mail, it is tried again for all of them. That is so if all
are refused and any of the refusals can pass, if the connection is lost, or if the
server puts off the whole mail with a `4xx`.

Two kinds of server need the list split into several channels. One that takes only
so many addresses per mail refuses the rest each time, so they never get anything.
One that hangs up when it refuses an address still stops the mail for all of them,
as if it had refused them all.

When the mail went out to the others, each refused address is logged on stderr with
the server's reason, and named nowhere else. The mail also counts in
[`notify_partial_deliveries_total`](#operating-it). Without `[ops]` there are no
metrics, and the log is the only sign.

For iCloud specifically: `password` must be an [app-specific
password](https://support.apple.com/en-us/102654), `from` must be your iCloud
address or a verified alias, and if auth fails with credentials you know are
right, try `username` as the part before the `@`.

#### `exec` — a channel that is just your script

`exec` runs a command you configured, so a new channel is a script plus a config
block with **no rebuild**. It is the escape hatch for the long tail: an SMS
gateway, a curl at a webhook, a light on a GPIO pin.

```toml
[sms]
type = "exec"
command = "/opt/hubbub/sms.sh"   # absolute path, always
args = ["--to", "+15550000"]
```

The command is argv, executed directly — **never `sh -c`**, and notification
content never reaches argv, so there is nowhere for an injection to live. If you
want shell semantics, the configured thing *is* a shell script.

The notification arrives as **JSON on stdin**:

```json
{
  "channel": "sms",
  "title": "disk full",
  "message": "root at 98%",
  "priority": "high",
  "tags": ["warn", "host"],
  "callerId": "cron",
  "requestId": "r_8f3ka2",
  "createdAt": "2026-07-27T09:00:00Z"
}
```

`tags` is always an array, and `createdAt` is when the message was *accepted* —
after an outage the backlog drains paced and oldest-first, so a script that says
"queued at …" beats one that implies now. There is no `html` field: exec
channels are text channels, and 128 KB of markup is nothing a shell script can
render.

The same values are also in the environment as `NOTIFY_CHANNEL`,
`NOTIFY_TITLE`, `NOTIFY_MESSAGE`, `NOTIFY_PRIORITY`, `NOTIFY_TAGS`
(comma-separated), `NOTIFY_CALLER_ID` and `NOTIFY_REQUEST_ID`, so a one-liner
never has to parse JSON. **Nothing else is inherited except `PATH`** — hubbub's
own environment is not passed through, so a script that needs a secret reads it
from a file it owns.

**Exit codes are the retry contract**, the way status codes are for the HTTP
adapters:

| Exit | Meaning |
|---|---|
| `0` | Delivered, whatever the script wrote or left running |
| `75` | `EX_TEMPFAIL` from `sysexits.h` — retry with backoff, until the TTL |
| anything else | Permanent failure; never retried |
| did not start | Retry with backoff if the cause can pass: a script that is open for writing, or a host out of file descriptors. Permanent if the command itself is wrong: the script or its interpreter is missing, has no permission or is not a program, or the path is invalid or leads back to itself |

A script killed by a signal (the OOM killer, say) is treated as retryable: that
is a statement about the host, not about the message. There is no rate-limited
exit code, because an exit status carries no not-before for hubbub to honour — a
script that knows it is throttled should exit `75` and let the backoff run.

**If the script sends in the background, `wait` for it before you exit.** An exit
`0` says that the alert was delivered, so a send that fails after that goes
unseen. A child that you do leave running should not keep the script's stderr:
start it with `2>/dev/null`. Otherwise each alert takes two seconds longer, and
then the child's stderr is closed, which can end it.

Write diagnostics to **stderr**. If the script fails for good, that becomes the
`failed: <reason>` in the response and the delivery log, folded to a single line and
clipped to 512 bytes. If the alert is tried again, the start of it is in the service
log instead, once per alert. Write as much as you like; the rest is dropped. Stdout
goes to `/dev/null`.

The per-attempt timeout (`attempt_timeout` in `hubbub.toml`) kills the **whole
process group**, so a script that shelled out to a curl against a black-holed
host cannot outlive its slot. Each channel has one serial worker, so your script
never runs concurrently with itself and needs no locking of its own.

`command` must be an absolute path. A bare name would be resolved against the
service unit's `PATH` at send time rather than your login `PATH` at edit time,
turning a config mistake into a per-message failure hours later. The path is
**not** checked at load — a missing script fails that one message permanently
rather than failing the whole file and having validate-before-swap discard an
unrelated edit.

To change a script while hubbub runs, write the new one under another name and
`mv` it over the old one. If you save it in place, the shell can read it while it
is still empty. It then does nothing and exits `0`, which counts as delivered.

Scripts run as the service user under the unit's hardening, and must **treat
stdin as data** — no `eval`. A leaked API key yields attacker-controlled text,
never command choice; that boundary only holds if the script keeps it.

Because a channel's settings name a command, **write access to `channels.toml`
is code execution as the service user**. Over SSH that changes nothing — you
needed a shell to edit the file. Through `/admin` it would, so **the dashboard
refuses to write exec channels by default**:

```toml
[admin]
auth = "exe-dev"
allowed_emails = ["you@example.com"]
allow_exec_channels = true   # default false
```

Off, the dashboard won't create an exec channel, won't rewrite another channel
into one, and won't edit an existing one's settings — all three, because the
settings editor replaces a block's whole body and gating only the create form
would be theatre. It can still pause, resume, delete, test and grant an exec
channel: those act on a command you already chose, and being able to pause a
misfiring one from a phone is worth more than the difference refusing it makes.

Turn it on if you'd rather have the convenience, knowing it makes `/admin` —
whose identity is a proxy header — a way to run code on the box. See
[SECURITY.md](SECURITY.md).

The table name is the channel id that permissions and results refer to; `type`
picks the adapter. Several instances of one type are fine. Because the id is a
stable indirection, the technology behind `email` can change without touching
any caller's permission list.

The id also names the channel's spool directory, so it must be a single safe
path component: letters, digits, `-`, `_` and `.`, up to 64 characters, and
never `.` or `..`. Anything else fails the load. One with a dot in it needs
quotes in the header, as in `["home.phone"]`; without them, TOML reads a table
`phone` inside `home`.

`enabled = false` parks a channel without deleting its credentials. Of a parked block
only the `type` is checked, so you can strip a dead channel's settings without
taking the rest of the file down with it.

**Enabling a channel grants no key anything.** New channels are deny-by-default
until a key's permission list names them, so turning on Discord never silently
starts CC-ing it on existing callers.

## API

### `POST /v1/notify`

Authenticate with `Authorization: Bearer <key>`.

```json
{
  "title": "Backup failed",
  "message": "nightly borg run exited 1",
  "priority": "high",
  "tags": ["backup", "storage"],
  "channels": ["ntfy"]
}
```

| Field | Required | Notes |
|---|---|---|
| `title` | yes | Max 256 bytes. All control characters stripped at ingest |
| `message` | yes | Max 4096 bytes. Keeps `\n` and `\t`; other control chars stripped |
| `html` | no | Max 128 KB. Rich body for channels that render one; see below |
| `priority` | no | `low` \| `default` \| `high` \| `urgent`, case-insensitive |
| `tags` | no | Max 16, each max 64 bytes. Control characters stripped |
| `channels` | no | Narrows delivery to a subset of what the key permits |

The limits are on the text itself, not on how JSON writes it: `\u0416` counts as the
two bytes of `Ж`.

**Priority is display-only.** It maps to ntfy's own priority and to an
email subject prefix (`[HIGH]`, `[URGENT]`) plus `Importance`. It never changes
which channels fire — otherwise a caller could escalate past its own permission
list with `priority: urgent`.

**`html` lets the producer own the body.** Channels that can render it do
(`smtp`); text-only channels ignore it entirely and show `message`, which is why
`message` stays required — it is the `text/plain` alternative in the mail, and
the only thing a push channel has to work with.

A fragment is wrapped in hubbub's styled shell, so `"<p>done</p>"` arrives as a
complete email. Anything starting `<!doctype` or `<html` is treated as a whole
document and used verbatim — wrapping it would nest `<html>` inside a `<body>`
and leave the result to each client's error recovery.

It is passed through as written. Control characters are stripped; no tags,
attributes or URLs are filtered. That is a deliberate trust decision: posting at
all requires a key the operator issued to a machine the operator runs, which is
the same trust that already lets a caller put arbitrary *text* in front of the
operator, and the receiving mail client is itself a sanitiser that drops scripts
and blocks remote images. Sanitising properly would mean parsing HTML, which the
Go standard library cannot do — and a parser is not worth a dependency for
content that is already trusted. **Treat "can post to this hub" as "can put
arbitrary markup in the operator's inbox"** when deciding who gets a key.

`channels` narrows, never widens, and is not silently intersected: naming a
channel the key lacks is a `403`, so a caller always knows its send didn't do
what it asked. An explicit `"channels": []` — or `null` — is a `400` rather than
a fall-through to the key's full list: a caller that computed no targets must
not fan out to everything. Unknown top-level fields are rejected with `400`, so
a caller learns its schema is stale instead of having a field quietly dropped.

### Response contract

Every outcome is explicit, because the callers are machines that must be able to
tell delivered from dropped-silently.

| Status | `result` | Meaning |
|---|---|---|
| `200` | `delivered` | Every selected channel delivered inside the window |
| `202` | `queued` | Accepted, nothing delivered yet. A **promise, not a receipt** |
| `207` | `partial` | Mixed: some channels `ok`, others `queued`, `failed` or `disabled`. Also if all are `disabled` |
| `502` | `failed` | Every selected channel failed, and hubbub will not try again |
| `429` | `rate_capped` | A valid request over the global cap. Nothing was queued; carries `Retry-After` |
| `400` / `401` / `403` | — | Malformed, or the key has no channels at all · bad credential · channel not permitted |

```json
{
  "result": "partial",
  "requestId": "r_8f3ka2...",
  "channels": { "ntfy": "ok", "email": "queued" }
}
```

Branch on the status code first, `result` second. Per-channel values are `ok`,
`queued`, `disabled`, `failed: <reason>`, or `dropped: <reason>`. For an email
channel with several addresses, `ok` means at least one of them. `requestId`
matches the delivery log, so a caller-side error report can be tied to hubbub's
own record of what happened.

A `disabled` channel was never attempted, so it is not a permanent failure: a
selection that is entirely disabled answers `207`, not `502`. That keeps it a
visible config nag instead of inviting generic 5xx retry machinery to hammer a
request that cannot succeed until `channels.toml` is edited. A channel that the key
permits and that is not in `channels.toml` is reported as `disabled` too.

`failed: outcome unknown…` means that the message may have arrived. hubbub could
not queue it, tried it once, and got nothing back that settles it: no answer
before the response window closed, a connection that broke part-way, a `5xx` from
ntfy or a proxy (other than `507`), a `4xx` from a mail server that had the whole
message, or a script that failed. Nothing more will come of it, in the log either.
A caller that sends it again may deliver it twice, and one that does not may lose
it. For an alert, send it again.

A `failed: …` that says `not queued` without `outcome unknown` did not arrive. Send
it again, unless the reason is a refusal that will not change, such as `ntfy: 403`
or `smtp: rcpt to: 550`; later, if the channel is waiting out a rate limit.

`failed: not sent, but may be queued…` is rarer. hubbub did not try it, and cannot
read the spool to see whether it is queued. If it is, it goes out later and the
log has its outcome.

A `202` is settled later in the delivery log, not over HTTP — a queued message
that eventually expires shows up there and in `/metrics`.

### `GET /v1/recent`

Recent deliveries, newest first, as JSON — built for a dashboard widget polling
every few minutes.

```sh
curl -H "Authorization: Bearer $HUBBUB_RECENT_KEY" \
  'https://hub.example.com/v1/recent?limit=2'
```

```json
{
  "items": [
    {
      "ts": "2026-08-08T09:31:02.418Z",
      "settledAt": "",
      "requestId": "r_8f3ka2...",
      "caller": "cron",
      "channel": "ntfy",
      "title": "Backup failed",
      "priority": "high",
      "outcome": "ok"
    },
    {
      "ts": "2026-08-08T09:31:02.418Z",
      "settledAt": "2026-08-08T09:33:44.902Z",
      "requestId": "r_8f3ka2...",
      "caller": "cron",
      "channel": "email",
      "title": "Backup failed",
      "priority": "high",
      "outcome": "failed: smtp: rcpt to: 550 mailbox unavailable"
    }
  ],
  "count": 2,
  "truncated": false
}
```

One item per notification **per channel** — a fan-out to two channels is two
items sharing a `requestId`. Outcomes use the same vocabulary as the send
response, and are as settled as the log knows them: a notification that answered
`202 queued` shows up here with whatever its delivery eventually was, and
`settledAt` says when that was decided (empty when the send response already had
the final outcome). `ts` is when hubbub answered the send and logged it: up to
`response_window` after it came in, and not when a retry finally landed, so a
message stays where it belongs in the timeline. Every field is always present; a
`title` is empty only when the request line has already scrolled out of the read
window and just its settled outcome remains. A test send has `test-cta` or
`admin-test` as its `caller`, and an empty `priority`.

| Parameter | Default | Notes |
|---|---|---|
| `limit` | `50` | 1–500. Outside that is a `400`, not a clamp — an answer silently cut to the maximum is indistinguishable from the log holding only that many |
| `since` | *(none)* | RFC3339. Keeps what has *changed* since then — logged after it, or settled after it |
| `channel` | *(none)* | One channel id. Not checked against the current config, since a channel deleted this morning still has history |

**To poll**, pass `since` set to the newest time you have been given, counting
both `ts` and `settledAt` of every item, and check `truncated`. After an empty
answer, keep the `since` you had. Going by `ts` alone hands an item that settled
late back on every poll until something newer comes in. Timestamps are published
at millisecond precision and compared at that same precision, so the row you
name is excluded, and whatever is logged after you asked gets a later time, so
nothing falls between two polls. The exception is a rotation of the log: what
was logged between your last poll and the rotation is in the rotated file only.

`truncated: true` means the limit cut *older* matching rows off the answer —
raise `limit` and ask again before advancing your cursor, or those rows are gone
for good. At `500`, advance all the same; what is lost then can include the late
outcome of an old item. An item you have already seen reappears if its outcome
settled since: it keeps its original `ts` and gains a `settledAt`, which is the
only way a `failed` that arrived two hours late ever reaches a cursor that has
long passed its `ts`.

**If the hub's clock is set back** by up to a minute, the log stays at its last
time until the clock has caught up. By more, the log follows the clock, and the
service log says so once, with both times. What is logged from then on comes
back on every poll, and counts towards `limit`, until you hold a time later than
any from before. Leave `since` where it is until then, and skip what you already
have: the same `requestId`, `channel` and `outcome`.

The hub knows of the step only from the last 32 MB of the log. If the log is
rotated before the clock has caught up, or the step lies further back than that,
start again without `since`, or you are given nothing until the clock has passed
yours. With a clock that had been far ahead, rotate the log and then do the
same: it ends the repeats, but what was logged up to the rotation is then in the
rotated file only.

Unknown query parameters are rejected with `400`, for the same reason unknown
body fields are: a misspelled `chanel=` that quietly returns everything is a
filter the caller believes is applied. So is a query string that does not parse,
such as `channel=%zz` or `channel=email;limit=5`. Of a parameter given twice, the
first one counts.

**This is admin-scoped, and a valid key is not enough.** Reading takes a key
granted `recent = true` in [`keys.toml`](#keystoml--callers-and-permissions), or
an operator identity on the dashboard's allowlist — so the log is also readable
from the browser already trusted with channel credentials. A key that can only
send gets a `403`, and so does an operator at an address
[the dashboard](#the-dashboard) does not answer at. Every read, except one
that ends in a `400` or `500`, is written to the delivery log — refusals with the
caller id or allowlisted operator that was turned away, if the request had either,
successful reads with the credential that was used and the query it ran. The response is
`Cache-Control: no-store, private`, like the dashboard, because it is the same
content in JSON.

The read covers the tail of the log rather than all of it, so it stays bounded
however large the file grows: at most the last 32 MB. What is older is not in the
answer, and `truncated` does not count it; it is still there for `grep`. The
window grows when it has to: most of the file may be refusals or admin lines
rather than deliveries, and a fixed window would let a scanner push every real
delivery out of view and answer a legitimate poll with silence. It is
deliberately outside the global rate cap, which exists to bound deliveries — a
poll spends no upstream quota and wakes nobody's phone, and a dashboard tab
should not be able to rate-cap the alerts it exists to display. Reads take the
log's lock only long enough to measure the file, never for the copy, so a poll
cannot hold up the notification the hub is trying to record.

### `GET /openapi.json`

The served OpenAPI 3.1 spec, on the public port and deliberately **unauthenticated**:
it describes the shape of the API, which is not a secret, so an agent can be
pointed at the base URL and discover the contract before it holds a key.

Three parts are filled in per request rather than checked into the file, because
each is a property of the deployment rather than of the API:

| Injected | Why it can't be hardcoded |
|---|---|
| `channels` enum | Channel ids are whatever the operator configured. Includes disabled ones — naming one is a `disabled` result, not an error |
| `servers[0].url` | Reconstructed from `X-Forwarded-Proto`/`-Host`. A TLS-terminating proxy in front has to send the first, or an HTTPS-only hub gives an `http://` base |
| `info.version` | Belongs to the binary, so a deployment can be identified from outside |

The spec is only worth serving if it's true, so it is asserted against the real
handler rather than reviewed by eye: `openapi_test.go` replays every example
request through the live mux, and pins the documented field set, priority enum
and status codes to what the code actually does. Adding a request field without
documenting it fails the suite.

### `GET /docs`

The browsable API reference — endpoint list, request and response schemas with
their constraints, every documented status, and a panel that fires a real
request against this hub.

It is **rendered from the spec on every load**, never maintained beside it. The
page can't document an endpoint the spec lacks or omit one it has, and the
field table is generated from the schemas rather than typed out, so a new field
appears there the moment it appears in the contract.

It is deliberately not Swagger UI, Redoc or Scalar. Those are 0.8–3.6 MB of
vendored minified JavaScript to render an API of a few endpoints — and a docs page
that takes a bearer key is the last place to want a third-party bundle, CDN-hosted or
not. Server-rendering with `html/template`, already linked in for the landing
page, adds nothing to the binary and keeps the module graph at two entries.

The **Send** button is real: on a notification hub, "try it out" means an actual
push, a line in the delivery log and one of the hourly rate cap. The panel says
so. The key is typed per session into a password field, kept in the tab, never
written to `localStorage` or a cookie, and sent to nothing but this hub — the
request is same-origin and relative, so it can't follow the spec's `servers` URL
somewhere else.

Credentials are entered here and on `/admin`, so both carry a strict
`Content-Security-Policy`: `default-src 'none'` with a per-request nonce for the
page's own inline script and style. Here `connect-src 'self'` is allowed as well.
A test asserts the nonce changes between requests — a fixed one would be no
better than `'unsafe-inline'`.

Unlike `/` and `/llms.txt`, this page *does* reflect the deployment: it renders
the spec, so it shows the configured channel ids, exactly as `/openapi.json`
already does.

### `GET /` and `GET /llms.txt`

Two unauthenticated descriptions of the same contract, for the readers who
arrive without a key: a person who opened the base URL in a browser, and an
agent handed the host and nothing else. `/` is a small self-contained HTML page
(also served at `/index.html`); `/llms.txt` follows the
[llms.txt convention](https://llmstxt.org) — markdown, served as `text/plain`
so it renders wherever it's fetched rather than prompting a download.

Both name the host they were reached on, so the `curl` example on the page is
copy-pasteable as-is, and both are pinned by tests to the status codes the spec
documents. The response contract is now written down in three places, and the
copy nobody re-reads is the one that rots.

**They describe the API, never the deployment behind it.** No channel ids, no
caller ids, no ops endpoints — the two handlers are the only ones in the package
that don't take the server, which is the cheapest way to guarantee they have
nothing to leak. `/openapi.json` is the endpoint that *does* reflect this
particular hub, and the one to point an agent at.

The page carries `noindex`: a private hub gains nothing from being in a search
index. Delete the meta tag if yours should be findable.

### Ops endpoints

Served on the ops port, which is intended to sit somewhere the internet can't
reach. That placement *is* the access control — these carry no auth of their own.

| Endpoint | Purpose |
|---|---|
| `GET /health` | Liveness: 200 with version and uptime. Also on the public port |
| `GET /metrics` | Prometheus counters |
| `POST /test/{channel}` | Fire a canned notification through one adapter, jumping the queue. Answers like `POST /v1/notify`, or `404` for an unknown channel and `409` for a disabled one. Does not count towards the rate cap |

## The dashboard

`GET /admin` edits the two things that actually change over a hub's life —
which channels are on, and which keys may use them — in a browser instead of
over SSH. It is off unless `[admin]` is configured.

It can create a caller and mint its key, edit channel grants, rotate and revoke
keys, add/enable/disable/delete a channel, edit a channel's settings, and fire
the test send. Everything it writes goes into the same `keys.toml` and
`channels.toml` you edit by hand.

Each half of the page names the other. A channel row lists the callers that may
send to it, which is the blast radius of the Delete button beside it, and a
caller's grants mark any channel that is currently paused — a grant on a
disabled channel is live config that delivers nothing. The last key a caller
holds cannot be revoked from the page: a caller with no key fails the load and
takes every other caller down with it, so deleting the caller is the operation
on offer instead.

**Authentication is an identity provider, not a login hubbub rolled itself.**
`auth = "exe-dev"` reads the `X-ExeDev-Email` header that exe.dev's proxy
injects, and bounces anonymous browsers through `/__exe.dev/login`. Only the
addresses in `allowed_emails` get in; anyone else gets a 403 that names the
address it refused, because being signed in as the wrong one of your own
accounts is the usual cause.

> **The `exe-dev` provider is only safe behind the exe.dev proxy.** It trusts a
> header, and that trust holds because the proxy strips any copy a client
> sends. Reach the port some other way — a local `go run`, a port exposed
> around the proxy — and the header is whatever the caller says it is, so the
> dashboard is whatever the caller says it is too. hubbub logs this warning at
> every start rather than leaving it to be remembered.

`auth = "tailscale"` trusts no header. For each request it asks the local
`tailscaled` (over its LocalAPI socket, `/var/run/tailscale/tailscaled.sock`)
who owns the peer address, so the identity comes from the WireGuard key that
carried the packet. Tagged nodes are refused, since they are machines rather
than people, and so is anything that isn't a tailnet peer, including a local
reverse proxy relaying a public request. That makes `/admin` tailnet-only by
construction, even if the proxy in front forgets to block it. There is no login
page to bounce to, so an anonymous request gets a `403`. `allowed_emails` holds
Tailscale login names, which are not always email addresses: a GitHub-backed
tailnet's look like `you@github`. The service user needs to reach the socket,
which `tailscaled` creates world-writable on Linux.

If `tailscaled` does not answer within two seconds, nobody has an identity: `/admin`
answers `403`, and reading the log as an operator `401`. Bearer keys go on working.
If it knows you but does not give the host's name, the Tailscale IP address still
works.

As hardening, your identity counts only at an address that is the host's own.
Open the dashboard at one of these, with the port if it needs one:

- its Tailscale IP address
- its Tailscale name, in full or just the first part: `hub.tail0123.ts.net` or
  `hub`

At any other name, such as one from your own DNS, you get a `403` that says
where to go instead, and there is no setting to add one. The refusal is written
to the delivery log. `tailscaled` is asked for the name on each request that
uses one, so a rename works at once. The same goes for reading
[`GET /v1/recent`](#get-v1recent) as an operator, but not for bearer keys, which
work at any address.

`localhost` counts too, for a port on your own device that you forward to the
hub's Tailscale address. It is no use in a browser on the hub's own machine:
that request does not come over the tailnet, so it has no identity.

```toml
[admin]
auth = "tailscale"
allowed_emails = ["you@github"]
```

`/`, `/docs` and `/admin` share a navigation bar, and the dashboard link on it
is decided per visitor: it appears for an address on `allowed_emails`, on a page
opened where the dashboard answers, and for nobody else. The first two pages are
readable by anyone who can reach the hub, so a link everyone can see would be a
dead end for them and a signpost for everyone else. They do not wait for it: if
who you are takes longer than 0.1 seconds to find out, the link is left out.

Notes on how it treats your files, since they hold every credential you have:

- **Comments survive.** Edits are line-level splices, not a decode/re-encode
  round trip, so the annotations you left next to a parked channel stay where
  they are. Untouched regions come back byte-identical. Enable, disable, grants,
  rotate and revoke keep the note after the value, and in a list they add or
  remove only the entry in question. The comment on an entry's own line goes
  with that entry, unless another one is still on that line. A comment directly
  above a `[table]` header belongs to that table, so deleting the one before it
  leaves the comment alone.
- **It cannot write a file hubbub then fails to load.** Candidates are checked
  by the real loader before anything lands; a rejected edit shows the loader's
  own error and leaves the file alone. Where an edit asks for confirmation, that
  check comes first, so you are not shown a diff that cannot be applied.
- **A one-click edit changes one setting.** Enable, disable, grants, rotate and
  revoke are refused, with the file left alone, if anything but the setting they
  name would change. The page then says to edit the file by hand.
- **A concurrent hand-edit wins.** Each page carries a content hash; if the
  file moved underneath you the save is a `409` and your change is not applied.
  A save that carries no hash gets the same answer.
- **Symlinks are followed.** If `keys.toml` or `channels.toml` is a link, or lies
  in a linked directory, a save changes the file it leads to and leaves the link
  in place. hubbub must be able to write to that file's directory; if it cannot,
  the save is refused and nothing changes. As with any save, the file keeps its
  mode and then belongs to the user hubbub runs as. If hubbub was killed during a
  save and you then point the link elsewhere before starting it again, look for a
  leftover `.hubbub-edit-*` beside the old file: it holds credentials, and is not
  cleaned up there.
- **One file in trouble leaves the other editable.** You can still revoke a key
  while `channels.toml` is unreadable, or pause a channel while `keys.toml` is.
- **An incomplete form changes nothing.** If the connection drops partway
  through sending one, or it is too large to read or not a form, the answer is
  a `400`.
- **Destructive and freeform edits show a diff first.** Nothing structural can
  detect a lost comment — a comment has no semantics — so you get to see
  `−40 +2` before you agree to it. The diff is masked as well: a bearer key
  shows as its prefix and a channel credential as `••••••••`, on the unchanged
  lines your edit sits between as much as on the changed ones.
- **A key is shown once, when it is created.** After that only a prefix. Rotate
  rather than recover.
- **Revoke removes exactly the key you chose.** Where two keys of a caller start
  alike, the page also says which each is in the file, as in "key 2 of 3 in
  keys.toml". A commented-out key is not counted. A key with a line break or a
  NUL in the part shown has to be removed by hand.
- **Some spellings are left to you.** The hub reads all of these, and the page
  refuses to edit them: a channel or caller without a `[table]` header of its own
  (such a channel is not listed either), one with a table inside it that stands
  below it, like `[dev.defaults]` below `[dev]`, and, for the one-click edits, a
  setting whose name is in quotes or capitals. With the inner table above,
  deleting is refused, and the settings of a channel are not offered for editing.
  Nor are they while `channels.toml` is not valid TOML.
- **Credentials render masked** in the settings editor; leave the mask alone to
  keep the value on disk. That holds if you add a comment beside it, move the
  line or comment it out. A save is refused, with the setting or line named, if
  a mask was altered or it is not clear which value it stands for. A block whose
  comments make that unclear from the start is not offered for editing.
- **A value on disk reaches the browser only if its setting is known to be
  public.** That goes by name, and is the same in the editor and in the
  confirmation before a change: `host`, `topic` or `channels` is shown, and a
  setting the dashboard does not know is masked like a password unless it is
  just `true`, `false` or empty. A public value that repeats a masked one in the
  same block, in the comments directly above its header or in those between it
  and the next header, is masked too; a comment with a blank line between it and
  the header below counts for the block before only. At most the first ten
  characters of a key are shown. Four things to know:
  - An error from loading the file can quote a public setting that the hub could
    not use, such as `from`, `to` or `tls`, even if its value repeats a masked
    one.
  - A credential inside a public setting, such as a password in `server` or
    `args`, is not recognised.
  - A setting or a list entry commented out on a line of its own is masked as if
    it were live, and so is quoted text in a comment inside a masked list. If a
    commented-out setting is not valid TOML, say for a note after its value,
    the quoted text after its name is masked in most cases, whatever the
    setting. Other comments are shown as written, and that includes one after a
    live setting: in `password = "new" # was "old"`, `old` is shown. Do not keep
    old credentials in comments.
  - A new value you type comes back once, in the confirmation form that applies
    it.
- **Every change is logged** to the delivery log as `kind: "admin"`, with the
  address that made it, and counted in `notify_admin_changes_total`.

It will not rename a channel (that reads to the outbox as *channel removed*, which
settles the backlog and deletes the spool), nor edit `hubbub.toml` (read once at
startup, so an edit would silently not apply until a restart). It shows which callers
may read the delivery log, but `recent` is granted by hand in `keys.toml`.

## Delivery guarantees

- **At-least-once.** A caller that times out and retries may double-send. The
  cost of a duplicate is a second phone buzz; the cost of a lost alert is worse.
- **Stopping lets a send finish.** One that is under way when the hub stops is
  given its full `attempt_timeout`, up to 30 seconds; when its channel is
  disabled or removed, up to 15 seconds. What the upstream answers is what gets
  recorded. Only a send that outlasts that is cut off, and it is sent again if
  its channel is still there. The longer wait for a mail server to confirm an
  email is not part of this, so an email cut off in it may arrive twice. Until
  that send is over a stopping hub goes on accepting alerts: they get the usual
  `202` with `queued`, and go out after the restart.
- **Nothing is dropped without a log line.** Expiry, eviction, corruption and
  channel removal each write a terminal record with the request id. Such a line
  says that hubbub gave the message up, not that it never arrived: an earlier send
  that was cut off or got no clear answer may have delivered it.
- **An alert that cannot be queued is tried once.** If the spool cannot be
  written, on a full disk say, the channel gets one direct send within the
  response window and the caller is told how it ended. There is no retry and never
  a `202`. It is not sent if the channel is waiting out a rate limit, or is busy
  until the window closes. A send that has no answer by then is cut off, so a slow
  channel can take the alert and still be reported as `failed: outcome unknown`.
  So can one whose connection breaks. A channel whose spool directory could never
  be made gets no direct send. What is already queued stays queued.
- **A channel outage is late delivery, not loss.** Messages queue through the
  outage, bounded by `queue_ttl` and `spool_cap_per_channel` (evict-oldest — fresh
  news beats stale news), and drain paced and oldest-first on recovery, apart from
  those still waiting for their next try. Setting the clock back does not make them
  wait for it to catch up.
- **Retries stay on the same channel.** Timeouts and network errors are retried with
  backoff, and so is a refusal that can pass: a `5xx` from ntfy, a `4xx` from a mail
  server, exit `75` from a script. Any other refusal is final. The service log has the
  reason for the first retry of each alert. There is no cross-channel fallback — that
  would bypass the permission boundary.
- **A rate limit parks the whole channel.** After a `429` nothing is sent on that
  channel, test sends included, for as long as `Retry-After` asks: at least 30s,
  at most `queue_ttl`. An alert that has less time left than that expires without a
  second try. For email the wait is `rate_limit_cooldown`, within the same limits.
  New alerts are `queued` meanwhile and still expire on time, other channels carry
  on, and a restart does not end the wait. Changing the channel's own settings does, but not
  if you change them while the hub is down, or if the hub restarts while the
  channel is disabled. Then change a setting while the channel is enabled. A clock
  that is set forward, or a suspend, can end the wait early. Alerts that were
  refused more than once lose their place: they go out after the others, and can
  expire if the channel stays at its limit.
- **Adapters fit the message to the channel**, truncating with a marker rather
  than letting the channel reject an over-length body. ntfy takes slightly less
  than the API does: a message of exactly 4096 bytes, or a long one dense with
  quotes, backslashes or newlines, arrives there with its end cut. The sizes are
  ntfy's defaults whatever the server is set to: one run with a smaller
  `message-size-limit` can still refuse, and a larger one is not made use of.

## Operating it

**Metrics** (`/metrics`) are monotonic counters, so each consumer computes its
own windows:

```
notify_requests_total{outcome="delivered"}
notify_deliveries_total{channel="ntfy",outcome="ok"}
notify_partial_deliveries_total{channel="email"}
notify_auth_failures_total
notify_recent_reads_total{outcome="ok"}
process_start_time_seconds
```

Delivery-log reads are counted apart from sends, and a key refused for lacking
the `recent` grant counts as `notify_recent_reads_total{outcome="forbidden"}`
rather than an auth failure — that counter is for spotting someone guessing
credentials, and a dashboard configured with a send-only key is not that. An
operator refused for the address they used counts the same way.

`notify_partial_deliveries_total` counts emails that some of a channel's addresses
got and others were refused. Every configured channel has it from the start, at 0,
so an alert can wait for it to rise. In Prometheus:

```yaml
- alert: HubbubAddressRefused
  expr: increase(notify_partial_deliveries_total[1h]) > 0
```

The address and the reason are in hubbub's own log at that time. The counter starts
at 0 again with each start of the hub. So the rule misses a refusal that comes just
before a stop, or before the first collection after a start. The log has those too.

Label values are channel ids and outcomes only — never caller ids or payload
content.

**The delivery log** is JSONL, one line per notification as it is answered plus
a terminal line for anything that settles later, and separate lines for auth
failures, rate caps, dashboard changes and delivery-log reads (`kind: "read"`,
carrying the caller or operator that read it and the query they ran — reading
everyone's notifications is worth attributing, the same as changing a grant). It
is append-only and greppable; give it a `logrotate` unit, since an unbounded log
filling a small disk is itself a silent failure. A write cut short by a full
disk or a crash leaves a piece of a line in the file for good; the next record
starts on a line of its own, and a script that reads the file should skip the
piece, as `/v1/recent` does.

Rotate it with **`copytruncate`**. hubbub opens the log once at startup and holds
that descriptor, so the default rename-and-create rotation leaves it writing into
the rotated-away file: the new `delivery.log` stays empty while terminal
outcomes disappear into a file that the next rotation compresses or deletes.
`copytruncate` keeps the descriptor valid. [`GET /v1/recent`](#get-v1recent)
reads back through that same descriptor rather than re-opening the path, so it
shows what the hub is actually writing either way.

```
/var/lib/hubbub/delivery.log {
    weekly
    rotate 8
    compress
    copytruncate
    missingok
    notifempty
}
```

**The dead-man's switch**, if configured, pings an external service on a timer —
and each tick is gated on hubbub probing its own public listener. A bare timer
attests only that the process is alive; the self-probe makes the ping attest
that it is *serving*, so a wedged listener trips the switch instead of staying
invisibly green. Process death, host death and lost outbound connectivity all
stop the pings by construction.

Channel-level failure is deliberately *not* the dead-man's job — one broken
channel shouldn't declare the whole hub dead. That's what `/metrics` and the
test CTA are for.

**The habit worth keeping:** end every `channels.toml` edit by firing
`POST /test/{channel}` and watching the notification arrive. It's the only check
that catches a typo'd topic delivering cheerfully into a stranger's channel, or
a push that the upstream accepted but your phone never showed.

## Deployment

One static binary and three files. Build it on your laptop and copy it up:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags -w -o hubbub .
```

`CGO_ENABLED=0` makes it static: without it, a build on Linux with a C compiler
gives a binary that needs a matching C library on the host. A static hubbub
looks up host names itself, from `/etc/hosts` and DNS. The other two flags leave
out the paths of your machine and the debugger's data, about 4 MB. Stack traces
stay complete.

`deploy/` has a systemd unit, an idempotent `install.sh` (system user,
binary swap with `hubbub.prev`, unit, `/health` check with rollback) and a
Caddy route for a host behind a TLS-terminating proxy. None of it names a
host; the config files stay yours to write.

Checklist for a real deployment:

- A supervisor (systemd unit) with restart-on-failure and start-on-boot
- If `[admin]` is enabled, a config **directory** the service may write to. The
  dashboard saves by writing a temp file next to the real one and renaming, so
  write permission on the files alone is not enough. Sandboxing is the usual
  thing in the way: under systemd's `ProtectSystem=strict` every save fails with
  *read-only file system* until the directory is named in `ReadWritePaths=`. If
  the files are symlinks, that goes for the directory they lead to
- `logrotate` for the delivery log, with `copytruncate` — the log descriptor is
  held open, so rename-and-create rotation silently orphans every later line
- The ops port bound somewhere the internet cannot reach
- A dead-man's-switch ping target configured
- An **encrypted off-host backup of `keys.toml` and `channels.toml`** — they are
  the only state that hurts to lose, and losing them means re-issuing every
  caller's key and re-finding every webhook URL
- A first test-CTA fire against every enabled channel

Alerting built on hubbub's metrics must not route *through* hubbub. That
circular dependency is how a notification system fails silently.

## Development

```sh
go build ./...
go test ./...
go test -race ./...
go vet ./...
```

Two rules the codebase holds to:

1. **Effectively stdlib.** The only dependency is `BurntSushi/toml`, which is
   itself dependency-free, so the whole module graph is two entries. Anything
   further needs a real justification: the `exec` adapter is the
   extension point for new behaviour, not third-party libraries.
2. **Platform-agnostic core.** Anything tied to a specific host or provider is an
   adapter or a config value, never baked into the core.

## Roadmap

- [x] `POST /v1/notify`, ntfy adapter, per-key channel permissions, global rate cap
- [x] Outbox delivery engine — spool, serial workers, wait-window responses
- [x] JSONL delivery log, `/health`, `/metrics` + ops port, test-send CTA
- [x] Self-probing dead-man's-switch heartbeat
- [x] `GET /openapi.json` — served spec so an agent can be pointed at the base
      URL, plus `/`, `/docs` and `/llms.txt` for readers who arrive without a key
- [x] `smtp` adapter — email as `multipart/alternative`, with an optional
      caller-supplied `html` body
- [x] `exec` adapter — shell-out channels, no rebuild required
- [ ] Discord adapter
- [ ] Per-key rate caps and idempotency keys
- [ ] Bare-URL webhooks (`POST /hook/<token>`) for senders that can't set headers
- [x] `/admin` dashboard — keys, grants and channel settings in a browser,
      behind a pluggable identity provider (`exe-dev`, `tailscale`)
- [x] `GET /v1/recent` — a delivery-log view, on its own read grant

## Prior art

[Apprise](https://github.com/caronc/apprise-api) is the closest off-the-shelf
option and fans out to far more services, but has no authentication by design —
you bolt it on with a reverse proxy, with no per-key issue and revoke.
[ntfy](https://ntfy.sh/) is a delivery target rather than a fan-out hub, and is
hubbub's first adapter. [Novu](https://novu.co/) is real notification
infrastructure and considerably more than a personal hub needs.

## Security

[SECURITY.md](SECURITY.md) is where to report a vulnerability, and it also
states the four things a deployment has to provide that hubbub cannot enforce
for itself — TLS in front, an unreachable ops port, a proxy that strips its own
identity headers, and config files only the service user can read.

## Licence

[MIT](LICENSE).
