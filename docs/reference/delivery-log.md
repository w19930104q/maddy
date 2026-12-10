# Delivery log

The `delivery_log` module keeps a queryable index of envelope-level delivery
results. It is intended to replace searching ordinary server logs when an
administrator needs to answer why a particular message or recipient was
rejected.

The record contains:

- Maddy message ID and processing time.
- Canonical envelope sender and recipient addresses.
- Message and recipient outcomes: `success`, `temporary_failure`,
  `permanent_failure`, `rejected`, `partial_failure`, or `aborted`.
- Stable reason category, SMTP status code and enhanced status code.
- Name of the module that produced the classified error, when available.

Message bodies, headers, authentication passwords and free-form error text are
not stored. Error classification uses protocol status codes and module names;
the raw error string is intentionally discarded.

## Configuration

Define one named module and reference it from each pipeline whose decisions
should be recorded:

```
delivery_log delivery_log {
    path delivery-log.db
    max_messages 200000
    queue_size 4096
    batch_size 256
    flush_interval 50ms
}

smtp tcp://0.0.0.0:25 {
    delivery_log &delivery_log

    tls off

    default_source {
        default_destination {
            reject 550 5.1.1 "User doesn't exist"
        }
    }
}
```

The `delivery_log` directive can also be used with an inline block inside a
pipeline, but a named module is preferable when the same database should be
shared by the SMTP and Submission endpoints.

### Directives

| Directive | Default | Description |
| --- | --- | --- |
| `path` | `$state_dir/delivery-log.db` | SQLite database path. Relative paths are resolved relative to the configured state directory. |
| `max_messages` | `100000` | Maximum number of message rows. Older messages and their recipient rows are removed first when the limit is exceeded. |
| `queue_size` | `4096` | Number of records buffered between delivery goroutines and the writer. |
| `batch_size` | `256` | Maximum number of records written in one transaction. |
| `flush_interval` | `50ms` | Maximum delay before a partially filled batch is written. |
| `debug` | `no` | Enable debug logging for the delivery-log module. |

The writer is asynchronous. Delivery hot paths only enqueue a record and do
not perform SQLite writes. Batching and WAL mode keep the write path suitable
for at least 100 messages per second without making delivery wait for disk I/O.
On graceful shutdown, pending records are flushed and the database is closed.

## Querying

Query a database file directly:

```sh
maddy delivery-log query \
    --db /var/lib/maddy/delivery-log.db \
    --to user@example.com
```

Use the configuration file and named block:

```sh
maddy --config /etc/maddy/maddy.conf delivery-log query \
    --cfg-block delivery_log \
    --from sender@example.com \
    --since 2026-12-01T00:00:00Z \
    --until 2026-12-31T23:59:59Z \
    --status rejected \
    --category recipient_unknown \
    --format json
```

Common filters:

- `--from` / `--sender`: exact canonical envelope sender.
- `--to` / `--recipient`: exact canonical envelope recipient.
- `--since`, `--until`: RFC 3339 timestamps, `YYYY-MM-DD HH:MM:SS`, or
  `YYYY-MM-DD`.
- `--status`: one of `success`, `temporary_failure`, `permanent_failure`,
  `rejected`, `partial_failure`, `aborted`, or `failure`. `failure` matches
  all unsuccessful delivery classes.
- `--category`: stable reason category.
- `--msg-id`: Maddy message ID.
- `--limit` and `--offset`: pagination using newest-first ordering.
- `--format table`, `json`, or `jsonl`.

Useful categories include `recipient_unknown`, `recipient_invalid`,
`sender_invalid`, `sender_policy_reject`, `policy_reject`, `check_rejected`,
`spf_reject`, `dkim_reject`, `dmarc_reject`, `dnsbl_reject`,
`sender_authorization`, `message_too_large`, `routing_loop`,
`authentication_failure`, `tls_required`, `mailbox_full`, `storage_failure`,
`network_failure`, `timeout`, `target_temporary`, and `unknown_failure`.

A message with several recipients may have a `partial_failure` aggregate status
while each recipient row keeps its own status and category. JSON output
includes the complete recipient list for the matched message.

## Retention and operations

Retention is based on the number of stored messages, not log file size. When
`max_messages` is exceeded, the oldest message sequences are deleted in one
transaction; recipient rows are removed through the foreign-key cascade.

The database is SQLite with WAL enabled. The query command opens it
read-only and can run while the server is running. Back up the file with the
usual SQLite backup procedure or use `sqlite3` `.backup`; copying the database
and WAL files together is also possible when the server is stopped.
