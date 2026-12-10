/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2019-2026 Max Mazurov <fox.cpp@disroot.org>, Maddy Mail Server contributors

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package imapsql

import (
	"context"
	"errors"

	"github.com/foxcpp/maddy/framework/address"
	"github.com/foxcpp/maddy/framework/dns"
	"github.com/foxcpp/maddy/framework/module"
)

// usageQuery aggregates every account in one statement.
//
// The joins use the existing unique index on mboxes(uid, name) (leading
// column uid) and the primary key msgs(mboxId, msgId) (leading column
// mboxId). The query therefore scans account/mailbox/message index entries
// without per-account round trips or filesystem scans.
const usageQuery = `
SELECT u.username,
       COUNT(m.msgId),
       COALESCE(SUM(m.bodyLen), 0)
FROM users AS u
LEFT JOIN mboxes AS mb ON mb.uid = u.id
LEFT JOIN msgs AS m ON m.mboxId = mb.id
GROUP BY u.id, u.username
ORDER BY u.username
`

// QueryUsage returns committed message count and logical message size for
// every storage account.
//
// The query runs at request time in the caller's context. SQLite WAL readers
// see the latest committed transaction; other supported SQL backends provide
// the same read-committed visibility. There is no statistics cache, so new
// committed deliveries are included in the next query.
func (store *Storage) QueryUsage(ctx context.Context) ([]module.UsageStats, error) {
	if store.Back == nil || store.Back.DB == nil {
		return nil, errors.New("imapsql: storage backend is not initialized")
	}

	rows, err := store.Back.DB.QueryContext(ctx, usageQuery)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	stats := make([]module.UsageStats, 0, 1024)
	for rows.Next() {
		var (
			account      string
			messageCount int64
			storageBytes int64
		)
		if err := rows.Scan(&account, &messageCount, &storageBytes); err != nil {
			return nil, err
		}

		stats = append(stats, module.UsageStats{
			Account:      account,
			Domain:       usageDomain(account),
			Messages:     messageCount,
			StorageBytes: storageBytes,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return stats, nil
}

func usageDomain(account string) string {
	_, domain, err := address.Split(account)
	if err != nil {
		return ""
	}
	canonical, err := dns.ForLookup(domain)
	if err != nil {
		return domain
	}
	return canonical
}

var _ module.UsageProvider = (*Storage)(nil)
