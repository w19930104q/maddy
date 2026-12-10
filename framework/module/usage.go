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

package module

import "context"

// UsageStats is the raw persistent storage usage for one IMAP account.
//
// StorageBytes is the sum of the RFC 822 message sizes tracked by the
// storage backend. It is logical mailbox usage, not the number of bytes
// consumed by compressed blobs or database pages on disk.
type UsageStats struct {
	Account      string
	Domain       string
	Messages     int64
	StorageBytes int64
}

// UsageProvider is implemented by storage modules that can report
// per-account message counts and storage sizes in one aggregated query.
//
// Implementations should return committed state only. The result is used
// by administration/usage interfaces and must not include messages from
// unfinished deliveries.
type UsageProvider interface {
	QueryUsage(ctx context.Context) ([]UsageStats, error)
}
