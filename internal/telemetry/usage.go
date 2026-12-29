package telemetry

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/loomx-ai/steward/internal/checkpoint"
	_ "github.com/mattn/go-sqlite3"
)

var ProjectToken string

const (
	production = "b95337cef2dab414e7804111a8498c03145a8ca696ca609064a52de7037a1eff"
	validation = "d1929245a672ba0e2212ed14463d84bd816683a1a70f23c83a4041430b6a73cf"
	day        = 24 * time.Hour
)

var release = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$`)

type Settings struct {
	Available bool `json:"available"`
	Enabled   bool `json:"enabled"`
	Features  bool `json:"features"`
}

type Client struct {
	initial        chan struct{}
	features       atomic.Bool
	db             *sql.DB
	version, token string
	now            func() time.Time
	cancel         context.CancelFunc
	done           chan struct{}
	mu             sync.Mutex
	stopRequest    context.CancelFunc
}

func channel(version, digest string, getenv func(string) string) string {
	if !release.MatchString(version) || checkpoint.Disabled(getenv) {
		return ""
	}
	for _, name := range []string{"STEWARD_CHECKPOINT_SIGNATURE_DISABLE", "STEWARD_TELEMETRY_DISABLE", "STEWARD_DEV_VITE"} {
		if value := strings.TrimSpace(getenv(name)); value != "" && value != "0" {
			return ""
		}
	}
	if endpoint := strings.TrimRight(strings.TrimSpace(getenv("STEWARD_CHECKPOINT_URL")), "/"); endpoint != "" && endpoint != checkpoint.DefaultEndpoint {
		return ""
	}
	if version == "0.0.0" && digest == validation {
		return "validation"
	}
	if version != "0.0.0" && digest == production {
		return "production"
	}
	return ""
}

func Start(ctx context.Context, directory, version string) *Client {
	version = strings.TrimPrefix(version, "v")
	target := channel(version, fmt.Sprintf("%x", sha256.Sum256([]byte(ProjectToken))), os.Getenv)
	if target == "" || directory == "" {
		return nil
	}
	client, err := open(filepath.Join(directory, "statistics", target), version, ProjectToken)
	if err != nil {
		return nil
	}
	ctx, client.cancel = context.WithCancel(ctx)
	client.initial = make(chan struct{})
	client.done = make(chan struct{})
	client.record("", "")
	go client.run(ctx)
	return client
}

func open(directory, version, token string) (*Client, error) {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(directory, "usage.sqlite")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	source := url.URL{Scheme: "file", Path: "/" + strings.TrimLeft(filepath.ToSlash(path), "/")}
	db, err := sql.Open("sqlite3", source.String()+"?_busy_timeout=100&_txlock=immediate&_secure_delete=on")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS preference (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), enabled INTEGER NOT NULL, features INTEGER NOT NULL, installation TEXT NOT NULL
);
INSERT OR IGNORE INTO preference VALUES (1,1,0,'');
CREATE TABLE IF NOT EXISTS events (
 id TEXT PRIMARY KEY, created INTEGER NOT NULL, version TEXT NOT NULL, feature TEXT NOT NULL, result TEXT NOT NULL,
 due INTEGER, attempt INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS daily ON events(version,feature,result,created / 86400000);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	client := &Client{db: db, version: version, token: token, now: time.Now}
	settings, err := client.Settings()
	if err != nil {
		db.Close()
		return nil, err
	}
	client.features.Store(settings.Enabled && settings.Features)
	return client, nil
}

func (client *Client) Close() {
	if client == nil {
		return
	}
	select {
	case <-client.initial:
	case <-time.After(500 * time.Millisecond):
	}
	client.cancel()
	<-client.done
	client.db.Close()
}

func (client *Client) Settings() (Settings, error) {
	if client == nil {
		return Settings{}, nil
	}
	settings := Settings{Available: true}
	err := client.db.QueryRow("SELECT enabled,features FROM preference WHERE singleton=1").Scan(&settings.Enabled, &settings.Features)
	return settings, err
}

func (client *Client) Configure(enabled, features bool) error {
	if client == nil || features && !enabled {
		return errors.New("invalid statistics preference")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.stopRequest != nil {
		client.stopRequest()
	}
	tx, err := client.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE preference SET enabled=?, features=?, installation=CASE WHEN ? THEN installation ELSE '' END WHERE singleton=1`, enabled, features, enabled); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM events WHERE NOT ? OR (feature<>'' AND NOT ?)`, enabled, features); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	client.features.Store(features)
	if enabled {
		client.record("", "")
	}
	return nil
}

var routes = map[string]string{
	"POST /api/providers/{provider}/oauth/flows":             "oauth_start",
	"POST /api/connections":                                  "connection_create",
	"GET /api/connections/{id}/oidc":                         "connection_oidc",
	"PATCH /api/connections/{id}":                            "connection_rename",
	"DELETE /api/connections/{id}":                           "connection_remove",
	"POST /api/connections/{id}/validate":                    "connection_validate",
	"PUT /api/connections/{id}/credential":                   "connection_renew",
	"POST /api/connections/{id}/regions":                     "region_add",
	"POST /api/connections/{id}/regions/refresh":             "region_refresh",
	"PATCH /api/connections/{id}/regions/{region_id}":        "region_edit",
	"DELETE /api/connections/{id}/regions/{region_id}":       "region_exclude",
	"POST /api/connections/{id}/regions/{region_id}/restore": "region_restore",
	"POST /api/scans":                                        "scan_start",
	"POST /api/scans/{id}/pause":                             "scan_pause",
	"POST /api/scans/{id}/resume":                            "scan_resume",
	"POST /api/scans/{id}/cancel":                            "scan_cancel",
	"POST /api/scans/{id}/retry":                             "scan_retry",
	"GET /api/scans/{id}/logs":                               "scan_logs",
	"GET /api/scans/{id}/changes":                            "scan_changes",
	"GET /api/assets":                                        "inventory",
	"PATCH /api/assets/{id}":                                 "asset_mark",
	"GET /api/topology":                                      "topology",
	"GET /api/assets/{id}/graph":                             "graph",
	"GET /api/assets/{id}/lifecycle":                         "lifecycle",
	"GET /api/findings":                                      "findings",
	"POST /api/cleanup":                                      "cleanup_plan",
	"POST /api/cleanup/{id}/assets":                          "cleanup_add",
	"GET /api/cleanup/{id}/logs":                             "cleanup_logs",
	"GET /api/cleanup/{id}/continue-preview":                 "cleanup_preview",
	"POST /api/cleanup/{id}/executions":                      "cleanup_execute",
	"POST /api/cleanup/{id}/pause":                           "cleanup_pause",
	"POST /api/cleanup/{id}/resume":                          "cleanup_resume",
	"POST /api/cleanup/{id}/continue":                        "cleanup_continue",
	"GET /api/execution-attempts/{id}/actions":               "execution_actions",
	"PUT /api/scan-schedule-settings":                        "schedule_settings",
	"POST /api/scan-schedules":                               "schedule_create",
	"POST /api/scan-schedules/preview":                       "schedule_preview",
	"PUT /api/scan-schedules/{id}":                           "schedule_edit",
	"DELETE /api/scan-schedules/{id}":                        "schedule_remove",
	"POST /api/scan-schedules/{id}/enable":                   "schedule_enable",
	"POST /api/scan-schedules/{id}/disable":                  "schedule_disable",
	"GET /api/scan-schedules/{id}/runs":                      "schedule_history",
	"POST /api/scan-schedules/{id}/run":                      "schedule_run",
	"POST /api/notification-channels":                        "notification_create",
	"PUT /api/notification-channels/{id}":                    "notification_edit",
	"DELETE /api/notification-channels/{id}":                 "notification_remove",
	"POST /api/notification-channels/{id}/test":              "notification_test",
	"GET /api/audit-events":                                  "audit_view",
}

func (client *Client) Observe(route string, status int) {
	feature, ok := routes[route]
	if !ok || client == nil || !client.features.Load() {
		return
	}
	switch {
	case status >= 200 && status < 300:
		client.record(feature, "ok")
	case status >= 500 && status < 600:
		client.record(feature, "error")
	case status >= 400 && status < 500 && status != 401 && status != 403 && status != 404:
		client.record(feature, "rejected")
	}
}

func (client *Client) record(feature, result string) {
	tx, err := client.db.Begin()
	if err != nil {
		return
	}
	defer tx.Rollback()
	now := client.now().UTC()
	var installation string
	if tx.QueryRow(`SELECT installation FROM preference WHERE singleton=1 AND enabled AND (features OR ?='')`, feature).Scan(&installation) != nil {
		return
	}
	if installation == "" {
		identity, err := uuid.NewRandom()
		if err != nil {
			return
		}
		if _, err = tx.Exec(`UPDATE preference SET installation=? WHERE singleton=1`, identity.String()); err != nil {
			return
		}
	}
	id, err := uuid.NewV7()
	if err != nil {
		return
	}
	if _, err = tx.Exec(`INSERT OR IGNORE INTO events(id,created,version,feature,result,due)
SELECT ?,?,?,?,?,? WHERE (SELECT count(*) FROM events)<512`, id.String(), now.UnixMilli(), client.version, feature, result, now.UnixMilli()); err == nil {
		_ = tx.Commit()
	}
}
