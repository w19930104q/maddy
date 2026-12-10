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
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
	usageapi "github.com/foxcpp/maddy/internal/usage"
)

type reportView string

const (
	viewAll      reportView = "all"
	viewAccounts reportView = "accounts"
	viewDomains  reportView = "domains"
)

type apiError struct {
	Error string `json:"error"`
}

type domainResponse struct {
	GeneratedAt time.Time              `json:"generated_at"`
	Filter      usageapi.Filter        `json:"filter"`
	Summary     usageapi.Summary       `json:"summary"`
	Domains     []usageapi.DomainUsage `json:"domains"`
}

type accountsResponse struct {
	GeneratedAt time.Time               `json:"generated_at"`
	Filter      usageapi.Filter         `json:"filter"`
	Summary     usageapi.Summary        `json:"summary"`
	Accounts    []usageapi.AccountUsage `json:"accounts"`
}

// handler serves usage JSON endpoints.
type handler struct {
	provider module.UsageProvider
	policy   *usageapi.Policy
	token    string
	logger   *log.Logger
	now      func() time.Time
	mux      *http.ServeMux
}

func newHandler(provider module.UsageProvider, policy *usageapi.Policy, token string, logger *log.Logger, now func() time.Time) http.Handler {
	if now == nil {
		now = time.Now
	}
	h := &handler{
		provider: provider,
		policy:   policy,
		token:    token,
		logger:   logger,
		now:      now,
		mux:      http.NewServeMux(),
	}

	h.mux.HandleFunc("/healthz", h.handleHealth)
	h.mux.HandleFunc("/usage", h.handleUsage)
	h.mux.HandleFunc("/usage/accounts", h.handleAccounts)
	h.mux.HandleFunc("/usage/domains", h.handleDomains)
	h.mux.HandleFunc("/api/v1/usage", h.handleUsage)
	h.mux.HandleFunc("/api/v1/usage/accounts", h.handleAccounts)
	h.mux.HandleFunc("/api/v1/usage/domains", h.handleDomains)

	return h.recoverPanics(h.requireToken(h.mux))
}

func (h *handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) handleUsage(w http.ResponseWriter, r *http.Request) {
	view, err := parseView(r)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	report, ok := h.loadReport(w, r)
	if !ok {
		return
	}

	switch view {
	case viewAccounts:
		report.Domains = []usageapi.DomainUsage{}
	case viewDomains:
		report.Accounts = []usageapi.AccountUsage{}
	case viewAll:
		// Keep both account and domain rollups.
	}
	writeJSONRequest(w, r, http.StatusOK, report)
}

func (h *handler) handleAccounts(w http.ResponseWriter, r *http.Request) {
	report, ok := h.loadReport(w, r)
	if !ok {
		return
	}
	writeJSONRequest(w, r, http.StatusOK, accountsResponse{
		GeneratedAt: report.GeneratedAt,
		Filter:      report.Filter,
		Summary:     report.Summary,
		Accounts:    report.Accounts,
	})
}

func (h *handler) handleDomains(w http.ResponseWriter, r *http.Request) {
	report, ok := h.loadReport(w, r)
	if !ok {
		return
	}
	writeJSONRequest(w, r, http.StatusOK, domainResponse{
		GeneratedAt: report.GeneratedAt,
		Filter:      report.Filter,
		Summary:     report.Summary,
		Domains:     report.Domains,
	})
}

func (h *handler) loadReport(w http.ResponseWriter, r *http.Request) (*usageapi.Report, bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return nil, false
	}

	filter := usageapi.Filter{
		Account: strings.TrimSpace(r.URL.Query().Get("account")),
		Domain:  strings.TrimSpace(r.URL.Query().Get("domain")),
	}

	stats, err := h.provider.QueryUsage(r.Context())
	if err != nil {
		h.logger.Error("usage query failed", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to query account usage")
		return nil, false
	}

	report := usageapi.BuildReport(stats, filter, h.policy, h.now())
	return &report, true
}

func parseView(r *http.Request) (reportView, error) {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("group_by")))
	switch raw {
	case "", "all", "both":
		return viewAll, nil
	case "account", "accounts", "user", "users":
		return viewAccounts, nil
	case "domain", "domains":
		return viewDomains, nil
	default:
		return "", errors.New("group_by must be account, domain, or all")
	}
}

func (h *handler) requireToken(next http.Handler) http.Handler {
	if h.token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}

		provided := ""
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			provided = strings.TrimPrefix(auth, "Bearer ")
		} else {
			provided = r.Header.Get("X-Usage-Token")
		}
		if provided == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(h.token)) != 1 {
			writeAPIError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *handler) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				h.logger.Msg("usage handler panic", "panic", recovered, "stack", string(debug.Stack()))
				writeAPIError(w, http.StatusInternalServerError, "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSONRequest(w http.ResponseWriter, r *http.Request, status int, value any) {
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		return
	}
	if strings.EqualFold(r.URL.Query().Get("pretty"), "1") || strings.EqualFold(r.URL.Query().Get("pretty"), "true") {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			writeAPIError(w, http.StatusInternalServerError, "failed to encode response")
			return
		}
		writeJSONBytes(w, status, data)
		return
	}
	writeJSON(w, status, value)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to encode response")
		return
	}
	writeJSONBytes(w, status, data)
}

func writeJSONBytes(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeAPIError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, apiError{Error: message})
}
