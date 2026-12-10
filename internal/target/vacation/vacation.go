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
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/emersion/go-message/textproto"
	"github.com/emersion/go-smtp"
	"github.com/foxcpp/maddy/framework/buffer"
	"github.com/foxcpp/maddy/framework/config"
	modconfig "github.com/foxcpp/maddy/framework/config/module"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/log"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/framework/module/modules"
	"github.com/foxcpp/maddy/internal/target"
)

const modName = "target.vacation"

// ErrVacationExpired is returned by a worker when a queued reply's interval
// has already ended.
var ErrVacationExpired = errors.New("vacation interval has ended")

// Module wraps a normal delivery target and schedules vacation replies after
// successful delivery.
type Module struct {
	modName  string
	instName string
	log      *log.Logger

	store        *Store
	next         module.DeliveryTarget
	replyTarget  module.DeliveryTarget
	hostname     string
	dedupeWindow time.Duration

	workerCount     int
	sendTimeout     time.Duration
	pollInterval    time.Duration
	shutdownTimeout time.Duration
	maxAttempts     int
	backoffBase     time.Duration
	suppressBulk    bool

	now func() time.Time

	startOnce sync.Once
	startErr  error

	stopOnce       sync.Once
	closeStoreOnce sync.Once
	workerCtx      context.Context
	cancelWorkers  context.CancelFunc
	stopCh         chan struct{}
	wake           chan struct{}
	wg             sync.WaitGroup
}

var (
	_ module.Module            = (*Module)(nil)
	_ module.DeliveryTarget    = (*Module)(nil)
	_ container.LifetimeModule = (*Module)(nil)
)

// New creates a new target.vacation module instance.
func New(c *container.C, modName, instName string) (module.Module, error) {
	return &Module{
		modName:         modName,
		instName:        instName,
		log:             c.DefaultLogger.Sublogger(modName),
		now:             time.Now,
		dedupeWindow:    24 * time.Hour,
		workerCount:     4,
		sendTimeout:     30 * time.Second,
		pollInterval:    100 * time.Millisecond,
		shutdownTimeout: 10 * time.Second,
		maxAttempts:     5,
		backoffBase:     time.Second,
		suppressBulk:    true,
	}, nil
}

// Configure reads the module configuration and opens persistent state.
func (m *Module) Configure(_ []string, cfg *config.Map) error {
	var dbPath string

	cfg.String("db", false, false, "", &dbPath)
	cfg.String("hostname", true, false, "", &m.hostname)
	cfg.Duration("dedupe_window", false, false, m.dedupeWindow, &m.dedupeWindow)
	cfg.Int("workers", false, false, m.workerCount, &m.workerCount)
	cfg.Duration("send_timeout", false, false, m.sendTimeout, &m.sendTimeout)
	cfg.Duration("poll_interval", false, false, m.pollInterval, &m.pollInterval)
	cfg.Duration("shutdown_timeout", false, false, m.shutdownTimeout, &m.shutdownTimeout)
	cfg.Int("max_attempts", false, false, m.maxAttempts, &m.maxAttempts)
	cfg.Duration("retry_backoff", false, false, m.backoffBase, &m.backoffBase)
	cfg.Bool("suppress_bulk_headers", false, true, &m.suppressBulk)
	cfg.Custom("deliver_to", false, true, nil, modconfig.DeliveryDirective, &m.next)
	cfg.Custom("reply_target", false, true, nil, modconfig.DeliveryDirective, &m.replyTarget)

	if _, err := cfg.Process(); err != nil {
		return err
	}

	if m.workerCount < 1 {
		return errors.New("target.vacation: workers must be at least 1")
	}
	if m.dedupeWindow <= 0 {
		return errors.New("target.vacation: dedupe_window must be positive")
	}
	if m.sendTimeout <= 0 || m.pollInterval <= 0 || m.shutdownTimeout <= 0 {
		return errors.New("target.vacation: timeouts and poll interval must be positive")
	}
	if m.maxAttempts < 1 {
		return errors.New("target.vacation: max_attempts must be at least 1")
	}
	if m.hostname == "" {
		m.hostname = "maddy.local"
	}
	if dbPath == "" {
		dbPath = filepath.Join(config.StateDirectory, "vacation.db")
	}

	store, err := OpenStore(dbPath)
	if err != nil {
		return err
	}
	m.store = store
	return nil
}

// Name implements module.Module.
func (m *Module) Name() string { return m.modName }

func (m *Module) effectiveShutdownTimeout() time.Duration {
	if m.shutdownTimeout > 0 {
		return m.shutdownTimeout
	}
	return 10 * time.Second
}

// InstanceName implements module.Module.
func (m *Module) InstanceName() string { return m.instName }

// Store exposes persistent state to the command-line management tool.
func (m *Module) Store() *Store { return m.store }

// Start launches the durable reply workers.
func (m *Module) Start() error {
	if m.store == nil {
		return errors.New("target.vacation: module is not configured")
	}
	m.startOnce.Do(func() {
		m.workerCtx, m.cancelWorkers = context.WithCancel(context.Background())
		m.stopCh = make(chan struct{})
		m.wake = make(chan struct{}, 1)

		if err := m.store.ResetProcessing(m.workerCtx); err != nil {
			m.startErr = err
			m.cancelWorkers()
			return
		}
		for i := 0; i < m.workerCount; i++ {
			m.wg.Add(1)
			go m.runWorker(i)
		}
	})
	return m.startErr
}

// Stop signals workers to stop and closes the state database.
func (m *Module) Stop() error {
	m.stopOnce.Do(func() {
		if m.stopCh != nil {
			close(m.stopCh)
		}
		if m.cancelWorkers != nil {
			m.cancelWorkers()
		}
	})

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(m.effectiveShutdownTimeout()):
		m.log.Error("vacation reply workers did not stop within shutdown timeout",
			errors.New("worker shutdown timed out"), "timeout", m.effectiveShutdownTimeout())
	}

	m.closeStoreOnce.Do(func() {
		if m.store != nil {
			if err := m.store.Close(); err != nil {
				m.log.Error("failed to close vacation state store", err)
			}
		}
	})
	return nil
}

// StartDelivery wraps the configured real delivery target.
func (m *Module) StartDelivery(ctx context.Context, msgMeta *module.MsgMetadata, mailFrom string) (module.Delivery, error) {
	if m.next == nil {
		return nil, errors.New("target.vacation: deliver_to target is not configured")
	}
	inner, err := m.next.StartDelivery(ctx, msgMeta, mailFrom)
	if err != nil {
		return nil, err
	}
	return &vacationDelivery{
		m:        m,
		log:      target.DeliveryLogger(m.log, msgMeta),
		meta:     msgMeta,
		mailFrom: mailFrom,
		inner:    inner,
	}, nil
}

func (m *Module) signalWorkers() {
	if m.wake == nil {
		return
	}
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Module) runWorker(id int) {
	defer m.wg.Done()
	defer func() {
		if recovered := recover(); recovered != nil {
			m.log.Error("panic in vacation reply worker", fmt.Errorf("%v", recovered), "worker", id)
		}
	}()

	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-m.wake:
		case <-ticker.C:
		}

		for {
			if m.isStopped() {
				return
			}
			job, err := m.store.ClaimJob(m.workerCtx)
			if err != nil {
				if errors.Is(err, context.Canceled) || m.isStopped() {
					return
				}
				m.log.Error("failed to claim vacation reply job", err)
				select {
				case <-m.stopCh:
					return
				case <-time.After(time.Second):
				}
				break
			}
			if job == nil {
				break
			}
			m.processJob(job)
		}
	}
}

func (m *Module) isStopped() bool {
	if m.stopCh == nil {
		return false
	}
	select {
	case <-m.stopCh:
		return true
	default:
		return false
	}
}

func (m *Module) processJob(job *Job) {
	defer func() {
		if recovered := recover(); recovered != nil {
			m.log.Error("panic while sending vacation reply", fmt.Errorf("%v", recovered), "job_id", job.ID)
			_ = m.store.MarkJobFailed(context.Background(), job.ID, fmt.Errorf("panic: %v", recovered))
		}
	}()

	ctx, cancel := context.WithTimeout(m.workerCtx, m.sendTimeout)
	defer cancel()

	err := m.deliverReply(ctx, job)
	if err == nil {
		if markErr := m.store.MarkJobSent(context.Background(), job.ID); markErr != nil {
			m.log.Error("failed to mark vacation reply as sent", markErr, "job_id", job.ID)
		}
		m.log.Msg("vacation reply sent", "job_id", job.ID,
			"owner", job.Request.Settings.Owner, "sender", job.Request.Sender)
		return
	}

	if errors.Is(err, ErrVacationExpired) {
		m.log.Msg("vacation reply discarded because interval ended", "job_id", job.ID)
		_ = m.store.MarkJobFailed(context.Background(), job.ID, err)
		return
	}

	m.log.Error("vacation reply delivery failed", err, "job_id", job.ID, "attempt", job.Attempts)
	if job.Attempts >= m.maxAttempts {
		_ = m.store.MarkJobFailed(context.Background(), job.ID, err)
		return
	}

	backoff := m.backoffBase * time.Duration(1<<min(job.Attempts-1, 5))
	if backoff > 5*time.Minute {
		backoff = 5 * time.Minute
	}
	if err := m.store.MarkJobRetry(context.Background(), job.ID, m.now().Add(backoff), err); err != nil {
		m.log.Error("failed to reschedule vacation reply", err, "job_id", job.ID)
	}
}

func (m *Module) deliverReply(ctx context.Context, job *Job) error {
	settings := job.Request.Settings
	if !settings.Active(m.now()) {
		return ErrVacationExpired
	}

	header, body, err := buildReplyMessage(job, m.now(), m.hostname)
	if err != nil {
		return err
	}

	fromAddress := settings.FromAddress
	if fromAddress == "" {
		fromAddress = settings.Owner
	}
	meta := &module.MsgMetadata{
		ID:           fmt.Sprintf("vacation-%d", job.ID),
		OriginalFrom: settings.Owner,
	}
	if !addressIsASCII(fromAddress) || !addressIsASCII(job.Request.Sender) {
		meta.SMTPOpts.UTF8 = true
	}

	delivery, err := m.replyTarget.StartDelivery(ctx, meta, fromAddress)
	if err != nil {
		return err
	}
	if err := delivery.AddRcpt(ctx, job.Request.Sender, smtp.RcptOptions{}); err != nil {
		_ = delivery.Abort(ctx)
		return err
	}
	if err := delivery.Body(ctx, header, buffer.MemoryBuffer{Slice: body}); err != nil {
		_ = delivery.Abort(ctx)
		return err
	}
	if err := delivery.Commit(ctx); err != nil {
		_ = delivery.Abort(ctx)
		return err
	}
	return nil
}

func addressIsASCII(addr string) bool {
	for _, r := range addr {
		if r > 127 {
			return false
		}
	}
	return true
}

type recipientRef struct {
	effective string
	original  string
}

type vacationDelivery struct {
	m    *Module
	log  *log.Logger
	meta *module.MsgMetadata

	mailFrom string
	inner    module.Delivery

	header     textproto.Header
	hasHeader  bool
	recipients []recipientRef

	partial  bool
	statuses map[string]error
}

func (d *vacationDelivery) AddRcpt(ctx context.Context, to string, opts smtp.RcptOptions) error {
	if err := d.inner.AddRcpt(ctx, to, opts); err != nil {
		return err
	}
	original := ""
	if d.meta != nil && d.meta.OriginalRcpts != nil {
		original = d.meta.OriginalRcpts[to]
	}
	d.recipients = append(d.recipients, recipientRef{effective: to, original: original})
	return nil
}

func (d *vacationDelivery) Body(ctx context.Context, header textproto.Header, body buffer.Buffer) error {
	d.header = header.Copy()
	d.hasHeader = true
	return d.inner.Body(ctx, header, body)
}

// BodyNonAtomic preserves per-recipient status reporting for wrapped partial
// delivery targets.
func (d *vacationDelivery) BodyNonAtomic(ctx context.Context, collector module.StatusCollector, header textproto.Header, body buffer.Buffer) {
	d.header = header.Copy()
	d.hasHeader = true
	d.partial = true
	d.statuses = make(map[string]error)

	if partial, ok := d.inner.(module.PartialDelivery); ok {
		tracker := &recipientStatusTracker{parent: collector, statuses: d.statuses}
		partial.BodyNonAtomic(ctx, tracker, header, body)
		return
	}

	if err := d.inner.Body(ctx, header, body); err != nil {
		for _, recipient := range d.recipients {
			d.statuses[recipient.effective] = err
			collector.SetStatus(recipient.effective, err)
		}
	}
}

func (d *vacationDelivery) Commit(ctx context.Context) error {
	if err := d.inner.Commit(ctx); err != nil {
		return err
	}
	d.m.scheduleMessage(context.Background(), d)
	return nil
}

func (d *vacationDelivery) Abort(ctx context.Context) error {
	return d.inner.Abort(ctx)
}

type recipientStatusTracker struct {
	parent   module.StatusCollector
	statuses map[string]error
	mu       sync.Mutex
}

func (t *recipientStatusTracker) SetStatus(rcptTo string, err error) {
	t.mu.Lock()
	t.statuses[rcptTo] = err
	t.mu.Unlock()
	t.parent.SetStatus(rcptTo, err)
}

func (m *Module) scheduleMessage(ctx context.Context, delivery *vacationDelivery) {
	if m.store == nil {
		return
	}
	if !delivery.hasHeader {
		m.log.Error("vacation scheduling skipped: message header was not captured",
			errors.New("missing message header"))
		return
	}

	destination, reason := inspectIncoming(delivery.header, delivery.mailFrom, m.suppressBulk)
	if reason != "" {
		delivery.log.Debugf("vacation reply not scheduled: %s", reason)
		return
	}

	seenOwners := make(map[string]struct{})
	for _, recipient := range delivery.recipients {
		candidates := []string{recipient.effective}
		if recipient.original != "" && recipient.original != recipient.effective {
			candidates = append(candidates, recipient.original)
		}

		var settings Settings
		var found bool
		for _, candidate := range candidates {
			loaded, ok, err := m.store.GetSettings(ctx, candidate)
			if err != nil {
				m.log.Error("failed to load vacation settings", err, "recipient", candidate)
				continue
			}
			if ok {
				settings = loaded
				found = true
				break
			}
		}
		if !found {
			continue
		}
		if _, duplicate := seenOwners[settings.Owner]; duplicate {
			continue
		}
		seenOwners[settings.Owner] = struct{}{}

		if delivery.partial && delivery.statuses != nil {
			if status, failed := delivery.statuses[recipient.effective]; failed && status != nil {
				delivery.log.Debugf("vacation reply skipped because delivery to %s failed: %v", recipient.effective, status)
				continue
			}
		}
		if !settings.Active(m.now()) {
			delivery.log.Debugf("vacation settings for %s are not active", settings.Owner)
			continue
		}

		request := ReplyRequest{
			Settings:           settings,
			Sender:             destination,
			OriginalMessageID:  delivery.header.Get("Message-ID"),
			OriginalSubject:    delivery.header.Get("Subject"),
			OriginalReferences: delivery.header.Get("References"),
		}
		enqueued, jobID, err := m.store.EnqueueReply(ctx, request, m.dedupeWindow)
		if err != nil {
			m.log.Error("failed to enqueue vacation reply", err, "owner", settings.Owner)
			continue
		}
		if enqueued {
			m.signalWorkers()
			delivery.log.Msg("vacation reply scheduled",
				"owner", settings.Owner, "sender", destination, "job_id", jobID)
		} else {
			delivery.log.DebugMsg("vacation reply suppressed by 24h dedupe",
				"owner", settings.Owner, "sender", destination)
		}
	}
}

func init() {
	modules.Register(modName, New)
}
