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
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message/textproto"
	"github.com/stretchr/testify/require"
)

func TestInspectIncoming(t *testing.T) {
	tests := []struct {
		name           string
		envelopeFrom   string
		header         func() textproto.Header
		suppressBulk   bool
		wantDest       string
		wantSkipReason string
	}{
		{
			name:         "normal message uses envelope sender",
			envelopeFrom: "Bob@Example.COM",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Subject", "Hello")
				return h
			},
			suppressBulk: true,
			wantDest:     "bob@example.com",
		},
		{
			name:         "null reverse path is a bounce",
			envelopeFrom: "",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Return-Path", "<>")
				return h
			},
			wantSkipReason: "null-safe",
		},
		{
			name:         "auto-replied message is skipped",
			envelopeFrom: "vacation@example.com",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Auto-Submitted", "auto-replied")
				return h
			},
			wantSkipReason: "Auto-Submitted",
		},
		{
			name:         "auto-generated DSN is skipped",
			envelopeFrom: "mailer-daemon@example.com",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Auto-Submitted", "auto-generated")
				h.Add("Content-Type", `multipart/report; report-type=delivery-status; boundary=x`)
				return h
			},
			wantSkipReason: "Auto-Submitted",
		},
		{
			name:         "multipart report without Auto-Submitted is skipped",
			envelopeFrom: "mailer-daemon@example.com",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Content-Type", `multipart/report; report-type=disposition-notification`)
				return h
			},
			wantSkipReason: "report",
		},
		{
			name:         "mailing list header is skipped",
			envelopeFrom: "list@example.org",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("List-Id", "Example List <list.example.org>")
				h.Add("List-Unsubscribe", "<mailto:unsub@example.org>")
				return h
			},
			suppressBulk:   true,
			wantSkipReason: "bulk",
		},
		{
			name:         "bulk precedence is skipped",
			envelopeFrom: "news@example.org",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Precedence", "bulk")
				return h
			},
			suppressBulk:   true,
			wantSkipReason: "bulk",
		},
		{
			name:         "explicit human Auto-Submitted no is accepted",
			envelopeFrom: "human@example.com",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Auto-Submitted", "no")
				return h
			},
			wantDest: "human@example.com",
		},
		{
			name:         "return path fallback is used when envelope is absent",
			envelopeFrom: "",
			header: func() textproto.Header {
				h := textproto.Header{}
				h.Add("Return-Path", "<sender@example.com>")
				return h
			},
			wantDest: "sender@example.com",
		},
		{
			name:           "owner request sender is skipped",
			envelopeFrom:   "owner-list@example.org",
			header:         func() textproto.Header { return textproto.Header{} },
			wantSkipReason: "automated",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dest, reason := inspectIncoming(tt.header(), tt.envelopeFrom, tt.suppressBulk)
			if tt.wantSkipReason != "" {
				require.Contains(t, reason, tt.wantSkipReason)
				require.Empty(t, dest)
				return
			}
			require.Empty(t, reason)
			require.Equal(t, tt.wantDest, dest)
		})
	}
}

func TestBuildReplyMessage(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	job := &Job{
		ID: 42,
		Request: ReplyRequest{
			Sender: "bob@example.com",
			Settings: Settings{
				Owner:       "alice@example.com",
				Start:       now.Add(-time.Hour),
				End:         now.Add(24 * time.Hour),
				Subject:     "Out of office",
				Body:        "I am away until next week.\nPlease contact the team.",
				FromName:    "Alice Example",
				FromAddress: "alice@example.com",
			},
			OriginalMessageID:  "<original-message-id@example.com>",
			OriginalReferences: "<parent@example.com>",
		},
	}

	header, body, err := buildReplyMessage(job, now, "maddy.test")
	require.NoError(t, err)

	require.Equal(t, `"Alice Example" <alice@example.com>`, header.Get("From"))
	require.Equal(t, "bob@example.com", header.Get("To"))
	require.Equal(t, "Auto: Out of office", header.Get("Subject"))
	require.Equal(t, "auto-replied", header.Get("Auto-Submitted"))
	require.Equal(t, "<original-message-id@example.com>", header.Get("In-Reply-To"))
	require.Contains(t, header.Get("References"), "<parent@example.com>")
	require.Contains(t, header.Get("References"), "<original-message-id@example.com>")
	require.Contains(t, header.Get("Message-ID"), "@maddy.test>")
	require.Equal(t, `text/plain; charset=utf-8`, header.Get("Content-Type"))

	bodyText := string(body)
	require.Contains(t, bodyText, "I am away until next week.")
	require.True(t, strings.HasSuffix(bodyText, "\r\n"))
	require.Contains(t, bodyText, "\r\nPlease contact")
	require.Equal(t, 2, strings.Count(bodyText, "\r\n"))
	require.NotContains(t, bodyText, "\n\n")
}

func TestSettingsActive(t *testing.T) {
	start := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	end := start.Add(3 * 24 * time.Hour)
	settings := Settings{Start: start, End: end, Body: "away"}

	require.False(t, settings.Active(start.Add(-time.Second)))
	require.True(t, settings.Active(start))
	require.True(t, settings.Active(end.Add(-time.Second)))
	require.False(t, settings.Active(end))

	settings.Body = "  "
	require.False(t, settings.Active(start))
}
