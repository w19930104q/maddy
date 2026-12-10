/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2019-2026 Max Mazurov <foxcpp@disroot.org>, Maddy Mail Server contributors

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

package vacation

import (
	"fmt"
	"time"
)

// ParseTime accepts RFC 3339 timestamps and common local date-time forms.
// Values without an explicit offset are interpreted in time.Local.
func ParseTime(value string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05 -07:00",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			if layout == "2006-01-02T15:04:05" || layout == "2006-01-02 15:04:05" || layout == "2006-01-02" {
				return time.ParseInLocation(layout, value, time.Local)
			}
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("vacation: cannot parse time %q; use RFC3339 such as 2026-12-10T18:00:00+08:00", value)
}

// FormatTime formats a stored time for command-line output.
func FormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
