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

package adminapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/foxcpp/maddy/internal/directory"
	"github.com/foxcpp/maddy/internal/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testServer struct {
	*httptest.Server
	dir   *directory.Directory
	token string
}

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	dir, err := directory.NewDirectory(filepath.Join(t.TempDir(), "directory.json"), testutils.Logger(t, "adminapi-directory"))
	require.NoError(t, err)
	token := "test-admin-token"
	server := httptest.NewServer(NewHandler(dir, []string{token}, testutils.Logger(t, "adminapi")))
	t.Cleanup(server.Close)
	return &testServer{Server: server, dir: dir, token: token}
}

func (s *testServer) request(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, s.URL+path, reader)
	require.NoError(t, err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func (s *testServer) requestWithoutAuth(t *testing.T, method, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, s.URL+path, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func decodeResponse[T any](t *testing.T, resp *http.Response) T {
	t.Helper()
	defer func() { require.NoError(t, resp.Body.Close()) }()
	var value T
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&value))
	return value
}

func TestAdminAPIAuthentication(t *testing.T) {
	t.Parallel()

	s := newTestServer(t)

	resp := s.requestWithoutAuth(t, http.MethodGet, "/api/v1/domains")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), "Bearer")
	body := decodeResponse[errorBody](t, resp)
	assert.Equal(t, "unauthorized", body.Error.Code)

	req, err := http.NewRequest(http.MethodGet, s.URL+"/api/v1/domains", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	// HTTP Basic with the token as password is also accepted for curl users.
	req, err = http.NewRequest(http.MethodGet, s.URL+"/api/v1/domains", nil)
	require.NoError(t, err)
	req.SetBasicAuth("admin", s.token)
	resp, err = http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestAdminAPIDomainAndAliasWorkflow(t *testing.T) {
	t.Parallel()

	s := newTestServer(t)

	resp := s.request(t, http.MethodPost, "/api/v1/domains", map[string]string{"name": "Example.COM"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	domain := decodeResponse[domainResponse](t, resp)
	assert.Equal(t, "example.com", domain.Name)

	resp = s.request(t, http.MethodPost, "/api/v1/domains", map[string]string{"name": "example.com"})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	conflict := decodeResponse[errorBody](t, resp)
	assert.Equal(t, "conflict", conflict.Error.Code)
	assert.Contains(t, conflict.Error.Message, "already exists")

	resp = s.request(t, http.MethodGet, "/api/v1/domains", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	domains := decodeResponse[domainListResponse](t, resp)
	require.Len(t, domains.Domains, 1)
	assert.Equal(t, 0, domains.Domains[0].AliasCount)

	// Generic alias creation using explicit alias/account fields.
	resp = s.request(t, http.MethodPost, "/api/v1/aliases", map[string]string{
		"alias":   "sales@example.com",
		"account": "alice@example.com",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	mutation := decodeResponse[mutationResponse](t, resp)
	assert.True(t, mutation.Created)
	assert.Equal(t, "sales@example.com", mutation.Alias.Alias)
	assert.Equal(t, "alice@example.com", mutation.Alias.Account)

	// Domain-scoped creation accepts a relative wildcard local-part.
	resp = s.request(t, http.MethodPost, "/api/v1/domains/example.com/aliases", map[string]string{
		"alias":   "*",
		"account": "postmaster@example.com",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	wildcard := decodeResponse[mutationResponse](t, resp)
	assert.True(t, wildcard.Alias.Wildcard)
	assert.Equal(t, "*@example.com", wildcard.Alias.Alias)

	// The new wildcard immediately participates in directory lookups.
	target, ok, err := s.dir.Lookup(context.Background(), "anyone@example.com")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "postmaster@example.com", target)

	// Account-scoped creation and owner-checked deletion.
	resp = s.request(t, http.MethodPost, "/api/v1/accounts/alice@example.com/aliases", map[string]string{
		"alias": "alice-info@example.com",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = s.request(t, http.MethodGet, "/api/v1/accounts/alice@example.com/aliases", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	accountAliases := decodeResponse[aliasListResponse](t, resp)
	assert.Len(t, accountAliases.Aliases, 2) // sales and alice-info both point to alice.

	resp = s.request(t, http.MethodDelete, "/api/v1/accounts/bob@example.com/aliases/alice-info@example.com", nil)
	require.Equal(t, http.StatusConflict, resp.StatusCode)

	resp = s.request(t, http.MethodDelete, "/api/v1/accounts/alice@example.com/aliases/alice-info@example.com", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	deleted := decodeResponse[aliasDeleteResponse](t, resp)
	assert.True(t, deleted.Deleted)
	assert.Equal(t, "alice-info@example.com", deleted.Alias.Alias)

	// The compatibility /admin prefix serves the same API.
	resp = s.request(t, http.MethodGet, "/admin/domains/example.com/aliases", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	list := decodeResponse[aliasListResponse](t, resp)
	assert.Len(t, list.Aliases, 2) // sales exact and catch-all.

	// Renaming the domain migrates its aliases.
	resp = s.request(t, http.MethodPut, "/api/v1/domains/example.com", map[string]string{"name": "example.org"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	renamed := decodeResponse[domainResponse](t, resp)
	assert.Equal(t, "example.org", renamed.Name)
	assert.Equal(t, 2, renamed.AliasCount)

	resp = s.request(t, http.MethodGet, "/api/v1/domains/example.com", nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	// Cascade delete removes migrated aliases.
	resp = s.request(t, http.MethodDelete, "/api/v1/domains/example.org?cascade=true", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	deletedDomain := decodeResponse[domainDeleteResponse](t, resp)
	assert.True(t, deletedDomain.Deleted)
	assert.Equal(t, 2, deletedDomain.RemovedAliases)
}

func TestAdminAPIRejectsConflictAndCycleAtValidation(t *testing.T) {
	t.Parallel()

	s := newTestServer(t)
	resp := s.request(t, http.MethodPost, "/api/v1/domains", map[string]string{"name": "example.com"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = s.request(t, http.MethodPost, "/api/v1/aliases", map[string]string{
		"alias":   "shared@example.com",
		"account": "alice@example.com",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = s.request(t, http.MethodPost, "/api/v1/aliases", map[string]string{
		"alias":   "shared@example.com",
		"account": "bob@example.com",
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	conflict := decodeResponse[errorBody](t, resp)
	assert.Equal(t, "conflict", conflict.Error.Code)
	assert.Contains(t, conflict.Error.Message, "already points to")

	resp = s.request(t, http.MethodPost, "/api/v1/aliases", map[string]string{
		"alias":   "loop-a@example.com",
		"account": "loop-b@example.com",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)

	resp = s.request(t, http.MethodPost, "/api/v1/aliases", map[string]string{
		"alias":   "loop-b@example.com",
		"account": "loop-a@example.com",
	})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	cycle := decodeResponse[errorBody](t, resp)
	assert.Contains(t, cycle.Error.Message, "alias cycle")

	// The rejected cycle did not replace the previous snapshot.
	aliases, err := s.dir.ListAliases(directory.AliasFilter{})
	require.NoError(t, err)
	assert.Len(t, aliases, 2) // shared and loop-a only; the rejected loop-b transaction was not published.
}

func TestAdminAPIUnknownRoute(t *testing.T) {
	t.Parallel()

	s := newTestServer(t)
	resp := s.request(t, http.MethodGet, "/api/v1/nope", nil)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	body := decodeResponse[errorBody](t, resp)
	assert.Equal(t, "not_found", body.Error.Code)
}
