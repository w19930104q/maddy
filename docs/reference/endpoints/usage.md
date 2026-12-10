# Account usage and quota API

The `usage` endpoint exposes a read-only JSON API for per-account mailbox
usage, configured storage quotas, remaining quota, and domain rollups. It is
intended for administration panels, monitoring scripts, and operational
queries.

The endpoint reads committed statistics from the configured IMAP storage. For
`storage.imapsql`, one aggregate SQL query counts message rows and sums
`msgs.bodyLen` for all accounts. It does not scan mailbox files and does not
use a stale statistics cache. A message delivered and committed before a query
is included by that query; in-flight deliveries that have not committed are
not counted.

## Configuration

Add a top-level `usage` endpoint block and reference an IMAP storage module
that implements usage reporting.

```
storage.imapsql local_mailboxes {
    driver sqlite3
    dsn imapsql.db
}

usage tcp://127.0.0.1:9750 {
    storage &local_mailboxes

    # Quotas are byte limits. A rule with zero bytes is a real zero quota.
    # The plain form and "default" both set the fallback per-account quota.
    quota default 10G

    # Domain rules apply to all accounts in the domain and to the domain
    # rollup.
    quota domain example.org 100G

    # Account rules have the highest priority.
    quota account alice@example.org 5G

    # Optional shared-secret bearer token. If set, send:
    # Authorization: Bearer <auth_token>
    # auth_token "change-me"
}
```

Quota precedence for an account is:

1. `quota account <account> <size>`
2. `quota domain <domain> <size>`
3. `quota default <size>` or `quota <size>`

If no rule matches, `quota` is `null` in the API response and the account has
no configured byte quota. A domain rollup uses only an explicit
`quota domain` rule; a default per-account quota is not treated as a domain
aggregate quota.

Size syntax uses the same units as other maddy size directives: `K`, `M`,
and `G` are binary units (1024, 1024², 1024³). Multiple size arguments are
added, for example `10G 5M`.

The endpoint currently supports plain TCP and Unix socket listeners. Do not
expose it directly to untrusted networks; bind it to loopback, a private
management network, or place it behind a TLS reverse proxy. Set
`auth_token` when the endpoint is reachable beyond localhost.

## API

All responses are JSON. Use `?pretty=1` for indented output.

### Get the full report

```http
GET /usage
```

Query parameters:

- `account` — return only the matching account. Account comparison is
  case- and Unicode-domain canonicalized.
- `domain` — return only accounts and rollups for the canonical domain.
- `group_by` — `all` (default), `account`/`accounts`, or
  `domain`/`domains`. This controls which lists are included in the response.

Compatibility aliases are available under `/api/v1/usage`.

Example:

```sh
curl -sS http://127.0.0.1:9750/usage?pretty=1
```

Response shape:

```json
{
  "generated_at": "2026-12-10T12:00:00Z",
  "filter": {
    "account": "",
    "domain": ""
  },
  "summary": {
    "accounts": 2,
    "domains": 2,
    "messages": 3,
    "storage_bytes": 4454,
    "quota_accounts": 2,
    "over_quota_accounts": 0
  },
  "accounts": [
    {
      "account": "alice@example.com",
      "domain": "example.com",
      "messages": 2,
      "storage_bytes": 3640,
      "quota": {
        "quota_bytes": 5368709120,
        "quota_source": "account",
        "remaining_bytes": 5368705480,
        "available_bytes": 5368705480,
        "used_percent": 0.00007,
        "over_quota": false
      }
    }
  ],
  "domains": [
    {
      "domain": "example.com",
      "account_count": 1,
      "messages": 2,
      "storage_bytes": 3640,
      "quota": {
        "quota_bytes": 107374182400,
        "quota_source": "domain",
        "remaining_bytes": 107374178760,
        "available_bytes": 107374178760,
        "used_percent": 0.000003,
        "over_quota": false
      }
    }
  ]
}
```

`storage_bytes` is the sum of the RFC 822 message sizes tracked by
`storage.imapsql`, including message headers added during delivery. It is the
logical mailbox storage used for quota comparison. Compressed blob files and
SQLite pages may use different physical disk space.

When usage exceeds a quota, `remaining_bytes` is negative and
`available_bytes` is zero. `over_quota` is the authoritative boolean.

### Account list

```http
GET /usage/accounts
GET /usage/accounts?domain=example.org
GET /api/v1/usage/accounts
```

This returns the same `summary` and `accounts` fields as `/usage`.

### Domain summary

```http
GET /usage/domains
GET /usage/domains?domain=example.org
GET /api/v1/usage/domains
```

The response contains one row per domain with account count, total message
count, total storage bytes, and the explicit domain quota comparison when
configured.

### Health check

```http
GET /healthz
```

Returns `{"status":"ok"}` without requiring an auth token.

## Performance and freshness

For `storage.imapsql`, the account query uses the existing
`mboxes(uid, name)` unique index and the `msgs(mboxId, msgId)` primary key.
There is one aggregate query regardless of account count. A benchmark with
10,000 accounts and 100,000 message rows completed the SQL aggregation and
report construction in roughly 20–40 ms per iteration on the development
machine used for implementation; the 5-second target for 10,000-account
summaries has substantial margin. Actual latency depends on database size,
disk speed, concurrent writes, and the SQL backend.

Because the API queries committed data directly, its freshness is stronger
than a one-minute statistics refresh interval. The only data not represented
is work still inside an uncommitted delivery transaction.
