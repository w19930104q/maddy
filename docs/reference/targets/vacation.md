# Vacation auto-reply

The `target.vacation` module wraps an ordinary delivery target and sends
personal vacation responses for recipients that have an active schedule.

It implements the personal-responder behavior described by
[RFC 3834](https://www.rfc-editor.org/rfc/rfc3834): it uses the envelope
sender (or `Return-Path` when the module is used outside SMTP), marks replies
with `Auto-Submitted: auto-replied`, links the reply to the original
`Message-ID`, and suppresses responses to automatic messages and delivery
reports.

## Configuration

Define the module as a named top-level block and route local mail to it instead
of directly to the storage backend:

```
target.vacation vacation {
    # SQLite database used for settings, deduplication state and the
    # durable reply outbox. Relative paths are relative to StateDirectory.
    db vacation.db

    # Default: the global hostname value, then "maddy.local".
    hostname mail.example.org

    # Do not send another reply to the same recipient/sender pair for this
    # long. Default: 24h.
    dedupe_window 24h

    # Background reply workers. Default: 4.
    workers 4

    # Maximum time spent sending one reply through reply_target.
    send_timeout 30s

    # How often idle workers check the durable outbox.
    poll_interval 100ms

    # Maximum time to wait for workers during shutdown.
    shutdown_timeout 10s

    # Maximum delivery attempts for a queued reply.
    max_attempts 5

    # Initial exponential backoff. Retries use 1s, 2s, 4s, ... capped at 5m
    # with the default base.
    retry_backoff 1s

    # Skip mailing-list, bulk and common auto-response suppression headers.
    # Default: yes.
    suppress_bulk_headers yes

    # Ordinary final delivery target. The vacation reply is scheduled only
    # after this target's Commit succeeds.
    deliver_to &local_mailboxes

    # Outbound target used for vacation replies. Usually the existing
    # outbound queue so replies are persisted and retried.
    reply_target &remote_queue
}

msgpipeline local_routing {
    destination postmaster $(local_domains) {
        modify {
            replace_rcpt &local_rewrites
        }

        deliver_to &vacation
    }

    default_destination {
        reject 550 5.1.1 "User doesn't exist"
    }
}
```

The module can also be used inline:

```
deliver_to target.vacation {
    db vacation.db
    deliver_to target.imapsql {
        driver sqlite3
        dsn imapsql.db
    }
    reply_target target.smtp tcp://127.0.0.1:2525 {
        hostname mail.example.org
        starttls no
    }
}
```

## Managing user settings

Settings are stored in the module's SQLite database. The `maddy vacation`
command manages them. When using a named configuration block, pass the global
configuration path before the subcommand and the block name to the vacation
command:

```sh
maddy --config /etc/maddy/maddy.conf vacation set \
    --cfg-block vacation \
    --start '2026-12-10T00:00:00+08:00' \
    --end   '2026-12-20T23:59:59+08:00' \
    --subject 'Out of office' \
    --body-file /etc/maddy/vacation/alice.txt \
    --from-name 'Alice Example' \
    --from-address alice@example.com \
    alice@example.com
```

The `--start` value is inclusive and `--end` is exclusive. RFC 3339
timestamps and `2006-01-02 15:04:05` values are accepted; values without an
offset use the server's local time.

Other management commands:

```sh
maddy --config /etc/maddy/maddy.conf vacation list --cfg-block vacation
maddy --config /etc/maddy/maddy.conf vacation get --cfg-block vacation alice@example.com
maddy --config /etc/maddy/maddy.conf vacation remove --cfg-block vacation --yes alice@example.com
```

For scripting or tests, the database can be addressed directly without loading
the full server configuration:

```sh
maddy vacation set --db /var/lib/maddy/vacation.db \
    --start '2026-12-10T00:00:00Z' \
    --end '2026-12-20T00:00:00Z' \
    --body 'I am away until December 20.' \
    alice@example.com
```

Changes are read when each incoming message is processed, so creating,
updating or removing a schedule takes effect immediately without restarting
maddy. A schedule stops producing new replies after its end time; queued jobs
whose interval has ended are discarded by the worker.

## Deduplication and loop prevention

Deduplication keys are the normalized recipient address and the normalized
SMTP envelope sender. A SQLite transaction atomically claims the quota and
creates the reply job, so concurrent messages cannot produce two replies for
the same sender within `dedupe_window`.

The module does not reply to:

- messages with a non-`no` `Auto-Submitted` header;
- messages with an empty envelope sender or empty `Return-Path`;
- delivery status/report messages such as `multipart/report`;
- messages with `List-*` headers or bulk `Precedence` values when
  `suppress_bulk_headers` is enabled;
- common automated sender local-parts such as `mailer-daemon`, `owner-*` and
  `*-request`.

Replies are addressed to the envelope sender/return path rather than the
`From` or `Reply-To` header. Each reply contains one recipient, an
`Auto-Submitted: auto-replied` header, a generated `Message-ID`, and
`In-Reply-To`/`References` derived from the original message when available.

## Concurrency and failure handling

The SMTP acceptance path performs the normal wrapped delivery and a small
SQLite enqueue transaction. Outbound SMTP is performed by background workers
from a durable job table, so a slow or unavailable reply target does not block
normal mail receipt. Failed replies are retried with exponential backoff up to
`max_attempts`; jobs left in the processing state by a restart are returned to
the pending queue during startup.
