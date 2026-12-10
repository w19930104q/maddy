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

package msgpipeline

import (
	"sync"
	"time"

	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/internal/deliverylog"
)

// deliveryAudit accumulates the recipient-level outcomes for one pipeline
// transaction and submits exactly one privacy-safe delivery record.
type deliveryAudit struct {
	sink      deliverylog.Sink
	msgMeta   *module.MsgMetadata
	sender    string
	scope     string
	startedAt time.Time

	mu         sync.Mutex
	recipients map[string]*deliverylog.RecipientResult
	order      []string
	finalized  bool
}

func newDeliveryAudit(sink deliverylog.Sink, msgMeta *module.MsgMetadata, sender, scope string) *deliveryAudit {
	if sink == nil || msgMeta == nil {
		return nil
	}
	return &deliveryAudit{
		sink:       sink,
		msgMeta:    msgMeta,
		sender:     deliverylog.CanonicalAddress(sender),
		scope:      scope,
		startedAt:  time.Now().UTC(),
		recipients: make(map[string]*deliverylog.RecipientResult),
	}
}

// ObserveRcpt records the result of one AddRcpt call for the address presented
// by the client.
func (a *deliveryAudit) ObserveRcpt(address string, err error) {
	if a == nil {
		return
	}
	failure := deliverylog.ClassifyError(err)
	key := deliverylog.CanonicalAddress(address)
	if key == "" {
		key = "\x00invalid-recipient"
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if existing, ok := a.recipients[key]; ok {
		existing.Failure = failure
		return
	}
	a.recipients[key] = &deliverylog.RecipientResult{
		Address: key,
		Domain:  deliverylog.DomainOf(key),
		Failure: failure,
	}
	a.order = append(a.order, key)
}

// ObserveStatus records a final partial-delivery status reported by a target.
func (a *deliveryAudit) ObserveStatus(address string, err error) {
	a.ObserveRcpt(address, err)
}

// FinishStart records a failure before a delivery object was returned.
func (a *deliveryAudit) FinishStart(err error) {
	if a == nil {
		return
	}
	failure := deliverylog.ClassifyError(err)
	a.finish(&failure)
}

// FinishBody records an atomic Body failure and applies it to recipients whose
// RCPT commands were accepted.
func (a *deliveryAudit) FinishBody(err error) {
	a.FinishExternalError(err)
}

// FinishExternalError records a failure detected by the protocol endpoint
// immediately before the pipeline processes DATA.
func (a *deliveryAudit) FinishExternalError(err error) {
	if a == nil || err == nil {
		return
	}
	failure := deliverylog.ClassifyError(err)
	a.applyFailure(&failure)
	a.finish(&failure)
}

// ObserveExternalRcpt records a recipient rejected by endpoint-level parsing
// or normalization before MsgPipeline.AddRcpt is called.
func (a *deliveryAudit) ObserveExternalRcpt(address string, err error) {
	a.ObserveRcpt(address, err)
}

// ReportDeliveryError is used by SMTP/LMTP session code for terminal
// pre-pipeline DATA errors.
func (dd *msgpipelineDelivery) ReportDeliveryError(err error) {
	if dd != nil && dd.audit != nil {
		dd.audit.FinishExternalError(err)
	}
}

// ObserveExternalRcpt is used by SMTP/LMTP session code for recipient errors
// detected before the pipeline AddRcpt call.
func (dd *msgpipelineDelivery) ObserveExternalRcpt(address string, err error) {
	if dd != nil && dd.audit != nil {
		dd.audit.ObserveExternalRcpt(address, err)
	}
}

// RecordEarlyFailure records a MAIL-stage failure before a pipeline delivery
// object exists.
func (d *MsgPipeline) RecordEarlyFailure(msgMeta *module.MsgMetadata, sender string, err error) {
	if d == nil || d.deliveryLog == nil || msgMeta == nil || err == nil {
		return
	}
	audit := newDeliveryAudit(d.deliveryLog, msgMeta, sender, d.AuditScope)
	audit.FinishStart(err)
}

// FinishCommit records the final commit result. A successful commit means all
// selected targets completed the message.
func (a *deliveryAudit) FinishCommit(err error) {
	if a == nil {
		return
	}
	if err != nil {
		failure := deliverylog.ClassifyError(err)
		a.applyFailure(&failure)
		a.finish(&failure)
		return
	}
	a.finish(nil)
}

// FinishAbort records a transaction abandoned before a terminal Data/Commit
// result was recorded.
func (a *deliveryAudit) FinishAbort(err error) {
	if a == nil {
		return
	}
	if err != nil {
		failure := deliverylog.ClassifyError(err)
		a.finish(&failure)
		return
	}
	a.finish(&deliverylog.Failure{
		Status:   deliverylog.StatusAborted,
		Category: deliverylog.CategoryAborted,
	})
}

func (a *deliveryAudit) applyFailure(failure *deliverylog.Failure) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, recipient := range a.recipients {
		if recipient.Status == deliverylog.StatusSuccess || recipient.Status == "" {
			recipient.Failure = *failure
		}
	}
}

func (a *deliveryAudit) finish(top *deliverylog.Failure) {
	a.mu.Lock()
	if a.finalized {
		a.mu.Unlock()
		return
	}
	a.finalized = true
	recipients := make([]deliverylog.RecipientResult, 0, len(a.order))
	for _, key := range a.order {
		recipients = append(recipients, *a.recipients[key])
	}
	if top != nil && top.Status == deliverylog.StatusAborted && hasFailedRecipient(recipients) {
		// A rejected RCPT is the operationally meaningful outcome even if the
		// client later disconnects without DATA.
		top = nil
	}
	record := &deliverylog.Record{
		MessageID:    a.msgMeta.ID,
		Time:         time.Now().UTC(),
		StartedAt:    a.startedAt,
		Sender:       a.sender,
		SenderDomain: deliverylog.DomainOf(a.sender),
		Scope:        a.scope,
		Recipients:   recipients,
		Failure:      top,
	}
	a.mu.Unlock()

	a.sink.Submit(record)
}

func hasFailedRecipient(recipients []deliverylog.RecipientResult) bool {
	for _, recipient := range recipients {
		if recipient.Status != deliverylog.StatusSuccess && recipient.Status != "" {
			return true
		}
	}
	return false
}

type auditStatusCollector struct {
	audit   *deliveryAudit
	wrapped module.StatusCollector
}

func (c auditStatusCollector) SetStatus(rcptTo string, err error) {
	c.audit.ObserveStatus(rcptTo, err)
	c.wrapped.SetStatus(rcptTo, err)
}
