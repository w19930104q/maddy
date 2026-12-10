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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/internal/directory"
)

const maxRequestBody = 1 << 20

type domainRequest struct {
	Name    string `json:"name"`
	Domain  string `json:"domain"`
	NewName string `json:"new_name"`
}

type domainResponse struct {
	Name          string    `json:"name"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	AliasCount    int       `json:"alias_count"`
	WildcardCount int       `json:"wildcard_count"`
}

type domainListResponse struct {
	Domains []domainResponse `json:"domains"`
	Total   int              `json:"total"`
}

type aliasRequest struct {
	Alias       string `json:"alias"`
	Address     string `json:"address"`
	Local       string `json:"local"`
	Account     string `json:"account"`
	Target      string `json:"target"`
	To          string `json:"to"`
	Destination string `json:"destination"`
}

type aliasResponse struct {
	Alias     string    `json:"alias"`
	Address   string    `json:"address"`
	Domain    string    `json:"domain"`
	Account   string    `json:"account"`
	Target    string    `json:"target"`
	Wildcard  bool      `json:"wildcard"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type aliasListResponse struct {
	Aliases []aliasResponse `json:"aliases"`
	Total   int             `json:"total"`
}

type mutationResponse struct {
	Alias   aliasResponse `json:"alias"`
	Created bool          `json:"created"`
}

type domainDeleteResponse struct {
	Deleted        bool   `json:"deleted"`
	Domain         string `json:"domain"`
	RemovedAliases int    `json:"removed_aliases"`
}

type aliasDeleteResponse struct {
	Deleted bool          `json:"deleted"`
	Alias   aliasResponse `json:"alias"`
}

type errorBody struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code    string            `json:"code"`
	Message string            `json:"message"`
	Details map[string]string `json:"details,omitempty"`
}

type apiServer struct {
	dir    *directory.Directory
	logger *log.Logger
}

// NewHandler builds the management API without authentication. The endpoint
// wraps it with the configured admin token middleware.
func newMux(dir *directory.Directory, logger *log.Logger) *http.ServeMux {
	if logger == nil {
		logger = log.DefaultLogger.Sublogger(modName)
	}
	api := &apiServer{dir: dir, logger: logger}
	mux := http.NewServeMux()

	for _, prefix := range []string{"/api/v1", "/admin"} {
		mux.HandleFunc("GET "+prefix+"/domains", api.listDomains)
		mux.HandleFunc("POST "+prefix+"/domains", api.createDomain)
		mux.HandleFunc("GET "+prefix+"/domains/{domain}", api.getDomain)
		mux.HandleFunc("PUT "+prefix+"/domains/{domain}", api.updateDomain)
		mux.HandleFunc("PATCH "+prefix+"/domains/{domain}", api.updateDomain)
		mux.HandleFunc("DELETE "+prefix+"/domains/{domain}", api.deleteDomain)

		mux.HandleFunc("GET "+prefix+"/domains/{domain}/aliases", api.listDomainAliases)
		mux.HandleFunc("POST "+prefix+"/domains/{domain}/aliases", api.addDomainAlias)
		mux.HandleFunc("DELETE "+prefix+"/domains/{domain}/aliases/{alias}", api.deleteDomainAlias)

		mux.HandleFunc("GET "+prefix+"/aliases", api.listAliases)
		mux.HandleFunc("POST "+prefix+"/aliases", api.addAlias)
		mux.HandleFunc("DELETE "+prefix+"/aliases/{alias}", api.deleteAlias)

		mux.HandleFunc("GET "+prefix+"/accounts/{account}/aliases", api.listAccountAliases)
		mux.HandleFunc("POST "+prefix+"/accounts/{account}/aliases", api.addAccountAlias)
		mux.HandleFunc("DELETE "+prefix+"/accounts/{account}/aliases/{alias}", api.deleteAccountAlias)
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "unknown management API path")
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, code, message string, details ...map[string]string) {
	payload := errorPayload{Code: code, Message: message}
	if len(details) > 0 && details[0] != nil {
		payload.Details = details[0]
	}
	writeJSON(w, status, errorBody{Error: payload})
}

func writeStoreError(w http.ResponseWriter, err error) {
	var dirErr *directory.Error
	if errors.As(err, &dirErr) {
		switch dirErr.Kind {
		case directory.KindInvalid:
			writeError(w, http.StatusBadRequest, string(dirErr.Kind), dirErr.Message, dirErr.Details)
			return
		case directory.KindNotFound:
			writeError(w, http.StatusNotFound, string(dirErr.Kind), dirErr.Message, dirErr.Details)
			return
		case directory.KindConflict:
			writeError(w, http.StatusConflict, string(dirErr.Kind), dirErr.Message, dirErr.Details)
			return
		case directory.KindPersistence:
			writeError(w, http.StatusInternalServerError, string(dirErr.Kind), dirErr.Message)
			return
		}
	}
	writeError(w, http.StatusInternalServerError, "internal_error", "directory operation failed")
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_json", "request body must contain a JSON object")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON request body: "+err.Error())
		}
		return false
	}
	return true
}

func domainResponseFrom(info directory.DomainInfo) domainResponse {
	return domainResponse{
		Name:          info.Name,
		CreatedAt:     info.CreatedAt,
		UpdatedAt:     info.UpdatedAt,
		AliasCount:    info.AliasCount,
		WildcardCount: info.WildcardCount,
	}
}

func aliasResponseFrom(alias directory.Alias) aliasResponse {
	return aliasResponse{
		Alias:     alias.Address,
		Address:   alias.Address,
		Domain:    alias.Domain,
		Account:   alias.Target,
		Target:    alias.Target,
		Wildcard:  alias.Wildcard,
		CreatedAt: alias.CreatedAt,
		UpdatedAt: alias.UpdatedAt,
	}
}

func (h *apiServer) listDomains(w http.ResponseWriter, r *http.Request) {
	infos, err := h.dir.ListDomainInfos()
	if err != nil {
		h.logger.Error("list domains failed", err)
		writeStoreError(w, err)
		return
	}
	response := domainListResponse{Domains: make([]domainResponse, 0, len(infos)), Total: len(infos)}
	for _, info := range infos {
		response.Domains = append(response.Domains, domainResponseFrom(info))
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *apiServer) createDomain(w http.ResponseWriter, r *http.Request) {
	var req domainRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	name := firstNonEmpty(req.Name, req.Domain)
	domain, err := h.dir.CreateDomain(name)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	info, err := h.dir.GetDomain(domain.Name)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, domainResponseFrom(info))
}

func (h *apiServer) getDomain(w http.ResponseWriter, r *http.Request) {
	info, err := h.dir.GetDomain(r.PathValue("domain"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, domainResponseFrom(info))
}

func (h *apiServer) updateDomain(w http.ResponseWriter, r *http.Request) {
	var req domainRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	newName := firstNonEmpty(req.NewName, req.Name, req.Domain)
	domain, err := h.dir.RenameDomain(r.PathValue("domain"), newName)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	info, err := h.dir.GetDomain(domain.Name)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, domainResponseFrom(info))
}

func (h *apiServer) deleteDomain(w http.ResponseWriter, r *http.Request) {
	cascade := parseBoolQuery(r, "cascade", true)
	removed, err := h.dir.DeleteDomain(r.PathValue("domain"), cascade)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, domainDeleteResponse{
		Deleted:        true,
		Domain:         r.PathValue("domain"),
		RemovedAliases: removed,
	})
}

func (h *apiServer) listDomainAliases(w http.ResponseWriter, r *http.Request) {
	domainPath := r.PathValue("domain")
	if _, err := h.dir.GetDomain(domainPath); err != nil {
		writeStoreError(w, err)
		return
	}
	aliases, err := h.dir.ListAliases(directory.AliasFilter{Domain: domainPath})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeAliasList(w, aliases)
}

func (h *apiServer) addDomainAlias(w http.ResponseWriter, r *http.Request) {
	domainPath := r.PathValue("domain")
	if _, err := h.dir.GetDomain(domainPath); err != nil {
		writeStoreError(w, err)
		return
	}
	var req aliasRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	alias := firstNonEmpty(req.Alias, req.Address, req.Local)
	account := firstNonEmpty(req.Account, req.Target, req.To, req.Destination)
	h.createAlias(w, r, directory.AddAliasInput{
		Alias:              alias,
		Account:            account,
		AliasDefaultDomain: domainPath,
	})
}

func (h *apiServer) deleteDomainAlias(w http.ResponseWriter, r *http.Request) {
	removed, err := h.dir.RemoveAlias(r.PathValue("alias"), r.PathValue("domain"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, aliasDeleteResponse{Deleted: true, Alias: aliasResponseFrom(removed)})
}

func (h *apiServer) listAliases(w http.ResponseWriter, r *http.Request) {
	aliases, err := h.dir.ListAliases(directory.AliasFilter{
		Domain:  r.URL.Query().Get("domain"),
		Account: r.URL.Query().Get("account"),
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeAliasList(w, aliases)
}

func (h *apiServer) addAlias(w http.ResponseWriter, r *http.Request) {
	var req aliasRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.createAlias(w, r, directory.AddAliasInput{
		Alias:                firstNonEmpty(req.Alias, req.Address),
		Account:              firstNonEmpty(req.Account, req.Target, req.To, req.Destination),
		AliasDefaultDomain:   r.URL.Query().Get("domain"),
		AccountDefaultDomain: r.URL.Query().Get("domain"),
	})
}

func (h *apiServer) deleteAlias(w http.ResponseWriter, r *http.Request) {
	removed, err := h.dir.RemoveAlias(r.PathValue("alias"), r.URL.Query().Get("domain"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, aliasDeleteResponse{Deleted: true, Alias: aliasResponseFrom(removed)})
}

func (h *apiServer) listAccountAliases(w http.ResponseWriter, r *http.Request) {
	account := r.PathValue("account")
	aliases, err := h.dir.ListAliases(directory.AliasFilter{Account: account})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeAliasList(w, aliases)
}

func (h *apiServer) addAccountAlias(w http.ResponseWriter, r *http.Request) {
	var req aliasRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.createAlias(w, r, directory.AddAliasInput{
		Alias:                firstNonEmpty(req.Alias, req.Address, req.Local),
		Account:              r.PathValue("account"),
		AliasDefaultDomain:   r.URL.Query().Get("domain"),
		AccountDefaultDomain: r.URL.Query().Get("domain"),
	})
}

func (h *apiServer) deleteAccountAlias(w http.ResponseWriter, r *http.Request) {
	removed, err := h.dir.RemoveAliasForAccount(
		r.PathValue("alias"),
		r.PathValue("account"),
		r.URL.Query().Get("domain"),
		r.URL.Query().Get("domain"),
	)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, aliasDeleteResponse{Deleted: true, Alias: aliasResponseFrom(removed)})
}

func (h *apiServer) createAlias(w http.ResponseWriter, _ *http.Request, input directory.AddAliasInput) {
	if strings.TrimSpace(input.Alias) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "alias is required")
		return
	}
	if strings.TrimSpace(input.Account) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "account is required")
		return
	}
	alias, created, err := h.dir.AddAlias(input)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, mutationResponse{Alias: aliasResponseFrom(alias), Created: created})
}

func writeAliasList(w http.ResponseWriter, aliases []directory.Alias) {
	response := aliasListResponse{Aliases: make([]aliasResponse, 0, len(aliases)), Total: len(aliases)}
	for _, alias := range aliases {
		response.Aliases = append(response.Aliases, aliasResponseFrom(alias))
	}
	writeJSON(w, http.StatusOK, response)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func parseBoolQuery(r *http.Request, name string, defaultValue bool) bool {
	value := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(name)))
	if value == "" {
		return defaultValue
	}
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return defaultValue
	}
}
