package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"watchdog.onebusaway.org/internal/backup"
	"watchdog.onebusaway.org/internal/config"
)

// The sidecar backup check is optional: New must leave BackupService nil when
// it is not configured (main.go then never starts it) and build it otherwise.
func TestNewWiresBackupServiceOnlyWhenConfigured(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.NewConfig(4000, "testing", nil)

	if app := New(context.Background(), cfg, logger, &http.Client{}, "test", config.NewDroppedServersStore(), nil, nil, nil); app.BackupService != nil {
		t.Error("BackupService should be nil without a backup config")
	}

	backupCfg := &backup.Config{
		Bucket:          "b",
		Prefix:          "sidecar",
		Endpoint:        "https://example.r2.cloudflarestorage.com",
		Region:          "auto",
		AccessKeyID:     "id",
		SecretAccessKey: "secret",
	}
	if app := New(context.Background(), cfg, logger, &http.Client{}, "test", config.NewDroppedServersStore(), nil, nil, backupCfg); app.BackupService == nil {
		t.Error("BackupService should be set when a backup config is given")
	}
}
