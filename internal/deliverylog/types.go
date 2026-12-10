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

// Package deliverylog stores privacy-safe delivery outcomes and provides
// indexed retrieval by envelope sender, recipient and time range.
//
// Records contain only envelope addresses, protocol status codes and stable
// reason categories. Message bodies, headers and free-form error text are
// never persisted by this package.
package deliverylog

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-smtp"
	"github.com/foxcpp/maddy/framework/address"
	"github.com/foxcpp/maddy/framework/exterrors"
)

// Status is the processed outcome of a message or one recipient.
type Status string

const (
	StatusSuccess   Status = "success"
	StatusTemporary Status = "temporary_failure"
	StatusPermanent Status = "permanent_failure"
	StatusRejected  Status = "rejected"
	StatusPartial   Status = "partial_failure"
	StatusAborted   Status = "aborted"
	StatusUnknown   Status = "unknown"
)

// Valid reports whether s is a supported query/stored status.
func (s Status) Valid() bool {
	switch s {
	case StatusSuccess, StatusTemporary, StatusPermanent, StatusRejected,
		StatusPartial, StatusAborted, StatusUnknown, StatusFailure:
		return true
	default:
		return false
	}
}

// StatusFailure is a query-only value matching every unsuccessful terminal
// status except an explicitly aborted transaction.
const StatusFailure Status = "failure"

// Category is a stable, low-cardinality reason class.
type Category string

const (
	CategoryNone                Category = ""
	CategoryPolicyReject        Category = "policy_reject"
	CategoryCheckReject         Category = "check_rejected"
	CategorySenderInvalid       Category = "sender_invalid"
	CategorySenderPolicy        Category = "sender_policy_reject"
	CategoryRecipientUnknown    Category = "recipient_unknown"
	CategoryRecipientInvalid    Category = "recipient_invalid"
	CategoryAddressSyntax       Category = "address_syntax_error"
	CategoryProtocolViolation   Category = "protocol_violation"
	CategoryMessageTooLarge     Category = "message_too_large"
	CategoryRoutingLoop         Category = "routing_loop"
	CategoryAuthFailure         Category = "authentication_failure"
	CategoryTLSRequired         Category = "tls_required"
	CategoryDNS                 Category = "dns_check_failure"
	CategorySPF                 Category = "spf_reject"
	CategoryDKIM                Category = "dkim_reject"
	CategoryDMARC               Category = "dmarc_reject"
	CategoryDNSBL               Category = "dnsbl_reject"
	CategoryMilter              Category = "milter_reject"
	CategorySenderAuthorization Category = "sender_authorization"
	CategoryMailboxUnavailable  Category = "mailbox_unavailable"
	CategoryMailboxFull         Category = "mailbox_full"
	CategoryStorage             Category = "storage_failure"
	CategoryNetwork             Category = "network_failure"
	CategoryTimeout             Category = "timeout"
	CategoryTargetTemporary     Category = "target_temporary"
	CategoryTemporary           Category = "temporary_failure"
	CategoryPermanent           Category = "permanent_failure"
	CategoryAborted             Category = "transaction_aborted"
	CategoryUnknown             Category = "unknown_failure"
)

// Failure describes a classified error without retaining its free-form text.
type Failure struct {
	Status       Status   `json:"status"`
	Category     Category `json:"category,omitempty"`
	Code         int      `json:"smtp_code,omitempty"`
	EnhancedCode string   `json:"enhanced_code,omitempty"`
	Module       string   `json:"module,omitempty"`
}

// RecipientResult is the terminal outcome for one envelope recipient.
type RecipientResult struct {
	Address string `json:"address"`
	Domain  string `json:"domain,omitempty"`
	Failure
}

// Record is the complete audit record for one pipeline transaction.
type Record struct {
	MessageID    string            `json:"message_id"`
	Time         time.Time         `json:"time"`
	StartedAt    time.Time         `json:"started_at,omitempty"`
	Sender       string            `json:"sender"`
	SenderDomain string            `json:"sender_domain,omitempty"`
	Scope        string            `json:"scope,omitempty"`
	Recipients   []RecipientResult `json:"recipients,omitempty"`
	Failure      *Failure          `json:"failure,omitempty"`
}

// Query filters delivery records. Zero times and empty strings disable the
// corresponding filter.
type Query struct {
	Since     time.Time `json:"since,omitempty"`
	Until     time.Time `json:"until,omitempty"`
	Sender    string    `json:"sender,omitempty"`
	Recipient string    `json:"recipient,omitempty"`
	Status    Status    `json:"status,omitempty"`
	Category  Category  `json:"category,omitempty"`
	MessageID string    `json:"message_id,omitempty"`
	Limit     int       `json:"limit,omitempty"`
	Offset    int       `json:"offset,omitempty"`
}

// Message is a stored record plus its database sequence and derived counts.
type Message struct {
	Seq            int64    `json:"seq"`
	RecipientCount int      `json:"recipient_count"`
	SuccessCount   int      `json:"success_count"`
	Status         Status   `json:"status"`
	Category       Category `json:"category,omitempty"`
	Code           int      `json:"smtp_code,omitempty"`
	EnhancedCode   string   `json:"enhanced_code,omitempty"`
	Module         string   `json:"module,omitempty"`
	Record
}

// CanonicalAddress returns the normalized envelope address used for indexing
// and exact query matching. Malformed addresses are lower-cased and trimmed.
func CanonicalAddress(addr string) string {
	addr = cleanText(addr, 320)
	if addr == "" {
		return ""
	}
	canonical, err := address.ForLookup(addr)
	if err != nil {
		return strings.ToLower(addr)
	}
	return canonical
}

// DomainOf returns the lower-cased domain part of an address.
func DomainOf(addr string) string {
	_, domain, err := address.Split(addr)
	if err != nil || domain == "" {
		return ""
	}
	return strings.ToLower(domain)
}

func cleanText(value string, maxRunes int) string {
	value = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' {
			return -1
		}
		return r
	}, value)
	runes := []rune(strings.TrimSpace(value))
	if len(runes) > maxRunes {
		runes = runes[:maxRunes]
	}
	return string(runes)
}

// ClassifyError converts an error crossing a pipeline boundary into the safe
// status and reason category stored in the delivery log.
func ClassifyError(err error) Failure {
	if err == nil {
		return Failure{Status: StatusSuccess}
	}

	var smtpErr *exterrors.SMTPError
	if errors.As(err, &smtpErr) {
		moduleName := firstNonEmpty(smtpErr.CheckName, smtpErr.TargetName, smtpErr.ModifierName)
		return Failure{
			Status:       statusFromCode(smtpErr.Code),
			Category:     Categorize(smtpErr.Code, enhancedCodeString(smtpErr.EnhancedCode[:]), moduleName),
			Code:         smtpErr.Code,
			EnhancedCode: enhancedCodeString(smtpErr.EnhancedCode[:]),
			Module:       cleanText(moduleName, 128),
		}
	}

	var protocolErr *smtp.SMTPError
	if errors.As(err, &protocolErr) {
		return Failure{
			Status:       statusFromCode(protocolErr.Code),
			Category:     Categorize(protocolErr.Code, enhancedCodeString(protocolErr.EnhancedCode[:]), ""),
			Code:         protocolErr.Code,
			EnhancedCode: enhancedCodeString(protocolErr.EnhancedCode[:]),
		}
	}

	fields := exterrors.Fields(err)
	if code, ok := fields["smtp_code"].(int); ok && code > 0 {
		enhanced := ""
		switch raw := fields["smtp_enchcode"].(type) {
		case exterrors.EnhancedCode:
			enhanced = enhancedCodeString(raw[:])
		case smtp.EnhancedCode:
			enhanced = enhancedCodeString(raw[:])
		case []int:
			enhancedCode := [3]int{raw[0], raw[1], raw[2]}
			enhanced = enhancedCodeString(enhancedCode[:])
		}
		moduleName := firstStringField(fields, "check", "target", "modifier", "module")
		return Failure{
			Status:       statusFromCode(code),
			Category:     Categorize(code, enhanced, moduleName),
			Code:         code,
			EnhancedCode: enhanced,
			Module:       cleanText(moduleName, 128),
		}
	}

	moduleName := firstStringField(fields, "check", "target", "modifier", "module")
	if exterrors.IsTemporary(err) {
		return Failure{
			Status:   StatusTemporary,
			Category: categoryForModule(moduleName, CategoryTargetTemporary),
			Module:   cleanText(moduleName, 128),
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return Failure{Status: StatusTemporary, Category: CategoryTimeout, Module: cleanText(moduleName, 128)}
	}
	if errors.Is(err, context.Canceled) {
		return Failure{Status: StatusAborted, Category: CategoryAborted, Module: cleanText(moduleName, 128)}
	}

	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return Failure{Status: StatusTemporary, Category: CategoryTimeout, Module: cleanText(moduleName, 128)}
	}

	return Failure{
		Status:   StatusPermanent,
		Category: categoryForModule(moduleName, CategoryPermanent),
		Module:   cleanText(moduleName, 128),
	}
}

func statusFromCode(code int) Status {
	switch {
	case code >= 400 && code < 500:
		return StatusTemporary
	case code >= 500 && code < 600:
		return StatusRejected
	default:
		return StatusPermanent
	}
}

// Categorize maps SMTP status codes and the originating module to a stable
// reason category. It deliberately does not inspect or store error messages.
func Categorize(code int, enhanced string, moduleName string) Category {
	if category := categoryForModule(moduleName, CategoryNone); category != CategoryNone {
		return category
	}

	ec := parseEnhancedCode(enhanced)
	if ec[0] == 4 {
		switch ec[1] {
		case 2:
			if ec[2] == 1 {
				return CategoryMailboxUnavailable
			}
			if ec[2] == 2 {
				return CategoryMailboxFull
			}
		case 3:
			if ec[2] == 4 {
				return CategoryMessageTooLarge
			}
		case 4:
			return CategoryNetwork
		case 7:
			return CategoryTemporary
		}
		return CategoryTemporary
	}
	if ec[0] == 5 {
		switch ec[1] {
		case 1:
			switch ec[2] {
			case 1:
				return CategoryRecipientUnknown
			case 2:
				return CategoryRecipientInvalid
			case 3:
				return CategoryAddressSyntax
			case 6:
				return CategoryRecipientInvalid
			case 7:
				return CategorySenderInvalid
			case 8:
				return CategorySenderPolicy
			}
			return CategoryAddressSyntax
		case 2:
			switch ec[2] {
			case 1:
				return CategoryMailboxUnavailable
			case 2:
				return CategoryMailboxFull
			}
			return CategoryMailboxUnavailable
		case 3:
			switch ec[2] {
			case 4:
				return CategoryMessageTooLarge
			case 6:
				return CategoryRoutingLoop
			}
			return CategoryStorage
		case 4:
			return CategoryNetwork
		case 5:
			if ec[2] == 6 {
				return CategoryProtocolViolation
			}
			return CategoryProtocolViolation
		case 6:
			return CategoryProtocolViolation
		case 7:
			switch ec[2] {
			case 8:
				return CategoryAuthFailure
			case 25:
				return CategoryDNS
			default:
				return CategoryPolicyReject
			}
		}
		return CategoryPolicyReject
	}

	switch code {
	case 421, 450, 451, 452:
		return CategoryTemporary
	case 550:
		return CategoryRecipientUnknown
	case 551, 553:
		return CategoryRecipientInvalid
	case 552:
		return CategoryMessageTooLarge
	case 554:
		return CategoryPolicyReject
	default:
		if code >= 400 && code < 500 {
			return CategoryTemporary
		}
		if code >= 500 && code < 600 {
			return CategoryPermanent
		}
		return CategoryUnknown
	}
}

func categoryForModule(moduleName string, fallback Category) Category {
	name := strings.ToLower(moduleName)
	switch {
	case strings.Contains(name, "dmarc"):
		return CategoryDMARC
	case strings.Contains(name, "dkim"):
		return CategoryDKIM
	case strings.Contains(name, "spf"):
		return CategorySPF
	case strings.Contains(name, "dnsbl"):
		return CategoryDNSBL
	case strings.Contains(name, "milter"):
		return CategoryMilter
	case strings.Contains(name, "authorize_sender"), strings.Contains(name, "sender_authorization"):
		return CategorySenderAuthorization
	case strings.Contains(name, "require_tls"):
		return CategoryTLSRequired
	case strings.Contains(name, "dns"):
		return CategoryDNS
	case strings.Contains(name, "check"):
		return CategoryCheckReject
	case strings.Contains(name, "imapsql"), strings.Contains(name, "storage"):
		return CategoryStorage
	case strings.Contains(name, "remote"), strings.Contains(name, "target.smtp"), strings.Contains(name, "smtp"):
		return CategoryNetwork
	case strings.Contains(name, "queue"):
		return CategoryTargetTemporary
	default:
		return fallback
	}
}

// AggregateStatus derives the message-level status from recipient results and
// an optional terminal message failure.
func AggregateStatus(recipients []RecipientResult, top *Failure) Status {
	if top != nil && top.Status != "" {
		return top.Status
	}
	if len(recipients) == 0 {
		return StatusUnknown
	}

	success := 0
	for _, rcpt := range recipients {
		if rcpt.Status == StatusSuccess {
			success++
		}
	}
	if success == len(recipients) {
		return StatusSuccess
	}
	if success > 0 {
		return StatusPartial
	}

	first := recipients[0].Status
	allSame := true
	for _, rcpt := range recipients[1:] {
		if rcpt.Status != first {
			allSame = false
			break
		}
	}
	if allSame {
		return first
	}
	return StatusPartial
}

func parseEnhancedCode(value string) [3]int {
	var code [3]int
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return code
	}
	for i, part := range parts {
		code[i], _ = strconv.Atoi(part)
	}
	return code
}

func enhancedCodeString(code []int) string {
	if len(code) != 3 {
		return ""
	}
	return strings.Join([]string{strconv.Itoa(code[0]), strconv.Itoa(code[1]), strconv.Itoa(code[2])}, ".")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func firstStringField(fields map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := fields[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}
