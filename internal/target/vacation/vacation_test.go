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
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-smtp"
	"github.com/stretchr/testify/require"

	"github.com/foxcpp/maddy/framework/buffer"
	"github.com/foxcpp/maddy/framework/config"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/module"
	smtp_downstream "github.com/foxcpp/maddy/internal/target/smtp"
	"github.com/foxcpp/maddy/internal/testutils"
)

type recordedMessage struct {
	from   string
	rcpts  []string
	header textproto.Header
	body   []byte
}

type recordingTarget struct {
	mu       sync.Mutex
	messages []recordedMessage
}

func (t *recordingTarget) StartDelivery(_ context.Context, _ *module.MsgMetadata, mailFrom string) (module.Delivery, error) {
	return &recordingDelivery{target: t, from: mailFrom}, nil
}

func (t *recordingTarget) snapshot() []recordedMessage {
	t.mu.Lock()
	defer t.mu.Unlock()
	result := make([]recordedMessage, len(t.messages))
	copy(result, t.messages)
	return result
}

type recordingDelivery struct {
	target *recordingTarget
	from   string
	rcpts  []string
	header textproto.Header
	body   []byte
}

func (d *recordingDelivery) AddRcpt(_ context.Context, to string, _ smtp.RcptOptions) error {
	d.rcpts = append(d.rcpts, to)
	return nil
}

func (d *recordingDelivery) Body(_ context.Context, header textproto.Header, body buffer.Buffer) error {
	d.header = header.Copy()
	reader, err := body.Open()
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()
	d.body, err = io.ReadAll(reader)
	return err
}

func (d *recordingDelivery) Commit(_ context.Context) error {
	d.target.mu.Lock()
	defer d.target.mu.Unlock()
	d.target.messages = append(d.target.messages, recordedMessage{
		from:   d.from,
		rcpts:  append([]string(nil), d.rcpts...),
		header: d.header.Copy(),
		body:   append([]byte(nil), d.body...),
	})
	return nil
}

func (d *recordingDelivery) Abort(context.Context) error { return nil }

type blockingReplyTarget struct {
	started chan struct{}
	once    sync.Once
	calls   atomic.Int64
	release chan struct{}
}

func newBlockingReplyTarget() *blockingReplyTarget {
	return &blockingReplyTarget{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (t *blockingReplyTarget) StartDelivery(context.Context, *module.MsgMetadata, string) (module.Delivery, error) {
	return &blockingReplyDelivery{target: t}, nil
}

type blockingReplyDelivery struct {
	target *blockingReplyTarget
}

func (d *blockingReplyDelivery) AddRcpt(context.Context, string, smtp.RcptOptions) error {
	return nil
}

func (d *blockingReplyDelivery) Body(context.Context, textproto.Header, buffer.Buffer) error {
	d.target.calls.Add(1)
	d.target.once.Do(func() { close(d.target.started) })
	<-d.target.release
	return nil
}

func (d *blockingReplyDelivery) Commit(context.Context) error { return nil }
func (d *blockingReplyDelivery) Abort(context.Context) error  { return nil }

func newTestModule(t *testing.T, next, reply module.DeliveryTarget) *Module {
	t.Helper()
	return newTestModuleWithOptions(t, next, reply, func(*Module) {})
}

func newTestModuleWithOptions(t *testing.T, next, reply module.DeliveryTarget, configure func(*Module)) *Module {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "vacation.db"))
	require.NoError(t, err)

	m := &Module{
		modName:         modName,
		instName:        "test",
		log:             testutils.Logger(t, "vacation"),
		store:           store,
		next:            next,
		replyTarget:     reply,
		hostname:        "maddy.test",
		dedupeWindow:    24 * time.Hour,
		workerCount:     2,
		sendTimeout:     5 * time.Second,
		pollInterval:    5 * time.Millisecond,
		shutdownTimeout: 2 * time.Second,
		maxAttempts:     3,
		backoffBase:     10 * time.Millisecond,
		suppressBulk:    true,
		now:             time.Now,
	}
	configure(m)
	require.NoError(t, m.Start())
	t.Cleanup(func() { _ = m.Stop() })
	return m
}

func testMessageHeader(subject, messageID string) textproto.Header {
	header := textproto.Header{}
	header.Add("From", "Sender <sender@example.com>")
	header.Add("Subject", subject)
	if messageID != "" {
		header.Add("Message-ID", messageID)
	}
	return header
}

func deliverTestMessage(t *testing.T, m *Module, from string, recipients []string, header textproto.Header, body string) {
	t.Helper()
	meta := &module.MsgMetadata{ID: fmt.Sprintf("test-%d", time.Now().UnixNano()), OriginalFrom: from}
	delivery, err := m.StartDelivery(context.Background(), meta, from)
	require.NoError(t, err)

	for _, recipient := range recipients {
		require.NoError(t, delivery.AddRcpt(context.Background(), recipient, smtp.RcptOptions{}))
	}
	require.NoError(t, delivery.Body(context.Background(), header, buffer.MemoryBuffer{Slice: []byte(body)}))
	require.NoError(t, delivery.Commit(context.Background()))
}

func waitForRecordedMessages(t *testing.T, target *recordingTarget, count int) []recordedMessage {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(target.snapshot()) >= count
	}, 3*time.Second, 5*time.Millisecond)
	return target.snapshot()
}

func TestVacationSendsOncePerSenderAndWindow(t *testing.T) {
	ctx := context.Background()
	next := &recordingTarget{}
	replies := &recordingTarget{}
	m := newTestModule(t, next, replies)

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	current := base
	m.now = func() time.Time { return current }
	m.store.now = func() time.Time { return current }

	settings := Settings{
		Owner:       "alice@example.com",
		Start:       base.Add(-time.Hour),
		End:         base.Add(48 * time.Hour),
		Subject:     "Out of office",
		Body:        "I am on vacation.\r\nPlease contact the team for urgent matters.",
		FromName:    "Alice Example",
		FromAddress: "alice@example.com",
	}
	require.NoError(t, m.store.SetSettings(ctx, settings))

	deliverTestMessage(t, m, "bob@example.com", []string{"alice@example.com"},
		testMessageHeader("Question about the project", "<msg-1@example.com>"), "Hello Alice\r\n")

	messages := waitForRecordedMessages(t, replies, 1)
	require.Len(t, messages, 1)
	reply := messages[0]
	require.Equal(t, "alice@example.com", reply.from)
	require.Equal(t, []string{"bob@example.com"}, reply.rcpts)
	require.Equal(t, "auto-replied", reply.header.Get("Auto-Submitted"))
	require.Contains(t, reply.header.Get("From"), "Alice Example")
	require.Contains(t, reply.header.Get("From"), "alice@example.com")
	require.Equal(t, "Auto: Out of office", reply.header.Get("Subject"))
	require.Equal(t, "<msg-1@example.com>", reply.header.Get("In-Reply-To"))
	require.Contains(t, reply.header.Get("References"), "<msg-1@example.com>")
	require.Contains(t, string(reply.body), "I am on vacation.")

	// A second message from the same sender is accepted for delivery but does
	// not create another vacation reply.
	deliverTestMessage(t, m, "bob@example.com", []string{"alice@example.com"},
		testMessageHeader("Another question", "<msg-2@example.com>"), "Again\r\n")
	time.Sleep(100 * time.Millisecond)
	require.Len(t, replies.snapshot(), 1)
	require.Len(t, next.snapshot(), 2)

	// Still inside the configurable 24-hour window.
	current = base.Add(23 * time.Hour)
	deliverTestMessage(t, m, "bob@example.com", []string{"alice@example.com"},
		testMessageHeader("Still waiting", "<msg-3@example.com>"), "Third\r\n")
	time.Sleep(100 * time.Millisecond)
	require.Len(t, replies.snapshot(), 1)

	// After the window elapses, the same sender may receive another reply.
	current = base.Add(25 * time.Hour)
	deliverTestMessage(t, m, "bob@example.com", []string{"alice@example.com"},
		testMessageHeader("New day", "<msg-4@example.com>"), "Fourth\r\n")
	messages = waitForRecordedMessages(t, replies, 2)
	require.Len(t, messages, 2)
	require.Equal(t, "bob@example.com", messages[1].rcpts[0])
}

func TestVacationSkipsAutomaticMessagesAndBounces(t *testing.T) {
	next := &recordingTarget{}
	replies := &recordingTarget{}
	m := newTestModule(t, next, replies)

	settings := testSettings("alice@example.com", time.Now())
	require.NoError(t, m.store.SetSettings(context.Background(), settings))

	bounceHeader := textproto.Header{}
	bounceHeader.Add("Subject", "Undelivered Mail Returned to Sender")
	bounceHeader.Add("Return-Path", "<>")
	bounceHeader.Add("Auto-Submitted", "auto-generated")
	deliverTestMessage(t, m, "", []string{"alice@example.com"}, bounceHeader, "bounce\r\n")

	autoHeader := testMessageHeader("Vacation response", "<auto-msg@example.com>")
	autoHeader.Add("Auto-Submitted", "auto-replied")
	deliverTestMessage(t, m, "automated@example.com", []string{"alice@example.com"}, autoHeader, "auto\r\n")

	listHeader := testMessageHeader("List discussion", "<list-msg@example.org>")
	listHeader.Add("List-Id", "Example List <list.example.org>")
	deliverTestMessage(t, m, "list@example.org", []string{"alice@example.com"}, listHeader, "list\r\n")

	require.Never(t, func() bool { return len(replies.snapshot()) > 0 }, 300*time.Millisecond, 10*time.Millisecond)
	require.Len(t, next.snapshot(), 3, "normal mail delivery must still happen")
}

func TestVacationStopsAfterEndTime(t *testing.T) {
	next := &recordingTarget{}
	replies := &recordingTarget{}
	m := newTestModule(t, next, replies)

	settings := Settings{
		Owner:   "gone@example.com",
		Start:   time.Now().Add(-2 * time.Hour),
		End:     time.Now().Add(-time.Minute),
		Subject: "Out of office",
		Body:    "Already back.",
	}
	require.NoError(t, m.store.SetSettings(context.Background(), settings))

	deliverTestMessage(t, m, "bob@example.com", []string{"gone@example.com"},
		testMessageHeader("Hello", "<expired@example.com>"), "body\r\n")

	require.Never(t, func() bool { return len(replies.snapshot()) > 0 }, 300*time.Millisecond, 10*time.Millisecond)
	require.Len(t, next.snapshot(), 1)
}

func TestVacationEnqueueDoesNotBlockOnSlowReplySender(t *testing.T) {
	next := &recordingTarget{}
	replySender := newBlockingReplyTarget()
	m := newTestModuleWithOptions(t, next, replySender, func(m *Module) {
		m.workerCount = 1
		m.pollInterval = time.Millisecond
	})

	settings := testSettings("load@example.com", time.Now())
	require.NoError(t, m.store.SetSettings(context.Background(), settings))

	deliverTestMessage(t, m, "slow-0@example.com", []string{"load@example.com"},
		testMessageHeader("First", "<load-0@example.com>"), "body\r\n")
	select {
	case <-replySender.started:
	case <-time.After(2 * time.Second):
		t.Fatal("reply worker did not start")
	}

	const messageCount = 50
	start := time.Now()
	for i := 1; i <= messageCount; i++ {
		deliverTestMessage(t, m, fmt.Sprintf("load-%d@example.com", i), []string{"load@example.com"},
			testMessageHeader(fmt.Sprintf("Load %d", i), fmt.Sprintf("<load-%d@example.com>", i)), "body\r\n")
	}
	enqueueDuration := time.Since(start)
	require.Less(t, enqueueDuration, 10*time.Second, "acceptance path was blocked by reply sending")
	require.Len(t, next.snapshot(), messageCount+1)

	close(replySender.release)
	require.Eventually(t, func() bool {
		return replySender.calls.Load() == messageCount+1
	}, 5*time.Second, 5*time.Millisecond)

	require.NoError(t, m.Stop())
}

func TestVacationReplyUsesConfiguredSMTPServer(t *testing.T) {
	backend, server := testutils.SMTPServer(t, "127.0.0.1:0")
	defer func() { require.NoError(t, server.Close()) }()

	replyModule, err := smtp_downstream.New(container.New(), "target.smtp", "")
	require.NoError(t, err)
	replyConfig := config.NewMap(nil, config.Node{Children: []config.Node{
		{Name: "hostname", Args: []string{"maddy.test"}},
		{Name: "starttls", Args: []string{"no"}},
	}})
	require.NoError(t, replyModule.Configure([]string{"tcp://" + server.Addr}, replyConfig))

	next := &recordingTarget{}
	m := newTestModule(t, next, replyModule.(module.DeliveryTarget))
	settings := Settings{
		Owner:       "smtp-alice@example.com",
		Start:       time.Now().Add(-time.Hour),
		End:         time.Now().Add(24 * time.Hour),
		Subject:     "Out of office",
		Body:        "Vacation reply over real SMTP.",
		FromName:    "Alice",
		FromAddress: "smtp-alice@example.com",
	}
	require.NoError(t, m.store.SetSettings(context.Background(), settings))

	deliverTestMessage(t, m, "smtp-bob@example.com", []string{"smtp-alice@example.com"},
		testMessageHeader("SMTP question", "<smtp-original@example.com>"), "hello\r\n")

	require.Eventually(t, func() bool { return len(backend.Messages) == 1 }, 5*time.Second, 10*time.Millisecond)
	msg := backend.Messages[0]
	require.Equal(t, "smtp-alice@example.com", msg.From)
	require.Equal(t, []string{"smtp-bob@example.com"}, msg.To)
	data := string(msg.Data)
	require.Contains(t, data, "Auto-Submitted: auto-replied")
	require.Contains(t, data, "Auto: Out of office")
	require.Contains(t, data, "Vacation reply over real SMTP.")
	require.Contains(t, data, "In-Reply-To: <smtp-original@example.com>")
}
