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
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/foxcpp/maddy/tests"
	"github.com/stretchr/testify/require"
)

func TestAdminDirectoryAPIAndSMTTableRouting(tt *testing.T) {
	tt.Parallel()

	t := tests.NewT(tt)
	t.AllowFDSharing()
	t.DNS(nil)
	adminPort := t.Port("adminapi")
	t.Port("smtp")

	const adminToken = "integration-admin-token"
	t.Config(fmt.Sprintf(`
		table.directory admin_directory {
			data_path directory.json
		}

		adminapi {env:TEST_ENDPOINT_adminapi} {
			directory &admin_directory
			admin_token %s
		}

		smtp {env:TEST_ENDPOINT_smtp} {
			hostname maddy.test
			tls off

			destination_in &admin_directory {
				modify {
					replace_rcpt &admin_directory
				}
				deliver_to dummy
			}

			default_destination {
				reject 550 5.1.1 "User doesn't exist"
			}
		}
	`, adminToken))

	t.Run(1)
	defer t.Close()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d/api/v1", adminPort)
	httpClient := &http.Client{Timeout: 5 * time.Second}

	adminRequest := func(method, path string, body any, token string) (int, map[string]any) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			data, err := json.Marshal(body)
			require.NoError(t, err)
			reader = bytes.NewReader(data)
		}
		req, err := http.NewRequest(method, baseURL+path, reader)
		require.NoError(t, err)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		defer func() { require.NoError(t, resp.Body.Close()) }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		payload := map[string]any{}
		if len(raw) > 0 {
			require.NoError(t, json.Unmarshal(raw, &payload))
		}
		return resp.StatusCode, payload
	}

	// Wait for the HTTP listener to accept requests after "server started".
	require.Eventually(t, func() bool {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/v1/domains", adminPort))
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode == http.StatusUnauthorized
	}, 5*time.Second, 50*time.Millisecond)

	status, _ := adminRequest(http.MethodGet, "/domains", nil, "")
	require.Equal(t, http.StatusUnauthorized, status)

	status, domain := adminRequest(http.MethodPost, "/domains", map[string]string{"name": "admin-test.example"}, adminToken)
	require.Equal(t, http.StatusCreated, status, domain)

	status, alias := adminRequest(http.MethodPost, "/aliases", map[string]string{
		"alias":   "sales@admin-test.example",
		"account": "alice@admin-test.example",
	}, adminToken)
	require.Equal(t, http.StatusCreated, status, alias)

	status, wildcard := adminRequest(http.MethodPost, "/domains/admin-test.example/aliases", map[string]string{
		"alias":   "*",
		"account": "postmaster@admin-test.example",
	}, adminToken)
	require.Equal(t, http.StatusCreated, status, wildcard)

	status, cycle := adminRequest(http.MethodPost, "/aliases", map[string]string{
		"alias":   "cycle-a@admin-test.example",
		"account": "cycle-b@admin-test.example",
	}, adminToken)
	require.Equal(t, http.StatusCreated, status, cycle)
	status, cycleRejected := adminRequest(http.MethodPost, "/aliases", map[string]string{
		"alias":   "cycle-b@admin-test.example",
		"account": "cycle-a@admin-test.example",
	}, adminToken)
	require.Equal(t, http.StatusConflict, status, cycleRejected)
	require.Contains(t, cycleRejected["error"].(map[string]any)["message"], "alias cycle")

	stateFile := filepath.Join(t.StateDir(), "directory.json")
	_, err := os.Stat(stateFile)
	require.NoError(t, err)

	checkRCPT := func(recipient string, wantCode string) {
		t.Helper()
		conn := t.Conn("smtp")
		defer func() { require.NoError(t, conn.Close()) }()
		conn.SMTPNegotation("localhost", nil, nil)
		conn.Writeln("MAIL FROM:<sender@example.test>")
		conn.ExpectPattern("250 *")
		conn.Writeln(fmt.Sprintf("RCPT TO:<%s>", recipient))
		conn.ExpectPattern(wantCode + " *")
	}

	checkRCPT("unknown@admin-test.example", "250") // Catch-all wildcard.
	checkRCPT("sales@admin-test.example", "250")   // Exact alias.
	checkRCPT("does-not-exist@other.example", "550")
}
