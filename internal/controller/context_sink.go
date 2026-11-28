package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/upbothq/upbot-go-sdk"
)

const (
	// Events and deployments per request, the limits of the API
	maxEventsPerRequest      = 100
	maxDeploymentsPerRequest = 50
	// Kept in memory while the API can't be reached, the oldest go first
	maxBuffered = 1000
	// Older ones are not worth sending: the API refuses events past its retention
	maxEventAge = 24 * time.Hour
	// How long a sent event or deployment is remembered, so watches firing again don't send it twice
	sentMemory = 2 * time.Hour
	// Longest Upbot title
	maxTitle = 200
	// Longest Upbot release
	maxRelease = 100
	// How long to stop sending after Upbot refused the API key
	pauseAfterRefusal = time.Hour
	// Shortest time between two flushes triggered by critical events
	minUrgentGap = 3 * time.Second
)

// incidentEvent is an event of POST /api/events.
type incidentEvent struct {
	MonitorID  string         `json:"monitor_id"`
	OccurredAt time.Time      `json:"occurred_at"`
	Source     string         `json:"source"`
	Type       string         `json:"type"`
	Severity   string         `json:"severity"`
	Title      string         `json:"title"`
	Details    map[string]any `json:"details,omitempty"`
	DedupeKey  string         `json:"dedupe_key"`
}

// incidentDeployment is a deployment of POST /api/deployments.
type incidentDeployment struct {
	MonitorID  string    `json:"monitor_id"`
	Release    string    `json:"release"`
	DeployedAt time.Time `json:"deployed_at"`
	Source     string    `json:"source"`
}

// EventSink buffers what the incident context controllers find and sends it to Upbot in batches,
// every FlushInterval. Each event is sent once: Upbot also drops the ones it already has.
type EventSink struct {
	ApiClient     *upbot.APIClient
	FlushInterval time.Duration

	mu          sync.Mutex
	events      []incidentEvent
	deployments []incidentDeployment
	sent        map[string]time.Time
	pausedUntil time.Time

	kickOnce sync.Once
	kick     chan struct{}
}

func (s *EventSink) remember(key string, now time.Time) bool {
	if s.sent == nil {
		s.sent = map[string]time.Time{}
	}
	if at, found := s.sent[key]; found && now.Sub(at) < sentMemory {
		return false
	}
	s.sent[key] = now
	return true
}

// Event queues an event for each monitor, unless it was already queued.
func (s *EventSink) Event(monitorIDs []string, at time.Time, eventType, severity, title, dedupeKey string, details map[string]any) {
	now := time.Now()
	if at.IsZero() {
		at = now
	}
	// A clock ahead of Upbot's would get the batch refused
	if at.After(now) {
		at = now
	}
	if now.Sub(at) > maxEventAge {
		return
	}
	if runes := []rune(title); len(runes) > maxTitle {
		title = string(runes[:maxTitle-1]) + "…"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range monitorIDs {
		if !s.remember("event|"+id+"|"+dedupeKey, now) {
			continue
		}
		s.events = append(s.events, incidentEvent{
			MonitorID:  id,
			OccurredAt: at.UTC(),
			Source:     "kubernetes",
			Type:       eventType,
			Severity:   severity,
			Title:      title,
			Details:    details,
			DedupeKey:  dedupeKey,
		})
	}
	if len(s.events) > maxBuffered {
		s.events = s.events[len(s.events)-maxBuffered:]
	}

	if severity == "critical" {
		select {
		case s.urgent() <- struct{}{}:
		default:
		}
	}
}

// Deployment queues a deployment for each monitor, unless it was already queued.
func (s *EventSink) Deployment(monitorIDs []string, release string, at time.Time) {
	now := time.Now()
	if at.IsZero() || at.After(now) {
		at = now
	}
	if runes := []rune(release); len(runes) > maxRelease {
		release = string(runes[:maxRelease])
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range monitorIDs {
		if !s.remember("deployment|"+id+"|"+release, now) {
			continue
		}
		s.deployments = append(s.deployments, incidentDeployment{
			MonitorID:  id,
			Release:    release,
			DeployedAt: at.UTC(),
			Source:     "kubernetes",
		})
	}
	if len(s.deployments) > maxBuffered {
		s.deployments = s.deployments[len(s.deployments)-maxBuffered:]
	}
}

// Start flushes every FlushInterval, and right away after a critical event, until the manager
// stops, then once more.
func (s *EventSink) Start(ctx context.Context) error {
	interval := s.FlushInterval
	if interval <= 0 {
		interval = 10 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastUrgent time.Time

	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.Flush(flushCtx)
			cancel()
			return nil
		case <-ticker.C:
			s.Flush(ctx)
		case <-s.urgent():
			// A burst of critical events (a node down) makes one request every few seconds at most
			if wait := minUrgentGap - time.Since(lastUrgent); wait > 0 {
				select {
				case <-ctx.Done():
					continue
				case <-time.After(wait):
				}
			}
			lastUrgent = time.Now()
			s.Flush(ctx)
		}
	}
}

// urgent is signalled by a critical event: Upbot computes the probable cause of an alert as soon as
// the outage starts, the event should be there by then.
func (s *EventSink) urgent() chan struct{} {
	s.kickOnce.Do(func() { s.kick = make(chan struct{}, 1) })
	return s.kick
}

// NeedLeaderElection keeps a single replica sending, the one running the controllers.
func (s *EventSink) NeedLeaderElection() bool {
	return true
}

// Flush sends what is buffered. What the API could not take now (rate limit, network) stays for the
// next flush. A batch with invalid items (a monitor deleted in Upbot) goes again without them.
func (s *EventSink) Flush(ctx context.Context) {
	s.mu.Lock()
	events := s.events
	deployments := s.deployments
	s.events = nil
	s.deployments = nil
	for key, at := range s.sent {
		if time.Since(at) > sentMemory {
			delete(s.sent, key)
		}
	}
	paused := time.Now().Before(s.pausedUntil)
	s.mu.Unlock()

	// The API key can't send for now: what was found meanwhile is dropped
	if paused {
		return
	}

	keepEvents, done := sendBatches(ctx, s, "/api/events", "events", events, maxEventsPerRequest)
	var keepDeployments []incidentDeployment
	if done {
		keepDeployments, _ = sendBatches(ctx, s, "/api/deployments", "deployments", deployments, maxDeploymentsPerRequest)
	} else {
		keepDeployments = deployments
	}

	if len(keepEvents) == 0 && len(keepDeployments) == 0 {
		return
	}
	s.mu.Lock()
	s.events = append(keepEvents, s.events...)
	s.deployments = append(keepDeployments, s.deployments...)
	s.mu.Unlock()
}

// sendBatches posts the items in batches, returning the ones to try again later and whether the API
// took the others (false when it is unreachable or rate limiting).
func sendBatches[T any](ctx context.Context, s *EventSink, path, field string, items []T, size int) ([]T, bool) {
	for start := 0; start < len(items); start += size {
		batch := items[start:min(start+size, len(items))]
		switch outcome, refused := s.send(ctx, path, field, batch); outcome {
		case retryLater:
			return items[start:], false
		case invalidItems:
			// Once without the items Upbot refused, the rest is fine
			var valid []T
			for i, item := range batch {
				if !refused[i] {
					valid = append(valid, item)
				}
			}
			if len(valid) > 0 {
				if again, _ := s.send(ctx, path, field, valid); again == retryLater {
					return append(valid, items[start+len(batch):]...), false
				}
			}
		}
	}
	return nil, true
}

type sendOutcome int

const (
	sentOrDropped sendOutcome = iota
	retryLater
	invalidItems
)

// send posts one batch. On a validation error it returns the indexes of the items Upbot refused, read
// from the error keys ("events.3.monitor_id").
func (s *EventSink) send(ctx context.Context, path, field string, batch any) (sendOutcome, map[int]bool) {
	logger := logf.FromContext(ctx).WithName("incident-context")
	resp, body, err := upbotRequest(ctx, s.ApiClient, http.MethodPost, path, map[string]any{field: batch})
	if err == nil {
		logger.V(1).Info("Sent to Upbot", "path", path)
		return sentOrDropped, nil
	}
	if resp == nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		logger.Info("Could not send to Upbot, trying again later", "path", path, "error", err.Error())
		return retryLater, nil
	}

	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
		// A revoked key or a plan without the API: trying every 10 seconds changes nothing
		s.mu.Lock()
		s.pausedUntil = time.Now().Add(pauseAfterRefusal)
		s.mu.Unlock()
		logger.Error(err, "Upbot refused the API key, the incident context pauses", "path", path, "for", pauseAfterRefusal)
		return sentOrDropped, nil
	case http.StatusUnprocessableEntity:
		var validation struct {
			Errors map[string][]string `json:"errors"`
		}
		refused := map[int]bool{}
		if json.Unmarshal(body, &validation) == nil {
			for key := range validation.Errors {
				parts := strings.SplitN(key, ".", 3)
				if len(parts) >= 2 && parts[0] == field {
					if index, err := strconv.Atoi(parts[1]); err == nil {
						refused[index] = true
					}
				}
			}
		}
		logger.Error(err, "Upbot refused part of the batch", "path", path, "refused", len(refused))
		if len(refused) > 0 {
			return invalidItems, refused
		}
	default:
		logger.Error(err, "Upbot refused the batch, dropping it", "path", path)
	}
	return sentOrDropped, nil
}
