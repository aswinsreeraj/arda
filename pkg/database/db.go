package database

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aswinsreeraj/arda/pkg/metrics"
	"github.com/aswinsreeraj/arda/pkg/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Config defines settings for the PostgreSQL database connection and pool.
type Config struct {
	URL               string
	DirectURL         string
	MaxOpenConns      int
	MaxIdleConns      int
	ConnMaxLifetime   time.Duration
	ConnMaxIdleTime   time.Duration
	MaxConnectRetries int
	RetryBaseDelay    time.Duration
}

func envFirst(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// SanitizeDSN redacts password credentials from a PostgreSQL DSN before logging.
func SanitizeDSN(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "[redacted-dsn]"
	}
	return u.Redacted()
}

// LoadConfigFromEnv loads database configuration from environment variables with bounded pool defaults.
func LoadConfigFromEnv() Config {
	dbURL := envFirst("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://arda_user:arda_password@127.0.0.1:5432/arda?sslmode=disable"
	}
	directURL := envFirst("DATABASE_DIRECT_URL")

	maxOpen := 5
	if v := envFirst("DATABASE_MAX_OPEN_CONNS", "DB_MAX_OPEN_CONNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxOpen = n
		}
	}

	maxIdle := 2
	if v := envFirst("DATABASE_MAX_IDLE_CONNS", "DB_MAX_IDLE_CONNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxIdle = n
		}
	}

	maxLifetime := 5 * time.Minute
	if v := envFirst("DATABASE_CONN_MAX_LIFETIME", "DB_CONN_MAX_LIFETIME"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			maxLifetime = d
		}
	}

	maxIdleTime := 2 * time.Minute
	if v := envFirst("DATABASE_CONN_MAX_IDLE_TIME", "DB_CONN_MAX_IDLE_TIME"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			maxIdleTime = d
		}
	}

	maxRetries := 4
	if v := envFirst("DATABASE_CONNECT_RETRIES", "DB_CONNECT_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			maxRetries = n
		}
	}

	return Config{
		URL:               dbURL,
		DirectURL:         directURL,
		MaxOpenConns:      maxOpen,
		MaxIdleConns:      maxIdle,
		ConnMaxLifetime:   maxLifetime,
		ConnMaxIdleTime:   maxIdleTime,
		MaxConnectRetries: maxRetries,
		RetryBaseDelay:    500 * time.Millisecond,
	}
}

// DB wraps a GORM DB instance and provides connection-pool management, connectivity checks, and cleanup.
type DB struct {
	*gorm.DB
	service string
}

// Connect initializes a GORM connection using the given config and configures the underlying *sql.DB pool.
// It retries transient failures with bounded exponential backoff (supporting Neon compute wakeups).
func Connect(cfg Config) (*DB, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("database URL is required")
	}

	attempts := cfg.MaxConnectRetries + 1
	if attempts < 1 {
		attempts = 1
	}
	baseDelay := cfg.RetryBaseDelay
	if baseDelay <= 0 {
		baseDelay = 500 * time.Millisecond
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		gormDB, err := gorm.Open(postgres.Open(cfg.URL), &gorm.Config{
			Logger:      logger.Default.LogMode(logger.Warn),
			PrepareStmt: false,
		})
		if err != nil {
			lastErr = fmt.Errorf("failed to open gorm postgres connection (%s): %w", SanitizeDSN(cfg.URL), err)
		} else {
			sqlDB, err := gormDB.DB()
			if err != nil {
				lastErr = fmt.Errorf("failed to get underlying sql.DB: %w", err)
			} else {
				if cfg.MaxOpenConns > 0 {
					sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
				}
				if cfg.MaxIdleConns > 0 {
					sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
				}
				if cfg.ConnMaxLifetime > 0 {
					sqlDB.SetConnMaxLifetime(cfg.ConnMaxLifetime)
				}
				if cfg.ConnMaxIdleTime > 0 {
					sqlDB.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
				}

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				pingErr := sqlDB.PingContext(ctx)
				cancel()
				if pingErr == nil {
					return &DB{DB: gormDB}, nil
				}
				_ = sqlDB.Close()
				lastErr = fmt.Errorf("failed to ping database (%s): %w", SanitizeDSN(cfg.URL), pingErr)
			}
		}

		if attempt+1 < attempts {
			delay := baseDelay << attempt
			if delay > 5*time.Second {
				delay = 5 * time.Second
			}
			time.Sleep(delay)
		}
	}

	return nil, lastErr
}

// RegisterMetrics attaches a Prometheus connection-pool collector and enables DB ping metrics for the service.
func (d *DB) RegisterMetrics(service string) {
	if d == nil || d.DB == nil {
		return
	}
	d.service = service
	if sqlDB, err := d.DB.DB(); err == nil {
		metrics.RegisterDBPoolCollector(service, sqlDB)
	}
}

// Ping checks database connectivity and records latency/failure metrics if a service name is registered.
func (d *DB) Ping(ctx context.Context) error {
	if d == nil || d.DB == nil {
		return fmt.Errorf("database not initialized")
	}
	start := time.Now()
	sqlDB, err := d.DB.DB()
	if err != nil {
		if d.service != "" {
			metrics.ObserveDBPing(d.service, time.Since(start), err)
		}
		return err
	}
	err = sqlDB.PingContext(ctx)
	if d.service != "" {
		metrics.ObserveDBPing(d.service, time.Since(start), err)
	}
	return err
}

// Close closes the underlying *sql.DB connection pool.
func (d *DB) Close() error {
	if d == nil || d.DB == nil {
		return nil
	}
	sqlDB, err := d.DB.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// WithTrace wraps a database query/transaction within an OpenTelemetry span.
func WithTrace[T any](ctx context.Context, opName string, fn func(ctx context.Context) (T, error)) (T, error) {
	tr := telemetry.Tracer("arda-database")
	ctx, span := tr.Start(ctx, "db."+opName,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("db.system", "postgresql"),
			attribute.String("db.operation", opName),
		),
	)
	defer span.End()

	res, err := fn(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return res, err
}
