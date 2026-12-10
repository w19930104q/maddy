//go:build integration
// +build integration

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

package tests_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/foxcpp/maddy/internal/deliverylog"
	"github.com/foxcpp/maddy/tests"
	"github.com/stretchr/testify/require"
)

func TestDeliveryLogQuery(tt *testing.T) {
	tt.Parallel()

	t := tests.NewT(tt)
	t.AllowFDSharing()
	t.DNS(nil)
	t.Port("smtp")
	t.Config(`
		delivery_log delivery_log {
			path delivery-log.db
			max_messages 100
			flush_interval 10ms
		}

		smtp {env:TEST_ENDPOINT_smtp} {
			hostname mx.maddy.test
			tls off
			delivery_log &delivery_log

			default_source {
				destination delivery-bad@maddy.test {
					reject 550 5.1.1 "User doesn't exist"
				}
				default_destination {
					deliver_to dummy
				}
			}
		}
	`)
	t.Run(1)
	defer t.Close()

	good := t.Conn("smtp")
	defer good.Close()
	good.SMTPNegotation("localhost", nil, nil)
	good.Writeln("MAIL FROM:<delivery-sender@maddy.test>")
	good.ExpectPattern("250 *")
	good.Writeln("RCPT TO:<delivery-good@maddy.test>")
	good.ExpectPattern("250 *")
	good.Writeln("DATA")
	good.ExpectPattern("354 *")
	good.Writeln("From: delivery-sender@maddy.test")
	good.Writeln("To: delivery-good@maddy.test")
	good.Writeln("Subject: delivery log integration")
	good.Writeln("")
	good.Writeln("integration-secret-body-marker")
	good.Writeln(".")
	good.ExpectPattern("250 *")
	good.Writeln("QUIT")
	good.ExpectPattern("221 *")

	bad := t.Conn("smtp")
	defer bad.Close()
	bad.SMTPNegotation("localhost", nil, nil)
	bad.Writeln("MAIL FROM:<delivery-sender@maddy.test>")
	bad.ExpectPattern("250 *")
	bad.Writeln("RCPT TO:<delivery-bad@maddy.test>")
	bad.ExpectPattern("550 5.1.1 *")
	bad.Writeln("QUIT")
	bad.ExpectPattern("221 *")

	invalid := t.Conn("smtp")
	defer invalid.Close()
	invalid.SMTPNegotation("localhost", nil, nil)
	invalid.Writeln("MAIL FROM:<delivery-sender@maddy.test>")
	invalid.ExpectPattern("250 *")
	invalid.Writeln("RCPT TO:<ünïcode@maddy.test>")
	invalid.ExpectPattern("553 5.6.7 *")
	invalid.Writeln("QUIT")
	invalid.ExpectPattern("221 *")

	dbPath := filepath.Join(t.StateDir(), "delivery-log.db")
	require.Eventually(tt, func() bool {
		out, err := t.RunCLI("delivery-log", "query", "--db", dbPath, "--limit", "20", "--format", "json")
		if err != nil {
			return false
		}
		return strings.Contains(out, "delivery-good@maddy.test") &&
			strings.Contains(out, "delivery-bad@maddy.test") &&
			strings.Contains(out, "ünïcode@maddy.test")
	}, 10*time.Second, 100*time.Millisecond)

	badOutput := t.MustRunCLI("delivery-log", "query", "--db", dbPath,
		"--to", "delivery-bad@maddy.test", "--format", "json")
	var badPage struct {
		Total    int                   `json:"total"`
		Messages []deliverylog.Message `json:"messages"`
	}
	require.NoError(tt, json.Unmarshal([]byte(badOutput), &badPage))
	require.Equal(tt, 1, badPage.Total)
	require.Len(tt, badPage.Messages, 1)
	require.Equal(tt, deliverylog.StatusRejected, badPage.Messages[0].Status)
	require.Equal(tt, deliverylog.CategoryRecipientUnknown, badPage.Messages[0].Category)
	require.NotContains(tt, badOutput, "integration-secret-body-marker")

	goodOutput := t.MustRunCLI("delivery-log", "query", "--db", dbPath,
		"--to", "delivery-good@maddy.test", "--status", "success", "--format", "json")
	var goodPage struct {
		Total    int                   `json:"total"`
		Messages []deliverylog.Message `json:"messages"`
	}
	require.NoError(tt, json.Unmarshal([]byte(goodOutput), &goodPage))
	require.Equal(tt, 1, goodPage.Total)
	require.Len(tt, goodPage.Messages, 1)
	require.Equal(tt, deliverylog.StatusSuccess, goodPage.Messages[0].Status)
	require.NotContains(tt, goodOutput, "integration-secret-body-marker")

	invalidOutput := t.MustRunCLI("delivery-log", "query", "--db", dbPath,
		"--to", "ünïcode@maddy.test", "--format", "json")
	var invalidPage struct {
		Total    int                   `json:"total"`
		Messages []deliverylog.Message `json:"messages"`
	}
	require.NoError(tt, json.Unmarshal([]byte(invalidOutput), &invalidPage))
	require.Equal(tt, 1, invalidPage.Total)
	require.Len(tt, invalidPage.Messages, 1)
	require.Equal(tt, deliverylog.StatusRejected, invalidPage.Messages[0].Status)
	require.Equal(tt, deliverylog.CategoryProtocolViolation, invalidPage.Messages[0].Category)
	require.Equal(tt, 553, invalidPage.Messages[0].Code)
	require.Equal(tt, "5.6.7", invalidPage.Messages[0].EnhancedCode)
}
