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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime"
	"net/mail"
	"strings"
	"time"

	"github.com/emersion/go-message/textproto"
	"github.com/foxcpp/maddy/framework/address"
)

// inspectIncoming applies RFC 3834 loop and automated-message protections.
// It returns the canonical response destination when the message should be
// considered and a non-empty reason when it must be skipped.
func inspectIncoming(hdr textproto.Header, envelopeFrom string, suppressBulk bool) (string, string) {
	destination := cleanAddress(envelopeFrom)
	if destination == "" {
		destination = cleanAddress(hdr.Get("Return-Path"))
	}
	if destination == "" {
		return "", "missing null-safe sender/return-path"
	}
	if !address.Valid(destination) {
		return "", "invalid sender address"
	}
	canonical, err := address.ForLookup(destination)
	if err != nil || canonical == "" {
		return "", "cannot normalize sender address"
	}
	destination = canonical

	if hasNonHumanAutoSubmitted(hdr) {
		return "", "message contains a non-human Auto-Submitted header"
	}
	if isDeliveryReport(hdr) {
		return "", "message is a delivery/status report"
	}
	if suppressBulk && hasBulkSignal(hdr) {
		return "", "message appears to be bulk/list mail"
	}
	if isAutomatedSender(destination) {
		return "", "sender is a common automated or bounce address"
	}

	return destination, ""
}

func cleanAddress(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "<") {
		if end := strings.IndexByte(value, '>'); end > 1 {
			value = value[1:end]
		} else {
			value = strings.Trim(value, "<>")
		}
	}
	return strings.TrimSpace(value)
}

func headerValues(hdr textproto.Header, key string) []string {
	var values []string
	fields := hdr.FieldsByKey(key)
	for fields.Next() {
		values = append(values, fields.Value())
	}
	return values
}

func headerKeyword(value string) string {
	value = strings.TrimSpace(value)
	if separator := strings.IndexByte(value, ';'); separator >= 0 {
		value = strings.TrimSpace(value[:separator])
	}
	return strings.ToLower(value)
}

func hasNonHumanAutoSubmitted(hdr textproto.Header) bool {
	for _, value := range headerValues(hdr, "Auto-Submitted") {
		keyword := headerKeyword(value)
		if keyword != "" && keyword != "no" {
			return true
		}
	}
	return false
}

func isDeliveryReport(hdr textproto.Header) bool {
	contentType := strings.ToLower(hdr.Get("Content-Type"))
	if strings.Contains(contentType, "multipart/report") ||
		strings.Contains(contentType, "report-type=delivery-status") ||
		strings.Contains(contentType, "report-type=disposition-notification") {
		return true
	}
	if len(headerValues(hdr, "Diagnostic-Code")) > 0 {
		return true
	}
	return strings.TrimSpace(hdr.Get("X-Failed-Recipients")) != ""
}

func hasBulkSignal(hdr textproto.Header) bool {
	for _, key := range []string{
		"List-Id", "List-Unsubscribe", "List-Post",
		"List-Owner", "List-Archive", "List-Help",
	} {
		if len(headerValues(hdr, key)) > 0 {
			return true
		}
	}

	for _, value := range headerValues(hdr, "Precedence") {
		switch headerKeyword(value) {
		case "bulk", "list", "junk", "auto", "automated":
			return true
		}
	}

	for _, value := range headerValues(hdr, "X-Auto-Response-Suppress") {
		lower := strings.ToLower(value)
		if strings.Contains(lower, "all") || strings.Contains(lower, "autoreply") {
			return true
		}
	}
	return false
}

func isAutomatedSender(addr string) bool {
	local, _, err := address.Split(addr)
	if err != nil {
		return false
	}
	local = strings.ToLower(local)

	switch {
	case local == "mailer-daemon", local == "majordomo", local == "listserv":
		return true
	case strings.HasPrefix(local, "owner-"):
		return true
	case strings.HasSuffix(local, "-request"):
		return true
	case strings.HasPrefix(local, "noreply"), strings.HasPrefix(local, "no-reply"):
		return true
	case strings.HasPrefix(local, "donotreply"), strings.HasPrefix(local, "do-not-reply"):
		return true
	default:
		return false
	}
}

func buildReplyMessage(job *Job, now time.Time, hostname string) (textproto.Header, []byte, error) {
	request := job.Request
	settings := request.Settings
	fromAddress := settings.FromAddress
	if fromAddress == "" {
		fromAddress = settings.Owner
	}
	if !address.Valid(fromAddress) {
		return textproto.Header{}, nil, fmt.Errorf("vacation: invalid response From address %q", fromAddress)
	}
	if !address.Valid(request.Sender) {
		return textproto.Header{}, nil, fmt.Errorf("vacation: invalid response To address %q", request.Sender)
	}

	subject := strings.TrimSpace(settings.Subject)
	if subject == "" {
		subject = "Out of office"
	}
	if !hasAutoSubjectPrefix(subject) {
		subject = "Auto: " + subject
	}

	header := textproto.Header{}
	header.Add("From", formatMailbox(settings.FromName, fromAddress))
	header.Add("To", request.Sender)
	header.Add("Date", now.UTC().Format(time.RFC1123Z))
	header.Add("Message-ID", newMessageID(hostname))
	header.Add("Subject", encodeHeaderText(subject))
	header.Add("MIME-Version", "1.0")
	header.Add("Content-Type", `text/plain; charset=utf-8`)
	header.Add("Content-Transfer-Encoding", "8bit")
	header.Add("Auto-Submitted", "auto-replied")

	if settings.ReplyTo != "" {
		header.Add("Reply-To", formatMailbox("", settings.ReplyTo))
	}
	if inReplyTo, references := threadHeaders(request); inReplyTo != "" {
		header.Add("In-Reply-To", inReplyTo)
		header.Add("References", references)
	}

	return header, normalizeTextBody(settings.Body), nil
}

func hasAutoSubjectPrefix(subject string) bool {
	return len(subject) >= 5 && strings.EqualFold(subject[:5], "Auto:")
}

func encodeHeaderText(value string) string {
	if address.IsASCII(value) {
		return value
	}
	return mime.QEncoding.Encode("utf-8", value)
}

func formatMailbox(name, addr string) string {
	if strings.TrimSpace(name) == "" {
		return addr
	}
	return (&mail.Address{Name: name, Address: addr}).String()
}

func threadHeaders(request ReplyRequest) (string, string) {
	messageID := strings.TrimSpace(request.OriginalMessageID)
	if messageID == "" {
		return "", ""
	}
	if !strings.HasPrefix(messageID, "<") {
		messageID = "<" + messageID + ">"
	}

	references := strings.TrimSpace(request.OriginalReferences)
	if references == "" {
		references = messageID
	} else if !strings.Contains(references, messageID) {
		references = strings.TrimSpace(references + " " + messageID)
	}
	return messageID, references
}

func newMessageID(hostname string) string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand failure is not recoverable in practice. Use the time
		// component as a fallback so message generation still proceeds.
		return fmt.Sprintf("<%d@%s>", time.Now().UnixNano(), sanitizeMessageIDDomain(hostname))
	}
	return fmt.Sprintf("<%s@%s>", hex.EncodeToString(raw), sanitizeMessageIDDomain(hostname))
}

func sanitizeMessageIDDomain(hostname string) string {
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		return "maddy.invalid"
	}
	hostname = strings.ReplaceAll(hostname, "<", "")
	hostname = strings.ReplaceAll(hostname, ">", "")
	hostname = strings.ReplaceAll(hostname, " ", "")
	if hostname == "" {
		return "maddy.invalid"
	}
	return hostname
}

func normalizeTextBody(body string) []byte {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	body = strings.ReplaceAll(body, "\n", "\r\n")
	if !strings.HasSuffix(body, "\r\n") {
		body += "\r\n"
	}
	return []byte(body)
}
