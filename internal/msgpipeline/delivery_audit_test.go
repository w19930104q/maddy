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
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-smtp"
	"github.com/foxcpp/maddy/framework/buffer"
	"github.com/foxcpp/maddy/framework/exterrors"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/internal/deliverylog"
	"github.com/foxcpp/maddy/internal/testutils"
	"github.com/stretchr/testify/require"
)

type fakeDeliverySink struct {
	mu      sync.Mutex
	records []*deliverylog.Record
}

func (s *fakeDeliverySink) Submit(record *deliverylog.Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
}

func (s *fakeDeliverySink) snapshot() []*deliverylog.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*deliverylog.Record(nil), s.records...)
}

func deliveryAuditPipeline(t *testing.T, sink deliverylog.Sink, target module.DeliveryTarget) *MsgPipeline {
	t.Helper()
	return &MsgPipeline{
		msgpipelineCfg: msgpipelineCfg{
			defaultSource: sourceBlock{
				defaultRcpt: &rcptBlock{targets: []module.DeliveryTarget{target}},
			},
			deliveryLog: sink,
		},
		Log:        testutils.Logger(t, "msgpipeline-audit"),
		AuditScope: "test-pipeline",
	}
}

func TestMsgPipelineDeliveryLogSuccess(t *testing.T) {
	ctx := context.Background()
	sink := &fakeDeliverySink{}
	target := &testutils.Target{}
	p := deliveryAuditPipeline(t, sink, target)

	delivery, err := p.StartDelivery(ctx, &module.MsgMetadata{ID: "audit-success"}, "Sender@Example.COM")
	require.NoError(t, err)
	require.NoError(t, delivery.AddRcpt(ctx, "User@Example.COM", smtp.RcptOptions{}))
	require.NoError(t, delivery.Body(ctx, textproto.Header{}, buffer.MemoryBuffer{Slice: []byte("secret message body")}))
	require.NoError(t, delivery.Commit(ctx))

	records := sink.snapshot()
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, "audit-success", record.MessageID)
	require.Equal(t, "sender@example.com", record.Sender)
	require.Equal(t, "test-pipeline", record.Scope)
	require.Nil(t, record.Failure)
	require.Len(t, record.Recipients, 1)
	require.Equal(t, "user@example.com", record.Recipients[0].Address)
	require.Equal(t, deliverylog.StatusSuccess, record.Recipients[0].Status)

	data, err := json.Marshal(record)
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret message body")
}

func TestMsgPipelineDeliveryLogRecipientRejection(t *testing.T) {
	ctx := context.Background()
	sink := &fakeDeliverySink{}
	rejectErr := &exterrors.SMTPError{
		Code:         550,
		EnhancedCode: exterrors.EnhancedCode{5, 1, 1},
		Message:      "User doesn't exist",
		Reason:       "internal rejection reason",
		Err:          errors.New("secret body or config detail"),
	}
	p := deliveryAuditPipeline(t, sink, &testutils.Target{})
	p.defaultSource.defaultRcpt.rejectErr = rejectErr

	delivery, err := p.StartDelivery(ctx, &module.MsgMetadata{ID: "audit-rcpt-reject"}, "sender@example.com")
	require.NoError(t, err)
	err = delivery.AddRcpt(ctx, "missing@example.com", smtp.RcptOptions{})
	require.Error(t, err)
	require.NoError(t, delivery.Abort(ctx))

	records := sink.snapshot()
	require.Len(t, records, 1)
	record := records[0]
	require.Len(t, record.Recipients, 1)
	recipient := record.Recipients[0]
	require.Equal(t, "missing@example.com", recipient.Address)
	require.Equal(t, deliverylog.StatusRejected, recipient.Status)
	require.Equal(t, deliverylog.CategoryRecipientUnknown, recipient.Category)
	require.Equal(t, 550, recipient.Code)
	require.Equal(t, "5.1.1", recipient.EnhancedCode)

	data, err := json.Marshal(record)
	require.NoError(t, err)
	require.NotContains(t, string(data), "secret body or config detail")
	require.NotContains(t, string(data), "internal rejection reason")
}

func TestMsgPipelineDeliveryLogSenderRejectionAtStart(t *testing.T) {
	ctx := context.Background()
	sink := &fakeDeliverySink{}
	rejectErr := &exterrors.SMTPError{
		Code:         501,
		EnhancedCode: exterrors.EnhancedCode{5, 1, 8},
		Message:      "Use submission",
	}
	p := &MsgPipeline{
		msgpipelineCfg: msgpipelineCfg{
			defaultSource: sourceBlock{rejectErr: rejectErr},
			deliveryLog:   sink,
		},
		Log: testutils.Logger(t, "msgpipeline-audit-start"),
	}

	_, err := p.StartDelivery(ctx, &module.MsgMetadata{ID: "audit-sender-reject"}, "local@example.org")
	require.Error(t, err)

	records := sink.snapshot()
	require.Len(t, records, 1)
	record := records[0]
	require.Empty(t, record.Recipients)
	require.NotNil(t, record.Failure)
	require.Equal(t, deliverylog.StatusRejected, record.Failure.Status)
	require.Equal(t, deliverylog.CategorySenderPolicy, record.Failure.Category)
	require.Equal(t, 501, record.Failure.Code)
}

func TestMsgPipelineDeliveryLogPartialLMTPStatus(t *testing.T) {
	ctx := context.Background()
	sink := &fakeDeliverySink{}
	rejectErr := &exterrors.SMTPError{
		Code:         550,
		EnhancedCode: exterrors.EnhancedCode{5, 1, 1},
		Message:      "User doesn't exist",
	}
	target := &testutils.Target{
		PartialBodyErr: map[string]error{
			"bad@example.org": rejectErr,
		},
	}
	p := deliveryAuditPipeline(t, sink, target)

	delivery, err := p.StartDelivery(ctx, &module.MsgMetadata{ID: "audit-partial"}, "sender@example.com")
	require.NoError(t, err)
	require.NoError(t, delivery.AddRcpt(ctx, "bad@example.org", smtp.RcptOptions{}))
	require.NoError(t, delivery.AddRcpt(ctx, "good@example.org", smtp.RcptOptions{}))

	collector := multipleErrs{}
	partial, ok := delivery.(module.PartialDelivery)
	require.True(t, ok)
	partial.BodyNonAtomic(ctx, collector, textproto.Header{}, buffer.MemoryBuffer{Slice: []byte("body")})
	require.Error(t, collector["bad@example.org"])
	require.NoError(t, delivery.Commit(ctx))

	records := sink.snapshot()
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, deliverylog.StatusPartial, deliverylog.AggregateStatus(record.Recipients, record.Failure))
	require.Len(t, record.Recipients, 2)

	byAddress := make(map[string]deliverylog.RecipientResult, len(record.Recipients))
	for _, recipient := range record.Recipients {
		byAddress[recipient.Address] = recipient
	}
	require.Equal(t, deliverylog.StatusRejected, byAddress["bad@example.org"].Status)
	require.Equal(t, deliverylog.CategoryRecipientUnknown, byAddress["bad@example.org"].Category)
	require.Equal(t, deliverylog.StatusSuccess, byAddress["good@example.org"].Status)
}
