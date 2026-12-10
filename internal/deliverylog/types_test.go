/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2026 Maddy Mail Server contributors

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

package deliverylog

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/foxcpp/maddy/framework/exterrors"
	"github.com/stretchr/testify/require"
)

func TestClassifyError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		status   Status
		category Category
		code     int
		enhanced string
		module   string
	}{
		{
			name: "recipient unknown",
			err: &exterrors.SMTPError{
				Code:         550,
				EnhancedCode: exterrors.EnhancedCode{5, 1, 1},
				Message:      "User doesn't exist",
				Reason:       "sensitive internal reason",
				Err:          errors.New("secret body detail"),
			},
			status:   StatusRejected,
			category: CategoryRecipientUnknown,
			code:     550,
			enhanced: "5.1.1",
		},
		{
			name: "temporary remote network",
			err: &exterrors.SMTPError{
				Code:         451,
				EnhancedCode: exterrors.EnhancedCode{4, 4, 1},
				Message:      "Try again later",
				TargetName:   "remote",
			},
			status:   StatusTemporary,
			category: CategoryNetwork,
			code:     451,
			enhanced: "4.4.1",
			module:   "remote",
		},
		{
			name: "dmarc reject",
			err: &exterrors.SMTPError{
				Code:         550,
				EnhancedCode: exterrors.EnhancedCode{5, 7, 1},
				CheckName:    "dmarc",
			},
			status:   StatusRejected,
			category: CategoryDMARC,
			code:     550,
			enhanced: "5.7.1",
			module:   "dmarc",
		},
		{
			name:     "unannotated permanent error",
			err:      errors.New("database password=super-secret and body content"),
			status:   StatusPermanent,
			category: CategoryPermanent,
		},
		{
			name:   "nil",
			err:    nil,
			status: StatusSuccess,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failure := ClassifyError(tc.err)
			require.Equal(t, tc.status, failure.Status)
			require.Equal(t, tc.category, failure.Category)
			require.Equal(t, tc.code, failure.Code)
			require.Equal(t, tc.enhanced, failure.EnhancedCode)
			require.Equal(t, tc.module, failure.Module)

			data, err := json.Marshal(failure)
			require.NoError(t, err)
			require.NotContains(t, string(data), "super-secret")
			require.NotContains(t, string(data), "sensitive internal reason")
			require.NotContains(t, string(data), "secret body detail")
		})
	}
}

func TestAggregateStatus(t *testing.T) {
	require.Equal(t, StatusSuccess, AggregateStatus(
		[]RecipientResult{{Failure: Failure{Status: StatusSuccess}}, {Failure: Failure{Status: StatusSuccess}}}, nil))
	require.Equal(t, StatusRejected, AggregateStatus(
		[]RecipientResult{{Failure: Failure{Status: StatusRejected}}}, nil))
	require.Equal(t, StatusPartial, AggregateStatus(
		[]RecipientResult{{Failure: Failure{Status: StatusSuccess}}, {Failure: Failure{Status: StatusRejected}}}, nil))
	require.Equal(t, StatusTemporary, AggregateStatus(
		[]RecipientResult{{Failure: Failure{Status: StatusTemporary}}}, nil))
	top := &Failure{Status: StatusAborted, Category: CategoryAborted}
	require.Equal(t, StatusAborted, AggregateStatus(nil, top))
}

func TestCanonicalAddress(t *testing.T) {
	require.Equal(t, "user@example.com", CanonicalAddress("User@EXAMPLE.COM"))
	require.Equal(t, "user@bücher.example", CanonicalAddress("user@BÜCHER.example"))
	require.Empty(t, CanonicalAddress(""))
}
