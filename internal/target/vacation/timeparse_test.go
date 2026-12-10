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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseTime(t *testing.T) {
	parsed, err := ParseTime("2026-12-10T18:00:00+08:00")
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC), parsed.UTC())
	require.Equal(t, "2026-12-10T10:00:00Z", FormatTime(parsed))

	local, err := ParseTime("2026-12-10 18:00:00")
	require.NoError(t, err)
	require.Equal(t, time.Local, local.Location())
	require.Equal(t, 18, local.Hour())

	_, err = ParseTime("next vacation")
	require.Error(t, err)
}
