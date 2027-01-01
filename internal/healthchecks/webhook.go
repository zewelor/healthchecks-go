package healthchecks

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	webhookRequestTimeout  = 10 * time.Second
	webhookResponseLimit   = 4096
	maxWebhookMessageRunes = 1000
	webhookRetryBase       = time.Second
	webhookRetryMaximum    = 5 * time.Minute
	maxWebhookRetryAfter   = 24 * time.Hour
)

// delivery identifies one attempt to send a persisted notification.
type delivery struct {
	token, recipientID string
	completedAt        time.Time
	cancel             context.CancelFunc
	ctx                context.Context
	checkID            string
	revision           uint64
	status             string
	url                string
	body               []byte
}

// RunWebhook runs the engine's single webhook delivery worker until ctx is
// cancelled. The application starts exactly one worker for each engine.
func (e *Engine) RunWebhook(ctx context.Context) {
	if e.store != nil {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			e.listenForChanges(ctx)
		}()
		defer func() { <-stopped }()
	}
	client := &http.Client{
		Timeout: webhookRequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			// Webhook URLs can contain credentials in their query string. Do not
			// forward those credentials to another host or expose redirect URLs.
			return http.ErrUseLastResponse
		},
	}
	var done <-chan struct{}
	for ctx.Err() == nil {
		d, wakeAt := e.prepareScheduledDelivery(ctx, done != nil)
		if d != nil {
			finished := make(chan struct{})
			done = finished
			go func() {
				defer close(finished)
				e.sendDelivery(ctx, client, d)
			}()
		}

		var timer *time.Timer
		var timerC <-chan time.Time
		if !wakeAt.IsZero() {
			timer = time.NewTimer(time.Until(wakeAt))
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-timerC:
		case <-done:
			done = nil
		}
		if timer != nil {
			timer.Stop()
		}
	}
	if done != nil {
		<-done
	}
}

func (e *Engine) sendDelivery(ctx context.Context, client *http.Client, d *delivery) {
	status, retryAfter, err := deliverWebhook(client, d)
	for e.finishDelivery(d, status, retryAfter, err) != nil {
		select {
		case <-ctx.Done():
			// The first acknowledgement can discover a dead session.
			// Allow one bounded reconnect before the sender exits.
			if ackErr := e.finishDelivery(d, status, retryAfter, err); ackErr != nil {
				slog.Error("Webhook result could not be saved during shutdown", "error", ackErr)
			}
			return
		case <-time.After(time.Second):
		}
	}
}

func (e *Engine) prepareScheduledDelivery(parent context.Context, busy bool) (*delivery, time.Time) {
	if busy {
		// Cancelling a transaction discards the sender session. Let the
		// bounded evaluation finish while the outstanding request drains.
		parent = context.WithoutCancel(parent)
	}
	var d *delivery
	var wait time.Duration
	// Anchor relative waits before the transaction so a slow read or commit
	// cannot extend them. An early wake only rechecks the database clock.
	started := time.Now()
	err := e.transact(parent, nil, func(now time.Time) {
		if e.store != nil {
			wait = 30 * time.Second
			if !e.store.sender || !e.store.listening.Load() {
				wait = time.Second
			}
		}
		if !busy {
			var retry time.Duration
			d, retry = e.prepareDeliveryLocked(parent, now)
			wait = earlierWait(wait, retry)
		} else {
			e.evaluateLocked(now)
		}
		for _, s := range e.checks {
			if s.config.Paused || s.down {
				continue
			}
			wait = earlierWait(wait, s.nextDue.Sub(now))
			wait = earlierWait(wait, s.nextDue.Add(s.config.grace).Sub(now))
			if !s.started.IsZero() {
				wait = earlierWait(wait, s.started.Add(s.config.grace).Sub(now))
			}
		}
	})
	if err != nil {
		if parent.Err() == nil {
			slog.Error("State evaluation failed", "error", err)
		}
		return nil, time.Now().Add(time.Second)
	}
	if wait == 0 {
		return d, time.Time{}
	}
	return d, started.Add(wait)
}

func earlierWait(wait, candidate time.Duration) time.Duration {
	if candidate > 0 && (wait == 0 || candidate < wait) {
		return candidate
	}
	return wait
}

func (e *Engine) prepareDeliveryLocked(parent context.Context, now time.Time) (*delivery, time.Duration) {
	e.evaluateLocked(now)
	if parent.Err() != nil || (e.store != nil && !e.store.sender) {
		return nil, 0
	}
	if now.Before(e.webhookNotBefore) {
		return nil, e.webhookNotBefore.Sub(now)
	}
	var earliest time.Time
	for id, s := range e.checks {
		if !s.config.Notify || s.config.Paused || e.webhook == nil || s.flight != nil {
			continue
		}
		if now.Before(s.nextAttempt) {
			if earliest.IsZero() || s.nextAttempt.Before(earliest) {
				earliest = s.nextAttempt
			}
			continue
		}
		reconcile := s.pending != nil && s.pending.Reconcile
		if s.pending != nil && !reconcile {
			return e.startDelivery(parent, id, s), 0
		}
		// Either status may have arrived last. Rebuild a correction from
		// current state, including on retry after another transition.
		status := ""
		switch {
		case s.status == "down" && (reconcile || !s.notifiedDown):
			status = "down"
		case (s.status == "up" || s.status == "grace") && (reconcile || s.notifiedDown):
			status = "up"
		default:
			continue
		}
		if s.failedRevision == s.revision {
			continue
		}

		detailURL := e.publicURL + "/checks/" + s.config.Key
		event := WebhookEvent{
			Status:           status,
			Name:             s.config.Name,
			UniqueKey:        s.config.Key,
			DependsOnRegions: append([]string{}, s.config.DependsOnRegions...),
			Reason:           s.reason,
			Time:             now,
			URL:              detailURL,
			Message:          webhookMessage(status, s.config.Name, s.reason, detailURL),
		}
		body, err := e.webhook.render(event)
		if err != nil {
			s.deliveryError = "webhook payload could not be rendered"
			s.failedRevision = s.revision
			continue
		}
		s.pending = &pendingDelivery{Revision: s.revision, Status: status, Body: body, Reconcile: reconcile}
		return e.startDelivery(parent, id, s), 0
	}
	if earliest.IsZero() {
		return nil, 0
	}
	return nil, earliest.Sub(now)
}

func (e *Engine) startDelivery(parent context.Context, id string, s *checkState) *delivery {
	// During a rolling shutdown, drain the current HTTP request under the
	// client timeout and commit its result before releasing the sender lock.
	if e.store != nil {
		parent = context.WithoutCancel(parent)
	}
	requestCtx, cancel := context.WithCancel(parent)
	p := s.pending
	// Keep the same recipient across attempts, recoveries and new outages.
	// Reload resets it when notifications stop or the webhook changes.
	if s.recipientID == "" {
		s.recipientID = rand.Text()
	}
	p.ID = rand.Text()
	d := &delivery{cancel: cancel, ctx: requestCtx, checkID: id, token: p.ID, recipientID: s.recipientID, revision: p.Revision, status: p.Status, url: e.webhook.URL, body: p.Body}
	s.flight = d
	return d
}

func deliverWebhook(client *http.Client, d *delivery) (status int, retryAfter string, requestErr error) {
	req, err := http.NewRequestWithContext(d.ctx, http.MethodPost, d.url, bytes.NewReader(d.body))
	if err != nil {
		// Config validation makes this unreachable for normal operation. Keep
		// the raw error private because it can contain the webhook URL.
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, webhookResponseLimit))
	return resp.StatusCode, resp.Header.Get("Retry-After"), nil
}

func (e *Engine) finishDelivery(d *delivery, status int, retryAfter string, requestErr error) error {
	e.mu.Lock()
	attempt := e.now()
	if d.completedAt.IsZero() {
		d.completedAt = attempt
	}
	elapsed := attempt.Sub(d.completedAt)
	e.mu.Unlock()
	wake := false
	err := e.transact(context.Background(), nil, func(now time.Time) {
		// Measure time spent retrying the acknowledgement locally, keeping
		// persisted retry deadlines on the same clock as the next sender.
		wake = e.finishDeliveryLocked(d, status, retryAfter, requestErr, now.Add(-elapsed))
	})
	if err == nil && wake {
		e.signal()
	}
	return err
}

func (e *Engine) finishDeliveryLocked(d *delivery, status int, retryAfter string, requestErr error, completedAt time.Time) bool {
	retryable := requestErr != nil || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
	receiverDelay := time.Duration(-1)
	// Receiver-level feedback survives removal of the originating check. Ignore
	// responses from a previous URL and cancellations without an HTTP response.
	if retryable && requestErr == nil && e.webhook != nil && e.webhook.URL == d.url {
		receiverDelay = retryAfterDelay(retryAfter, completedAt)
		if receiverDelay >= 0 {
			if deadline := completedAt.Add(receiverDelay); deadline.After(e.webhookNotBefore) {
				e.webhookNotBefore = deadline
			}
		}
	}
	s := e.checks[d.checkID]
	if s == nil || s.recipientID != d.recipientID {
		d.cancel()
		return false
	}
	if s.flight == d {
		s.flight = nil
	}
	p := s.pending
	if requestErr == nil && status >= http.StatusOK && status < http.StatusMultipleChoices {
		switch {
		case p == nil:
			if s.notifiedDown == (d.status == "down") {
				return false
			}
			if d.revision != s.revision {
				// The opposite status may already be acknowledged. An old
				// success cannot confirm a new outage or recovery.
				s.pending = &pendingDelivery{ID: d.token, Status: d.status, Body: d.body, Reconcile: true}
				return true
			}
		case p.Status != d.status:
			// Acknowledgement order need not match arrival order. Invalidate
			// the revision (which starts at one), but keep the attempt ID
			// so a failure of the in-flight request is still handled.
			p.Reconcile = true
			p.Revision = 0
			return true
		case p.Revision != d.revision || (p.Reconcile && p.ID != d.token):
			// An older success cannot confirm a newer notification. If
			// that attempt fails, the receiver still needs current state.
			p.Reconcile = true
			return false
		}
		s.pending = nil
		s.deliveryError = ""
		s.attempts = 0
		s.nextAttempt = time.Time{}
		s.failedRevision = 0
		s.notifiedDown = d.status == "down"
		return true
	}

	// Only the latest attempt can fail the notification.
	if p == nil || p.ID != d.token {
		return false
	}
	if d.ctx.Err() != nil {
		// Shutdown cancellation is not a delivery failure. A future worker can
		// resume this state; a reload has already detached the flight above.
		return true
	}
	if !p.Reconcile {
		s.pending = nil
	}

	if retryable {
		if s.revision != d.revision {
			// Do not count an old delivery failure against the newer state.
			// The receiver's shared pause still applies.
			return true
		}
		s.attempts++
		delay := retryDelay(s.attempts)
		if requestErr == nil {
			if receiverDelay >= 0 {
				delay = receiverDelay
			}
			s.deliveryError = fmt.Sprintf("webhook returned HTTP %d; retry scheduled", status)
		} else {
			s.deliveryError = "webhook request failed; retry scheduled"
		}
		s.nextAttempt = completedAt.Add(delay)
		return true
	}

	if s.revision == d.revision {
		if status != 0 {
			s.deliveryError = fmt.Sprintf("webhook returned HTTP %d", status)
		} else {
			s.deliveryError = "webhook request could not be created"
		}
		s.failedRevision = s.revision
	}
	return true
}

func retryDelay(attempt int) time.Duration {
	delay := webhookRetryBase
	for i := 1; i < attempt && delay < webhookRetryMaximum; i++ {
		if delay > webhookRetryMaximum/2 {
			return webhookRetryMaximum
		}
		delay *= 2
	}
	if delay > webhookRetryMaximum {
		return webhookRetryMaximum
	}
	return delay
}

// retryAfterDelay returns -1 when the header is absent or invalid.
func retryAfterDelay(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return -1
	}
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		if seconds >= uint64(maxWebhookRetryAfter/time.Second) {
			return maxWebhookRetryAfter
		}
		return time.Duration(seconds) * time.Second
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return -1
	}
	delay := when.Sub(now)
	if delay < 0 {
		return 0
	}
	return min(delay, maxWebhookRetryAfter)
}

func webhookMessage(status, name, reason, detailURL string) string {
	var message string
	if status == "down" {
		message = name + " is down"
		if reason != "" {
			message += ": " + reason
		}
	} else {
		message = name + " recovered"
	}
	message += "\n" + detailURL
	return limitRunes(message, maxWebhookMessageRunes)
}

func limitRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
