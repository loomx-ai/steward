package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"time"

	"github.com/google/uuid"
)

const endpoint = "https://us.i.posthog.com/i/v1/analytics/events"

var transport = &http.Client{
	Timeout:       8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type event struct {
	ID           string    `json:"uuid"`
	Installation string    `json:"distinct_id"`
	Name         string    `json:"event"`
	Timestamp    time.Time `json:"timestamp"`
	Options      struct {
		Profile bool `json:"process_person_profile"`
	} `json:"options"`
	Properties struct {
		Version     string `json:"app_version"`
		Platform    string `json:"platform"`
		Arch        string `json:"arch"`
		Schema      int    `json:"schema_version"`
		GeoDisabled bool   `json:"$geoip_disable"`
		Feature     string `json:"feature,omitempty"`
		Result      string `json:"result,omitempty"`
	} `json:"properties"`
	attempt int
}

func validID(value string, version uuid.Version) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.Version() == version && id.Variant() == uuid.RFC4122 && id.String() == value
}

func (item event) valid() bool {
	props := item.Properties
	if !validID(item.ID, 7) || !validID(item.Installation, 4) || !release.MatchString(props.Version) || item.attempt < 1 {
		return false
	}
	if props.Feature == "" {
		return props.Result == ""
	}
	for _, name := range routes {
		if props.Feature == name {
			return props.Result == "ok" || props.Result == "rejected" || props.Result == "error"
		}
	}
	return false
}

func (client *Client) claim() (event, bool) {
	tx, err := client.db.Begin()
	if err != nil {
		return event{}, false
	}
	defer tx.Rollback()
	now := client.now().UTC()
	if _, err = tx.Exec(`DELETE FROM events WHERE created<=? OR created>?`, now.Add(-day).UnixMilli(), now.UnixMilli()); err != nil {
		return event{}, false
	}
	var item event
	var created int64
	props := &item.Properties
	err = tx.QueryRow(`SELECT id,installation,created,version,feature,result,attempt+1 FROM events,preference
WHERE enabled AND (features OR feature='') AND due<=? ORDER BY created LIMIT 1`, now.UnixMilli()).Scan(
		&item.ID, &item.Installation, &created, &props.Version, &props.Feature, &props.Result, &item.attempt)
	if err != nil {
		_ = tx.Commit()
		return event{}, false
	}
	if !item.valid() {
		_, _ = tx.Exec("DELETE FROM events WHERE id=?", item.ID)
		_ = tx.Commit()
		return event{}, false
	}
	item.Timestamp = time.UnixMilli(created).UTC()
	item.Name = "steward_checkin"
	if props.Feature != "" {
		item.Name = "steward_feature_day"
	}
	props.Platform, props.Arch, props.Schema, props.GeoDisabled = runtime.GOOS, runtime.GOARCH, 1, true
	delay := time.Minute << min(item.attempt-1, 8)
	if _, err = tx.Exec(`UPDATE events SET attempt=?, due=? WHERE id=?`, item.attempt, now.Add(delay).UnixMilli(), item.ID); err != nil {
		return event{}, false
	}
	return item, tx.Commit() == nil
}

func (client *Client) run(ctx context.Context) {
	defer close(client.done)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	next := client.now().Add(day)
	initial := client.initial
	for {
		if !client.now().Before(next) {
			client.record("", "")
			next = client.now().Add(day)
		}
		for range 16 {
			more := ctx.Err() == nil && client.deliver(ctx, transport)
			if initial != nil {
				close(initial)
				initial = nil
			}
			if !more {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (client *Client) deliver(ctx context.Context, httpClient *http.Client) bool {
	client.mu.Lock()
	item, ok := client.claim()
	if !ok {
		client.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, item.Timestamp.Add(day).Sub(client.now()))
	client.stopRequest = cancel
	client.mu.Unlock()
	defer cancel()
	payload, _ := json.Marshal(struct {
		Created time.Time `json:"created_at"`
		Batch   []event   `json:"batch"`
	}{item.Timestamp, []event{item}})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+client.token)
	request.Header.Set("User-Agent", "Steward/"+client.version)
	request.Header.Set("PostHog-Sdk-Info", "steward-go/"+client.version)
	request.Header.Set("PostHog-Request-Id", item.ID)
	request.Header.Set("PostHog-Attempt", strconv.Itoa(item.attempt))
	request.Header.Set("PostHog-Request-Timestamp", client.now().UTC().Format(time.RFC3339Nano))
	response, err := httpClient.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status == 200 {
		var answer struct {
			Results map[string]struct {
				Result string `json:"result"`
			} `json:"results"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 65536)).Decode(&answer) != nil {
			return false
		}
		switch answer.Results[item.ID].Result {
		case "ok", "warning", "drop":
		default:
			return false
		}
	} else if status == 408 || status == 429 || status >= 500 {
		retry := response.Header.Get("Retry-After")
		after, _ := http.ParseTime(retry)
		if seconds, err := strconv.ParseUint(retry, 10, 32); err == nil {
			after = client.now().Add(time.Duration(seconds) * time.Second)
		}
		if !after.IsZero() {
			_, _ = client.db.Exec("UPDATE events SET due=max(due,?) WHERE due IS NOT NULL", after.UnixMilli())
		}
		return false
	}
	_, err = client.db.Exec("UPDATE events SET due=NULL WHERE id=?", item.ID)
	return err == nil && status == 200
}
