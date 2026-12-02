package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aswinsreeraj/arda/pkg/agentruntime"
	"github.com/aswinsreeraj/arda/pkg/database"
	"github.com/aswinsreeraj/arda/pkg/mcp"
	"github.com/aswinsreeraj/arda/pkg/mcp/simulator"
	"github.com/aswinsreeraj/arda/pkg/metrics"
	"github.com/aswinsreeraj/arda/pkg/platformconfig"
	"github.com/aswinsreeraj/arda/pkg/telemetry"
	"github.com/aswinsreeraj/arda/pkg/temporal"
	"github.com/aswinsreeraj/arda/pkg/toolgateway"
	"github.com/aswinsreeraj/arda/pkg/vault"
	"github.com/aswinsreeraj/arda/services/execution"
	"github.com/aswinsreeraj/arda/services/gateway/auth"
	gatewayhttp "github.com/aswinsreeraj/arda/services/gateway/http"
	"github.com/aswinsreeraj/arda/services/gateway/proxy"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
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

	port := os.Getenv("PORT")
	if port == "" {
		port = "8081"
	}

	jwtSecretStr := os.Getenv("JWT_SECRET")
	if jwtSecretStr == "" {
		log.Fatal("FATAL: JWT_SECRET environment variable is missing or empty. Execution Service fails closed.")
	}

	jwtIssuer := os.Getenv("JWT_ISSUER")
	if jwtIssuer == "" {
		jwtIssuer = "arda-auth"
	}

	jwtAudience := os.Getenv("JWT_AUDIENCE")
	if jwtAudience == "" {
		jwtAudience = "arda-api"
	}

	// Initialize OpenTelemetry distributed tracing and service availability
	_, shutdownTracer, _ := telemetry.InitTracer(telemetry.Config{
		ServiceName: "execution",
		Environment: getEnvOrDefault("ARDA_ENV", "development"),
		Version:     "0.1.0",
		Endpoint:    os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
	})
	if shutdownTracer != nil {
		defer func() { _ = shutdownTracer(context.Background()) }()
	}
	metrics.SetServiceUp("execution", true)

	// 1. Initialize Temporal Client
	temporalCfg := temporal.ConfigFromEnv()
	if addr := os.Getenv("TEMPORAL_ADDRESS"); addr != "" {
		temporalCfg.Address = addr
	}
	if ns := os.Getenv("TEMPORAL_NAMESPACE"); ns != "" {
		temporalCfg.Namespace = ns
	}
	if tq := os.Getenv("TEMPORAL_TASK_QUEUE"); tq != "" {
		temporalCfg.TaskQueue = tq
	}

	temporalClient, err := temporal.NewClient(temporalCfg)
	if err != nil {
		log.Fatalf("FATAL: Failed to connect to Temporal at %s: %v", temporalCfg.Address, err)
	}
	defer temporalClient.Close()

	// 2. Initialize Agent Registry gRPC Client
	registryAddr := os.Getenv("REGISTRY_GRPC_ADDR")
	if registryAddr == "" {
		registryAddr = "127.0.0.1:50051"
	}

	regProxyClient, err := proxy.NewRegistryClient(registryAddr)
	if err != nil {
		log.Fatalf("FATAL: Failed to connect to Agent Registry gRPC at %s: %v", registryAddr, err)
	}
	defer regProxyClient.Close()

	// 3. Initialize Authentication Validator
	jwtValidator, err := auth.NewTokenValidator(auth.JWTConfig{
		Secret:   []byte(jwtSecretStr),
		Issuer:   jwtIssuer,
		Audience: jwtAudience,
	})
	if err != nil {
		log.Fatalf("FATAL: Failed to initialize JWT validator: %v", err)
	}

	// 4. Initialize Database, Reliability, Review, and AgentRuntime for Realtime Synchronous Execution
	var execOpts []execution.Option

	db, dbErr := database.Connect(database.LoadConfigFromEnv())
	if dbErr != nil {
		log.Printf("WARN: Database connection failed in execution service: %v", dbErr)
	} else {
		defer db.Close()
		db.RegisterMetrics("execution")
	}

	if reviewAddr := strings.TrimSpace(os.Getenv("REVIEW_GRPC_ADDR")); reviewAddr != "" {
		revProxyClient, err := proxy.NewReviewClient(reviewAddr)
		if err != nil {
			log.Fatalf("FATAL: Failed to connect to Review gRPC at %s: %v", reviewAddr, err)
		}
		defer revProxyClient.Close()
		execOpts = append(execOpts, execution.WithReviewClient(revProxyClient.Client()))
		log.Printf("ARDA Execution Service connected to Review gRPC at %s", reviewAddr)
	}

	allowMockLLM := strings.EqualFold(os.Getenv("ARDA_DEV_MOCK_LLM"), "true")
	vaultCfg := vault.ConfigFromEnv()
	var vaultClient vault.SecretStore
	var credResolver agentruntime.CredentialResolver

	if vaultCfg.Address != "" && vaultCfg.Token != "" {
		vc, err := vault.NewClient(vaultCfg)
		if err != nil {
			log.Printf("WARN: Failed to initialize Vault client in execution service: %v", err)
		} else {
			vaultClient = vc
			if vr, err := agentruntime.NewVaultCredentialResolver(vc); err == nil {
				credResolver = vr
			}
		}
	}
	if credResolver == nil && allowMockLLM {
		credResolver = agentruntime.NewMockCredentialResolver()
	}

	if credResolver != nil {
		providerRegistry := agentruntime.NewProviderRegistry()
		_ = providerRegistry.RegisterWithAliases(agentruntime.NewOpenAIAdapter(), "gpt")
		_ = providerRegistry.RegisterWithAliases(agentruntime.NewAnthropicAdapter(), "claude")
		_ = providerRegistry.RegisterWithAliases(agentruntime.NewGeminiAdapter(), "gemini")
		_ = providerRegistry.RegisterWithAliases(agentruntime.NewGroqAdapter(), "groqcloud")
		_ = providerRegistry.RegisterWithAliases(agentruntime.NewGrokAdapter(), "xai")
		_ = providerRegistry.Register(agentruntime.NewOpenRouterAdapter())
		if allowMockLLM {
			_ = providerRegistry.Register(agentruntime.NewMockLLMClient())
		}

		defaultProvider := "openai"
		if allowMockLLM && vaultClient == nil {
			defaultProvider = "mock"
		}

		if resolvingClient, err := agentruntime.NewResolvingLLMClient(
			providerRegistry,
			credResolver,
			agentruntime.WithDefaultProvider(defaultProvider),
			agentruntime.WithResolvingDefaultModel("gpt-4o"),
		); err == nil {
			configProvider, _ := agentruntime.NewRegistryConfigProvider(regProxyClient.Client())

			var toolStore toolgateway.Store
			if db != nil {
				if gs, err := toolgateway.NewGormStore(db.DB); err == nil {
					toolStore = gs
				} else {
					toolStore = toolgateway.NewMemoryStore()
				}
			} else {
				toolStore = toolgateway.NewMemoryStore()
			}
			toolRegistry := toolgateway.NewRegistry(toolStore)

			var mcpCredResolver mcp.CredentialResolver
			if vaultClient != nil {
				mcpCredResolver, _ = mcp.NewVaultCredentialResolver(vaultClient)
			}
			mcpManager := mcp.NewConnectionManager(mcp.ManagerConfig{
				AllowLocalhost:     true,
				CredentialResolver: mcpCredResolver,
			})
			sim := simulator.NewTransactionSimulator(uuid.Nil)
			_ = mcpManager.RegisterInProcessServer("mcp-tx-conn", uuid.Nil, sim.Server())

			handlers := toolgateway.NewHandlerRegistry()
			handlers.Register("mcp:mcp-tx-conn:get_transaction", mcp.NewToolHandler(mcpManager, "mcp-tx-conn", "get_transaction"))
			handlers.Register("mcp:mcp-tx-conn:reverse_transaction", mcp.NewToolHandler(mcpManager, "mcp-tx-conn", "reverse_transaction"))
			handlers.SetDynamicFallback(func(id string) toolgateway.ToolHandler {
				if strings.HasPrefix(id, "mcp:") {
					connID, toolName, ok := mcp.ParseHandlerID(id)
					if ok {
						return mcp.NewToolHandler(mcpManager, connID, toolName)
					}
				}
				return nil
			})

			guardrail := toolgateway.NewCompositeGuardrail(
				toolgateway.NewDestructiveOperationGuardrail(),
				toolgateway.NewParameterBoundsGuardrail(5000.0),
			)

			toolGw := toolgateway.NewGateway(toolgateway.GatewayConfig{
				Registry:        toolRegistry,
				Store:           toolStore,
				Guardrail:       guardrail,
				HandlerRegistry: handlers,
				AuditLogger:     toolgateway.NewStoreAuditLogger(toolStore),
				ConfigProvider:  configProvider,
			})

			runtimeExecOpts := []agentruntime.LLMExecutorOption{
				agentruntime.WithDefaultModel("gpt-4o"),
				agentruntime.WithDefaultExecutorProvider(defaultProvider),
				agentruntime.WithToolGateway(toolGw),
				agentruntime.WithCalibrationInterval(10),
			}
			if db != nil {
				if platformCfgStore, err := platformconfig.NewPostgresStore(db.DB); err == nil {
					runtimeExecOpts = append(runtimeExecOpts,
						agentruntime.WithCalibrationIntervalProvider(func(ctx context.Context) int {
							return platformCfgStore.GetSnapshot(ctx).CalibrationSamplingInterval
						}),
						agentruntime.WithDefaultThresholdProvider(func(ctx context.Context) float64 {
							return platformCfgStore.GetSnapshot(ctx).DefaultReliabilityThreshold
						}),
						agentruntime.WithRetrievalTopKProvider(func(ctx context.Context) int {
							return platformCfgStore.GetSnapshot(ctx).RetrievalTopK
						}),
					)
				}
			}
			if relAddr := strings.TrimSpace(os.Getenv("RELIABILITY_SERVICE_ADDR")); relAddr != "" {
				if relClient, err := proxy.NewReliabilityClient(relAddr); err == nil {
					defer relClient.Close()
					runtimeExecOpts = append(runtimeExecOpts, agentruntime.WithReliabilityService(proxy.NewRuntimeAdapter(relClient)))
					log.Printf("ARDA Execution Service connected to Reliability Service at %s", relAddr)
				} else {
					log.Printf("WARN: Failed to connect to Reliability Service at %s: %v", relAddr, err)
				}
			}

			if executor, err := agentruntime.NewLLMExecutor(
				resolvingClient,
				configProvider,
				runtimeExecOpts...,
			); err == nil {
				if rt, err := agentruntime.New(executor); err == nil {
					execOpts = append(execOpts, execution.WithAgentRuntime(rt))
					log.Println("ARDA Execution Service: realtime synchronous AgentRuntime initialized")
				}
			}
		}
	}

	// 5. Initialize Execution Service and HTTP Handler
	regAdapter := execution.NewGRPCRegistryAdapter(regProxyClient.Client())
	execService, err := execution.NewService(temporalClient, regAdapter, execOpts...)
	if err != nil {
		log.Fatalf("FATAL: Failed to initialize execution service: %v", err)
	}

	execHandler := execution.NewHandler(execService, jwtValidator)
	router := gin.New()
	router.Use(gin.Recovery())
	router.Use(gatewayhttp.TracingMiddleware())
	router.GET("/metrics", gin.WrapH(promhttp.Handler()))
	router.GET("/readyz", func(c *gin.Context) {
		if db != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
			defer cancel()
			if err := db.Ping(ctx); err != nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"status": "not_ready", "error": "database unavailable"})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready"})
	})
	execHandler.RegisterRoutes(router)

	host := os.Getenv("HOST")
	if host == "" {
		host = "0.0.0.0"
	}
	addr := fmt.Sprintf("%s:%s", host, port)
	httpServer := &http.Server{
		Addr:         addr,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// 5. Start Server with Graceful Shutdown
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("ARDA Execution Service listening on http://%s", addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server error: %v", err)
		}
	}()

	<-stop
	log.Println("Shutting down Execution Service...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}
	log.Println("Execution Service stopped cleanly.")
}

func getEnvOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
