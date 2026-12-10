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

package usage

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
	usageapi "github.com/foxcpp/maddy/internal/usage"
	"github.com/stretchr/testify/require"
)

type fakeUsageProvider struct {
	stats []module.UsageStats
	err   error
	calls int
}

func (p *fakeUsageProvider) QueryUsage(context.Context) ([]module.UsageStats, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	return p.stats, nil
}

func testHandler(t *testing.T, token string, provider module.UsageProvider) http.Handler {
	t.Helper()
	policy := usageapi.NewPolicy()
	policy.SetDefault(1000)
	return newHandler(provider, &policy, token, &log.NopLogger, func() time.Time {
		return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	})
}

func TestUsageHandlerReportAndFilters(t *testing.T) {
	provider := &fakeUsageProvider{stats: []module.UsageStats{
		{Account: "alice@example.com", Domain: "example.com", Messages: 2, StorageBytes: 300},
		{Account: "bob@example.org", Domain: "example.org", Messages: 1, StorageBytes: 2000},
	}}
	handler := testHandler(t, "", provider)

	req := httptest.NewRequest(http.MethodGet, "/usage?domain=example.com&pretty=1", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")

	var report usageapi.Report
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
	require.Equal(t, 1, provider.calls)
	require.Len(t, report.Accounts, 1)
	require.Equal(t, "alice@example.com", report.Accounts[0].Account)
	require.Len(t, report.Domains, 1)
	require.Equal(t, "example.com", report.Domains[0].Domain)
	require.NotNil(t, report.Accounts[0].Quota)
	require.Equal(t, int64(1000), report.Accounts[0].Quota.Bytes)
	require.Equal(t, int64(700), report.Accounts[0].Quota.RemainingBytes)
}

func TestUsageHandlerDomainAndAccountRoutes(t *testing.T) {
	provider := &fakeUsageProvider{stats: []module.UsageStats{
		{Account: "alice@example.com", Domain: "example.com", Messages: 2, StorageBytes: 300},
	}}
	handler := testHandler(t, "", provider)

	t.Run("domains", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage/domains", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var response domainResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		require.Len(t, response.Domains, 1)
		require.Equal(t, "example.com", response.Domains[0].Domain)
	})

	t.Run("accounts with domain view", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage?group_by=domains", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var report usageapi.Report
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
		require.Empty(t, report.Accounts)
		require.Len(t, report.Domains, 1)
	})

	t.Run("account route", func(t *testing.T) {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage/accounts", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var response accountsResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		require.Len(t, response.Accounts, 1)
	})
}

func TestUsageHandlerErrorsAndAuth(t *testing.T) {
	provider := &fakeUsageProvider{stats: []module.UsageStats{
		{Account: "alice@example.com", Domain: "example.com", Messages: 1, StorageBytes: 10},
	}}

	t.Run("invalid group by", func(t *testing.T) {
		handler := testHandler(t, "", provider)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage?group_by=未知", nil))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		var apiErr apiError
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &apiErr))
		require.NotEmpty(t, apiErr.Error)
	})

	t.Run("method not allowed", func(t *testing.T) {
		handler := testHandler(t, "", provider)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/usage", nil))
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		require.Equal(t, "GET, HEAD", rec.Header().Get("Allow"))
	})

	t.Run("provider failure", func(t *testing.T) {
		failing := &fakeUsageProvider{err: errors.New("database unavailable")}
		handler := testHandler(t, "", failing)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
		require.Equal(t, http.StatusInternalServerError, rec.Code)
	})

	t.Run("bearer token required", func(t *testing.T) {
		handler := testHandler(t, "secret-token", provider)

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
		require.Equal(t, http.StatusUnauthorized, rec.Code)

		req := httptest.NewRequest(http.MethodGet, "/usage", nil)
		req.Header.Set("Authorization", "Bearer secret-token")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		req = httptest.NewRequest(http.MethodGet, "/usage", nil)
		req.Header.Set("X-Usage-Token", "secret-token")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("health remains open", func(t *testing.T) {
		handler := testHandler(t, "secret-token", provider)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		require.Equal(t, http.StatusOK, rec.Code)
	})
}
