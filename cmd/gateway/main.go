package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aswinsreeraj/arda/pkg/database"
	"github.com/aswinsreeraj/arda/pkg/metrics"
	"github.com/aswinsreeraj/arda/pkg/telemetry"
	"github.com/aswinsreeraj/arda/services/gateway"
)

func loadEnv(filepath string) {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			if os.Getenv(k) == "" {
				_ = os.Setenv(k, v)
			}
		}
	}
}

func main() {
	loadEnv(".env")

	port := os.Getenv("PORT")
	if port == "" {
		port = "8000"
	}

	jwtSecretStr := os.Getenv("JWT_SECRET")
	if jwtSecretStr == "" {
		log.Fatal("FATAL: JWT_SECRET environment variable is missing or empty. API Gateway fails closed.")
	}

	jwtIssuer := os.Getenv("JWT_ISSUER")
	if jwtIssuer == "" {
		jwtIssuer = "arda-auth"
	}

	jwtAudience := os.Getenv("JWT_AUDIENCE")
	if jwtAudience == "" {
		jwtAudience = "arda-api"
	}

	rps := 20.0
	if rpsStr := os.Getenv("RATE_LIMIT_RPS"); rpsStr != "" {
		if parsed, err := strconv.ParseFloat(rpsStr, 64); err == nil && parsed > 0 {
			rps = parsed
		}
	}

	burst := 40
	if burstStr := os.Getenv("RATE_LIMIT_BURST"); burstStr != "" {
		if parsed, err := strconv.Atoi(burstStr); err == nil && parsed > 0 {
			burst = parsed
		}
	}

	db, err := database.Connect(database.LoadConfigFromEnv())
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	defer db.Close()
	db.RegisterMetrics("gateway")

	// Initialize OpenTelemetry distributed tracing and service availability
	_, shutdownTracer, _ := telemetry.InitTracer(telemetry.Config{
		ServiceName: "gateway",
		Environment: "development",
		Version:     "0.1.0",
		Endpoint:    os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
	})
	if shutdownTracer != nil {
		defer func() { _ = shutdownTracer(context.Background()) }()
	}
	metrics.SetServiceUp("gateway", true)

	cfg := gateway.Config{
		Port:                   port,
		JWTSecret:              []byte(jwtSecretStr),
		JWTIssuer:              jwtIssuer,
		JWTAudience:            jwtAudience,
		RateLimitRPS:           rps,
		RateLimitBurst:         burst,
		RateLimitEnabled:       true,
		ReliabilityServiceAddr: os.Getenv("RELIABILITY_SERVICE_ADDR"),
		ExecutionServiceAddr:   os.Getenv("EXECUTION_SERVICE_ADDR"),
		TemporalAddr:           os.Getenv("TEMPORAL_ADDRESS"),
		TemporalNamespace:      os.Getenv("TEMPORAL_NAMESPACE"),
		TemporalTaskQueue:      os.Getenv("TEMPORAL_TASK_QUEUE"),
		RegistryGRPCAddr:       os.Getenv("REGISTRY_GRPC_ADDR"),
		ReviewGRPCAddr:         os.Getenv("REVIEW_GRPC_ADDR"),
		RedpandaBrokers:        os.Getenv("REDPANDA_BROKERS"),
		RedpandaProducerSecret: os.Getenv("REDPANDA_PRODUCER_SECRET"),
		VaultAddress:           os.Getenv("VAULT_ADDR"),
		VaultToken:             os.Getenv("VAULT_TOKEN"),
		VaultMount:             os.Getenv("VAULT_MOUNT"),
	}

	server, err := gateway.NewServer(cfg, db.DB)
	if err != nil {
		log.Fatalf("Failed to initialize API Gateway: %v", err)
	}

	host := os.Getenv("HOST")
	if host == "" {
		host = "0.0.0.0"
	}
	addr := fmt.Sprintf("%s:%s", host, port)
	httpMux := http.NewServeMux()
	httpMux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := db.Ping(ctx); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"not_ready","error":"database unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	httpMux.Handle("/", server.Handler)

	httpServer := &http.Server{
		Addr:         addr,
		Handler:      httpMux,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("ARDA API Gateway v1 service listening on http://%s", addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	<-stop
	log.Println("Shutting down API Gateway...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}
	if err := server.Close(); err != nil {
		log.Printf("Error closing gateway server resources: %v", err)
	}
	log.Println("API Gateway stopped cleanly.")
}
