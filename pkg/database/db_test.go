package database_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/pkg/database"
)

func TestLoadConfigFromEnv_Defaults(t *testing.T) {
	for _, k := range []string{
		"DATABASE_URL", "DATABASE_DIRECT_URL",
		"DATABASE_MAX_OPEN_CONNS", "DB_MAX_OPEN_CONNS",
		"DATABASE_MAX_IDLE_CONNS", "DB_MAX_IDLE_CONNS",
		"DATABASE_CONN_MAX_LIFETIME", "DB_CONN_MAX_LIFETIME",
		"DATABASE_CONN_MAX_IDLE_TIME", "DB_CONN_MAX_IDLE_TIME",
	} {
		_ = os.Unsetenv(k)
	}

	cfg := database.LoadConfigFromEnv()
	if cfg.URL != "postgres://arda_user:arda_password@127.0.0.1:5432/arda?sslmode=disable" {
		t.Errorf("unexpected default URL: %s", cfg.URL)
	}
	if cfg.MaxOpenConns != 5 {
		t.Errorf("expected MaxOpenConns 5, got %d", cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns != 2 {
		t.Errorf("expected MaxIdleConns 2, got %d", cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime != 5*time.Minute {
		t.Errorf("expected ConnMaxLifetime 5m, got %v", cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime != 2*time.Minute {
		t.Errorf("expected ConnMaxIdleTime 2m, got %v", cfg.ConnMaxIdleTime)
	}
}

func TestLoadConfigFromEnv_Custom(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://test:secret@127.0.0.1:5432/testdb?sslmode=require")
	t.Setenv("DATABASE_DIRECT_URL", "postgres://test:secret@direct.example:5432/testdb?sslmode=require")
	t.Setenv("DATABASE_MAX_OPEN_CONNS", "12")
	t.Setenv("DATABASE_MAX_IDLE_CONNS", "4")
	t.Setenv("DATABASE_CONN_MAX_LIFETIME", "10m")
	t.Setenv("DATABASE_CONN_MAX_IDLE_TIME", "3m")

	cfg := database.LoadConfigFromEnv()
	if cfg.URL != "postgres://test:secret@127.0.0.1:5432/testdb?sslmode=require" {
		t.Errorf("unexpected URL: %s", cfg.URL)
	}
	if cfg.DirectURL != "postgres://test:secret@direct.example:5432/testdb?sslmode=require" {
		t.Errorf("unexpected DirectURL: %s", cfg.DirectURL)
	}
	if cfg.MaxOpenConns != 12 {
		t.Errorf("expected 12, got %d", cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns != 4 {
		t.Errorf("expected 4, got %d", cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime != 10*time.Minute {
		t.Errorf("expected 10m, got %v", cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime != 3*time.Minute {
		t.Errorf("expected 3m, got %v", cfg.ConnMaxIdleTime)
	}
}

func TestConnect_FailureRedactsCredentials(t *testing.T) {
	// Connect with invalid port to verify fail-closed error handling and password redaction
	cfg := database.Config{
		URL: "postgres://invalid_user:super_secret_pw@127.0.0.1:54329/nonexistent?sslmode=disable&connect_timeout=1",
	}

	_, err := database.Connect(cfg)
	if err == nil {
		t.Fatalf("expected connection error for invalid host, got nil")
	}
	if strings.Contains(err.Error(), "super_secret_pw") {
		t.Fatalf("error leaked database password: %v", err)
	}
}

func TestDB_NilMethods(t *testing.T) {
	var db *database.DB
	if err := db.Ping(context.Background()); err == nil {
		t.Errorf("expected error pinging nil DB, got nil")
	}
	if err := db.Close(); err != nil {
		t.Errorf("expected nil closing nil DB, got %v", err)
	}
}
