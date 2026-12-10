# table.directory

`table.directory` is the persistent directory used by the `adminapi` endpoint.
It stores managed mail domains and alias rules in a local JSON file and keeps an
immutable in-memory routing index. Administrative changes are persisted
atomically and published to routing immediately after the write transaction
commits.

The module implements `module.Table` and `module.MultiTable`, so it can be used
as a recipient matching table in `destination_in` and as a replacement table in
`replace_rcpt`.

## Configuration

```
table.directory admin_directory {
    # Defaults to <state_dir>/directory.json.
    data_path /var/lib/maddy/directory.json

    debug no
}
```

The data file is written with mode `0600` using a temporary file, `fsync`, and
atomic rename. A temporary directory fsync is performed after rename where the
operating system supports it.

## Alias semantics

Aliases are normalized with the same address/domain canonicalization used by
message routing: domains are NFC-normalized, case-folded U-labels without a
trailing root dot, and local parts are NFC-normalized and lower-cased.

Two wildcard forms are relevant:

- Exact aliases, for example `sales@example.com -> alice@example.com`.
- One catch-all wildcard per managed domain, written as `*@example.com`. It
  matches every recipient in that domain that does not have an exact alias.

Exact aliases take precedence over the catch-all. Alias chains that follow
explicit alias keys are resolved to their final concrete account. The
configuration validator rejects:

- The same canonical alias assigned to different accounts.
- Duplicate catch-all rules for one domain.
- Alias chains that return to an earlier alias (a cycle).
- Aliases whose domain is not managed.
- Invalid addresses and unsupported wildcard patterns.

Validation runs against the complete candidate state before the data file is
replaced. A rejected request leaves the previous snapshot and file unchanged.

## Routing integration

A pipeline can use the same module instance both to select the dynamic local
domain block and to rewrite aliases:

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

`destination_in` calls `Lookup` with the normalized envelope recipient. It
matches an address when it is an alias or when its domain is managed. The
`replace_rcpt` modifier then calls `LookupMulti`; an alias returns its resolved
account, while an ordinary address without an alias is left unchanged by this
table.

When the `adminapi` endpoint is configured with `directory &admin_directory`,
HTTP mutations update the same snapshot used by this pipeline. There is no
configuration reload or restart required.

## Performance and concurrency

Reads use an atomic snapshot and O(1) exact-address and domain maps. A
catch-all lookup is a single domain-map lookup after the exact map misses.
With 10,000 aliases, a single lookup is measured in microseconds and remains
well below the 100 ms target.

All mutations acquire one write mutex. Each mutation copies the current state,
validates the complete candidate graph, writes the new file, and atomically
installs the new snapshot. Concurrent modifications are therefore serialized
in acquisition order and cannot produce lost updates or a partially updated
routing index.
