package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildAndEnvironment(t *testing.T) {
	empty := func(string) string { return "" }
	for _, test := range []struct{ version, digest, want string }{
		{"1.2.3", production, "production"}, {"0.0.0", validation, "validation"},
		{"1.2.3", validation, ""}, {"0.0.0", production, ""}, {"1.2.3", "wrong", ""},
		{"dev", production, ""}, {"1.2.3-rc.1", production, ""}, {"1.2.3-extra", production, ""},
	} {
		if got := channel(test.version, test.digest, empty); got != test.want {
			t.Errorf("%s: got %q, want %q", test.version, got, test.want)
		}
	}
	for _, name := range []string{"CI", "TF_BUILD", "CODEBUILD_BUILD_ID", "TEAMCITY_VERSION", "JENKINS_URL", "STEWARD_CHECKPOINT_DISABLE", "DO_NOT_TRACK", "STEWARD_CHECKPOINT_SIGNATURE_DISABLE", "STEWARD_TELEMETRY_DISABLE", "STEWARD_DEV_VITE", "STEWARD_CHECKPOINT_URL"} {
		env := map[string]string{name: "1"}
		if channel("1.2.3", production, func(key string) string { return env[key] }) != "" {
			t.Errorf("ignored %s", name)
		}
	}
	dir := t.TempDir()
	if Start(t.Context(), dir, "1.2.3") != nil {
		t.Fatal("unconfigured binary enabled statistics")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatal("unconfigured binary wrote state")
	}
}

func fixture(t *testing.T, dir string) *Client {
	t.Helper()
	client, err := open(dir, "1.2.3", "test-project")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.db.Close() })
	client.now = func() time.Time { return time.Date(2026, 12, 28, 23, 50, 0, 0, time.UTC) }
	return client
}

func rows(t *testing.T, client *Client, want int) {
	t.Helper()
	var count int
	if err := client.db.QueryRow("SELECT count(*) FROM events WHERE due IS NOT NULL").Scan(&count); err != nil || count != want {
		t.Fatalf("pending = %d, want %d: %v", count, want, err)
	}
}

func TestDailyDedupAndRevocation(t *testing.T) {
	dir := t.TempDir()
	first, second := fixture(t, dir), fixture(t, dir)
	var workers sync.WaitGroup
	for _, client := range []*Client{first, second} {
		workers.Go(func() {
			for range 4 {
				client.record("", "")
			}
		})
	}
	workers.Wait()
	first.Observe("POST /api/scans", 202)
	rows(t, first, 1)
	if info, err := os.Stat(filepath.Join(dir, "usage.sqlite")); err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatal("statistics database is not private")
	}
	initial, ok := first.claim()
	if !ok || initial.Name != "steward_checkin" {
		t.Fatal("missing first check-in")
	}
	if _, ok := second.claim(); ok {
		t.Fatal("another process claimed the same check-in")
	}
	second.version = "1.2.4"
	second.record("", "")
	if err := first.Configure(true, true); err != nil {
		t.Fatal(err)
	}
	for _, status := range []int{200, 202, 401, 403, 404, 400, 409, 500} {
		first.Observe("POST /api/scans", status)
	}
	first.Observe("GET /api/private?q=secret", 200)
	rows(t, first, 5)
	now := first.now().Add(11 * time.Minute)
	first.now = func() time.Time { return now }
	first.record("", "")
	rows(t, first, 6)
	if err := first.Configure(true, false); err != nil {
		t.Fatal(err)
	}
	rows(t, first, 3)
	if err := first.Configure(false, false); err != nil {
		t.Fatal(err)
	}
	second.record("", "")
	reopened := fixture(t, dir)
	if settings, err := reopened.Settings(); err != nil || settings != (Settings{Available: true}) {
		t.Fatalf("lost opt-out: %+v %v", settings, err)
	}
	rows(t, reopened, 0)
	if err := reopened.Configure(true, false); err != nil {
		t.Fatal(err)
	}
	renewed, ok := reopened.claim()
	if !ok || renewed.Installation == initial.Installation {
		t.Fatal("reused an installation ID after opting out")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (transport roundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestRetryRequiresMatchingReceiptAndPreservesIdentity(t *testing.T) {
	dir := t.TempDir()
	client := fixture(t, dir)
	now := client.now().Add(-time.Hour)
	client.now = func() time.Time { return now }
	client.record("", "")
	var original string
	attempt := 0
	httpClient := &http.Client{Transport: roundTrip(func(request *http.Request) (*http.Response, error) {
		attempt++
		raw, err := io.ReadAll(request.Body)
		if err != nil || request.URL.String() != endpoint || request.Method != "POST" || request.Header.Get("Authorization") != "Bearer test-project" || request.Header.Get("PostHog-Attempt") != fmt.Sprint(attempt) {
			t.Fatal("incorrect request")
		}
		if original == "" {
			original = string(raw)
		}
		if original != string(raw) {
			t.Fatal("retry changed the original payload")
		}
		var sent struct {
			Batch []event `json:"batch"`
		}
		if json.Unmarshal(raw, &sent) != nil || len(sent.Batch) != 1 {
			t.Fatal("invalid batch")
		}
		item := sent.Batch[0]
		if item.Options.Profile || !item.Properties.GeoDisabled || item.ID != request.Header.Get("PostHog-Request-Id") || item.Properties.Version != "1.2.3" || !validID(item.Installation, 4) {
			t.Fatal("invalid event")
		}
		switch attempt {
		case 1:
			return nil, errors.New("offline")
		case 2:
			return reply(200, `{"results":{"wrong":{"result":"ok"}}}`), nil
		case 3:
			response := reply(429, "")
			response.Header.Set("Retry-After", "600")
			return response, nil
		}
		return reply(200, fmt.Sprintf(`{"results":{"%s":{"result":"ok"}}}`, item.ID)), nil
	})}
	client.deliver(t.Context(), httpClient)
	client = fixture(t, dir)
	client.now = func() time.Time { return now }
	for _, step := range []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute} {
		now = now.Add(step)
		client.deliver(t.Context(), httpClient)
		rows(t, client, 1)
	}
	if attempt != 3 {
		t.Fatalf("ignored Retry-After: %d attempts", attempt)
	}
	now = now.Add(5 * time.Minute)
	client.deliver(t.Context(), httpClient)
	rows(t, client, 0)
	client.record("", "")
	rows(t, client, 0)
	now = now.Add(day)
	client.record("", "")
	now = now.Add(day)
	if _, ok := client.claim(); ok {
		t.Fatal("replayed after 24 hours")
	}
	rows(t, client, 0)
}

func TestRouteAllowlistAndStoredPayloadValidation(t *testing.T) {
	client := fixture(t, t.TempDir())
	if err := client.Configure(true, true); err != nil {
		t.Fatal(err)
	}
	for route := range routes {
		client.Observe(route, 200)
	}
	rows(t, client, len(routes)+1)
	if _, err := client.db.Exec(`UPDATE events SET feature='raw-account-secret' WHERE feature='scan_start'`); err != nil {
		t.Fatal(err)
	}
	if _, err := client.db.Exec(`UPDATE events SET version='1.2.3-secret' WHERE feature='cleanup_execute'`); err != nil {
		t.Fatal(err)
	}
	valid := 0
	for range len(routes) + 1 {
		item, ok := client.claim()
		if !ok {
			continue
		}
		raw, _ := json.Marshal(item)
		if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "/api/") || strings.Contains(string(raw), "test-project") {
			t.Fatal("leaked an unapproved property")
		}
		valid++
	}
	if valid != len(routes)-1 {
		t.Fatalf("accepted %d payloads", valid)
	}
}

func TestExpandedFeaturesRequireConsentAndNeverSendPathValues(t *testing.T) {
	client := fixture(t, t.TempDir())
	actions := []struct {
		route, feature, result string
		status                 int
	}{
		{"POST /api/providers/{provider}/oauth/flows", "oauth_start", "ok", 201},
		{"POST /api/connections/{id}/regions/{region_id}/restore", "region_restore", "rejected", 409},
		{"POST /api/scans/{id}/cancel", "scan_cancel", "ok", 202},
		{"POST /api/cleanup/{id}/resume", "cleanup_resume", "error", 503},
		{"GET /api/execution-attempts/{id}/actions", "execution_actions", "ok", 200},
		{"POST /api/scan-schedules/{id}/disable", "schedule_disable", "ok", 204},
		{"DELETE /api/notification-channels/{id}", "notification_remove", "ok", 204},
	}
	for _, action := range actions {
		client.Observe(action.route, action.status)
	}
	rows(t, client, 0)
	if err := client.Configure(true, true); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{
		"POST /api/providers/private/oauth/flows", "GET /api/scans/account/logs",
		"GET /api/jobs/{id}/events", "PUT /api/statistics", "GET /api/session",
	} {
		client.Observe(route, 200)
	}
	rows(t, client, 1)
	for _, action := range actions {
		client.Observe(action.route, action.status)
		client.Observe(action.route, action.status)
		var count int
		err := client.db.QueryRow("SELECT count(*) FROM events WHERE feature=? AND result=?", action.feature, action.result).Scan(&count)
		if err != nil || count != 1 {
			t.Fatalf("%s: got %d events, want one: %v", action.feature, count, err)
		}
	}
	rows(t, client, 1+len(actions))
	if err := client.Configure(true, false); err != nil {
		t.Fatal(err)
	}
	rows(t, client, 1)
}

func TestDisableCancelsDelivery(t *testing.T) {
	client := fixture(t, t.TempDir())
	client.record("", "")
	started, finished := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	go func() {
		defer close(finished)
		client.deliver(ctx, &http.Client{Transport: roundTrip(func(request *http.Request) (*http.Response, error) {
			close(started)
			<-request.Context().Done()
			return nil, request.Context().Err()
		})})
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("request did not start")
	}
	if err := client.Configure(false, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("in-flight request not cancelled")
	}
	rows(t, client, 0)
}
