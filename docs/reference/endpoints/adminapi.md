# adminapi

The `adminapi` endpoint exposes an authenticated HTTP JSON API for online
management of managed domains and aliases. Changes are written to the
`table.directory` data file and immediately update the routing snapshot used by
the message pipeline. The server does not need to be restarted.

The API is intended for administrators. It must be configured with a strong
token and should normally listen on loopback or a Unix socket, or be placed
behind a TLS-protected reverse proxy.

## Configuration

```
table.directory admin_directory {
    data_path /var/lib/maddy/directory.json
}

adminapi tcp://127.0.0.1:18080 {
    directory &admin_directory

    # Either configure one token directly:
    admin_token "replace-with-a-long-random-token"

    # Or list several tokens:
    # admin_tokens "token-one" "token-two"

    # Or read one token per non-comment line from a 0600 file:
    # admin_token_file /etc/maddy/adminapi-token
}
```

At least one token source must be configured. Requests are authenticated with
one of:

- `Authorization: Bearer <token>`
- HTTP Basic authentication where the password is the admin token
- `X-Admin-Token: <token>`

Token comparison uses a constant-time comparison. Failed authentication returns
`401 Unauthorized`.

The endpoint supports the usual `tls` block and `tls+tcp://...` endpoint form
when HTTPS is required directly. For local automation, `unix:///run/maddy/adminapi.sock`
is also accepted by the endpoint parser.

## HTTP API

The canonical API prefix is `/api/v1`. The same routes are also mounted under
`/admin` for deployments that prefer that prefix.

### Domains

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/domains` | List domains with alias counts. |
| `POST` | `/api/v1/domains` | Create a domain. |
| `GET` | `/api/v1/domains/{domain}` | Get one domain. |
| `PUT`, `PATCH` | `/api/v1/domains/{domain}` | Rename a domain. |
| `DELETE` | `/api/v1/domains/{domain}` | Delete a domain and, by default, its aliases. |

Create a domain:

```sh
curl -sS -X POST http://127.0.0.1:18080/api/v1/domains \
  -H "Authorization: Bearer $MADDY_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"example.com"}'
```

Domain names are canonicalized as NFC, case-folded U-labels without a trailing
root dot. Renaming a domain migrates its alias keys and references to that
domain. A rename is rejected if it would collide with an existing domain or
alias.

`DELETE /api/v1/domains/example.com?cascade=true` removes the domain and all of
its aliases. `cascade=false` rejects the request with `409 Conflict` when
aliases still exist. The default is `cascade=true`.

### Aliases

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/aliases` | List aliases; optional `domain` and `account` query filters. |
| `POST` | `/api/v1/aliases` | Create an alias. |
| `DELETE` | `/api/v1/aliases/{alias}` | Remove an alias. |
| `GET` | `/api/v1/domains/{domain}/aliases` | List aliases in a domain. |
| `POST` | `/api/v1/domains/{domain}/aliases` | Create an alias in a domain. |
| `DELETE` | `/api/v1/domains/{domain}/aliases/{alias}` | Remove an alias in a domain. |
| `GET` | `/api/v1/accounts/{account}/aliases` | List aliases pointing to an account. |
| `POST` | `/api/v1/accounts/{account}/aliases` | Add an alias to an account. |
| `DELETE` | `/api/v1/accounts/{account}/aliases/{alias}` | Remove an alias only if it belongs to that account. |

Create an exact alias:

```sh
curl -sS -X POST http://127.0.0.1:18080/api/v1/aliases \
  -H "Authorization: Bearer $MADDY_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"alias":"sales@example.com","account":"alice@example.com"}'
```

The same request can use `address` instead of `alias` and `target`, `to`, or
`destination` instead of `account`. In domain-scoped routes, a relative alias
or account local-part is joined with the route domain.

Create a catch-all wildcard alias:

```sh
curl -sS -X POST http://127.0.0.1:18080/api/v1/domains/example.com/aliases \
  -H "Authorization: Bearer $MADDY_ADMIN_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"alias":"*","account":"postmaster@example.com"}'
```

This stores `*@example.com -> postmaster@example.com`. It matches every
recipient in `example.com` that does not have a more specific exact alias.
Only the full-local-part catch-all form `*@domain` is supported as a wildcard.
RFC 5321 permits `*` as a local-part character, but catch-all expansion is
maddy's local routing policy rather than a standardized SMTP wildcard rule.

Remove an alias:

```sh
curl -sS -X DELETE \
  "http://127.0.0.1:18080/api/v1/aliases/sales%40example.com" \
  -H "Authorization: Bearer $MADDY_ADMIN_TOKEN"
```

## Validation and errors

All mutations validate the complete candidate directory before persisting it.
The API returns a JSON error object:

```json
{
  "error": {
    "code": "conflict",
    "message": "alias \"a@example.com\" already points to account \"b@example.com\"; remove it before assigning it to \"c@example.com\""
  }
}
```

Common status codes are:

| Status | Meaning |
| --- | --- |
| `400 Bad Request` | Invalid JSON, domain, address, wildcard syntax, or unsupported input. |
| `401 Unauthorized` | Missing or incorrect administrator token. |
| `404 Not Found` | Domain, alias, or account-scoped resource does not exist. |
| `409 Conflict` | Duplicate domain/alias, alias assigned to another account, overlapping state after rename, or an alias cycle. |
| `500 Internal Server Error` | Persistence or internal failure. |

Cycle errors include the detected path, for example:

```text
alias cycle detected: a@example.com -> b@example.com -> a@example.com
```

A failed validation or persistence transaction does not publish a new routing
snapshot.

## Connecting the API to mail routing

Use the same `table.directory` instance in the pipeline:

```
msgpipeline local_routing {
    destination_in &admin_directory {
        modify {
            replace_rcpt &admin_directory
        }

        deliver_to &local_mailboxes
    }

    default_destination {
        reject 550 5.1.1 "User doesn't exist"
    }
}
```

For a quick local test, `deliver_to dummy` can replace `&local_mailboxes`.

The API commits to the in-memory snapshot before returning success, so routing
uses the new state on the next recipient lookup; there is no polling delay or
configuration reload. The JSON file is the durable state and is loaded again
when maddy starts.
