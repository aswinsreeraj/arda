package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aswinsreeraj/arda/pkg/database"
	"github.com/aswinsreeraj/arda/pkg/metrics"
	"github.com/aswinsreeraj/arda/pkg/telemetry"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	reviewevents "github.com/aswinsreeraj/arda/services/review/events"
	reviewgrpc "github.com/aswinsreeraj/arda/services/review/grpc"
	reviewservice "github.com/aswinsreeraj/arda/services/review/service"
	reviewstore "github.com/aswinsreeraj/arda/services/review/store"
	"github.com/prometheus/client_golang/prometheus/promhttp"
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

	// 1. Database Connection
	db, err := database.Connect(database.LoadConfigFromEnv())
	if err != nil {
		log.Fatalf("FATAL: Failed to initialize database: %v", err)
	}
	defer db.Close()
	db.RegisterMetrics("review")

	// Initialize OpenTelemetry distributed tracing and service availability
	envName := strings.TrimSpace(os.Getenv("ARDA_ENV"))
	if envName == "" {
		envName = "development"
	}
	_, shutdownTracer, _ := telemetry.InitTracer(telemetry.Config{
		ServiceName: "review",
		Environment: envName,
		Version:     "0.1.0",
		Endpoint:    os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
	})
	if shutdownTracer != nil {
		defer func() { _ = shutdownTracer(context.Background()) }()
	}
	metrics.SetServiceUp("review", true)

	// 2. Temporal Client (optional for signaling durable workflows)
	var signaler reviewservice.TemporalSignaler
	temporalAddr := os.Getenv("TEMPORAL_ADDRESS")
	if temporalAddr == "" {
		temporalAddr = "127.0.0.1:7233"
	}
	tempClient, err := temporal.NewClient(temporal.Config{
		Address:   temporalAddr,
		Namespace: os.Getenv("TEMPORAL_NAMESPACE"),
		TaskQueue: os.Getenv("TEMPORAL_TASK_QUEUE"),
	})
	if err == nil {
		signaler = tempClient.RawClient()
		defer tempClient.Close()
	} else {
		log.Printf("WARN: Temporal client not available: %v", err)
	}

	// 3. Redpanda / Kafka Producer
	brokerAddr := os.Getenv("REDPANDA_BROKERS")
	if brokerAddr == "" {
		brokerAddr = "127.0.0.1:19092"
	}
	producer, err := reviewevents.NewKafkaProducer(brokerAddr)
	if err != nil {
		log.Fatalf("FATAL: Failed to initialize Kafka/Redpanda producer: %v", err)
	}
	defer producer.Close()

	// 4. Store and Outbox Relay
	revStore := reviewstore.NewPostgresStore(db.DB)
	outboxRelay := reviewevents.NewOutboxRelay(revStore, producer, reviewevents.PollOptionsFromEnv()...)

	relayCtx, relayCancel := context.WithCancel(context.Background())
	defer relayCancel()
	go outboxRelay.Start(relayCtx)

	// 5. Review Service
	producerSecret := os.Getenv("REDPANDA_PRODUCER_SECRET")
	if producerSecret == "" {
		producerSecret = "arda-producer-secret-default"
	}

	revSvc := reviewservice.NewService(
		revStore,
		reviewservice.WithTemporalSignaler(signaler),
		reviewservice.WithProducerSecret(producerSecret),
		reviewservice.WithOutboxRelay(outboxRelay),
	)

	// 6. gRPC Server
	grpcHost := os.Getenv("GRPC_HOST")
	if grpcHost == "" {
		grpcHost = os.Getenv("HOST")
	}
	if grpcHost == "" {
		grpcHost = "0.0.0.0"
	}
	grpcPort := os.Getenv("REVIEW_GRPC_PORT")
	if grpcPort == "" {
		grpcPort = "50052"
	}
	grpcAddr := fmt.Sprintf("%s:%s", grpcHost, grpcPort)
	lis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		log.Fatalf("FATAL: Failed to listen on gRPC %s: %v", grpcAddr, err)
	}

	grpcServer := reviewgrpc.NewServer(revSvc)

	go func() {
		log.Printf("ARDA Human Review Service listening on gRPC %s", grpcAddr)
		if err := grpcServer.Serve(lis); err != nil {
			log.Printf("Human Review gRPC server ended: %v", err)
		}
	}()

	// 7. Internal HTTP Server for health probes and Prometheus metrics
	httpHost := os.Getenv("HOST")
	if httpHost == "" {
		httpHost = "0.0.0.0"
	}
	httpPort := os.Getenv("REVIEW_HTTP_PORT")
	if httpPort == "" {
		httpPort = "8082"
	}
	httpMux := http.NewServeMux()
	httpMux.Handle("/metrics", promhttp.Handler())
	httpMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		metrics.SetServiceUp("review", true)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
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
	httpAddr := fmt.Sprintf("%s:%s", httpHost, httpPort)
	httpServer := &http.Server{
		Addr:         httpAddr,
		Handler:      httpMux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	go func() {
		log.Printf("ARDA Human Review HTTP metrics/health listening on http://%s", httpAddr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("Review HTTP server ended: %v", err)
		}
	}()

	// 8. Graceful Shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	<-stop
	log.Println("Shutting down Human Review Service...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("Review HTTP server shutdown error: %v", err)
	}
	grpcServer.GracefulStop()
	relayCancel()
	log.Println("Human Review Service stopped cleanly.")
}
