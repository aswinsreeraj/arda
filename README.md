# ARDA (Auditable, Reliable, Durable Agents)

ARDA is an enterprise governance platform for autonomous AI agent execution. It provides centralized API ingress, cryptographic secret storage in HashiCorp Vault (BYOK), immutable agent version lifecycles, Model Context Protocol (MCP) tool integration, deterministic guardrails, gRPC-based reliability calibration gating, resilient workflow orchestration via Temporal, and full OpenTelemetry/Prometheus observability.

---

## Current Project Status

- **Microservice Architecture**: Split into standalone Go binaries (`gateway`, `registry`, `execution`, `review`, `worker`, `mcp-server`, `admin`, `workflow`) with `/healthz`, `/readyz`, and `/metrics` endpoints and graceful shutdown.
- **Dynamic MCP & Tool Governance**: External MCP servers are resolved dynamically from PostgreSQL and HashiCorp Vault (`MCP_ALLOW_LOCALHOST` toggle for local vs. cluster security), enforced behind the fail-closed Tool Gateway (`pkg/toolgateway`) with JSON Schema validation, hard policy guardrails, write idempotency, and secret redaction.
- **Cloud & Kubernetes Readiness**: Multi-target non-root `Dockerfile` (`golang:1.27.4-alpine` builder, `alpine:3.21` runtime, `migrate/migrate:v4.20.1` migrations), Neon/PgBouncer connection pooling configuration (`DATABASE_URL` + `DATABASE_DIRECT_URL`), exponential-backoff DB startup retries, and schema migrations `000001`–`000010`.
- **Observability Stack**: OpenTelemetry distributed tracing (`OTEL_EXPORTER_OTLP_ENDPOINT`), Prometheus metrics across all services and DB pools, structured JSON logging collected via Grafana Alloy (`v1.22.0`) -> Loki, Tempo trace correlation, and 3 provisioned Grafana dashboards (`platform-health`, `agent-execution-reliability`, `tenant-usage`).
- **Verification**: Automated unit and integration suites covering multi-tenant isolation, RBAC/JWT auth, rate limiting, Tool Gateway guardrails, and Temporal worker crash recovery.

---

## 1. System Architecture

```
                                      +---------------------------------------------+
                                      |            ARDA Frontend Console            |
                                      |   (React 19, TypeScript, TanStack Query)   |
                                      +---------------------------------------------+
                                                             | (HTTP / REST + WebSocket)
                                                             v
                                      +---------------------------------------------+
                                      |                 API Gateway                 |
                                      |    - Token Bucket Rate Limiter              |
                                      |    - JWT Authentication (HMAC-SHA256)       |
                                      |    - Centralized RBAC Enforcement           |
                                      |    - Tenant Header Injection (X-Tenant-ID)  |
                                      +---------------------------------------------+
                                                             |
            +------------------------------------------------+------------------------------------------------+
            |                                                |                                                |
            v (Internal gRPC)                                v (Vault KV v2 API)                              v (Execution & Review)
+------------------------------------+          +------------------------------------+          +------------------------------------+
|       Agent Registry Service       |          |      Vault Credential Service      |          |   Execution & Review Services      |
|    - Version Lifecycle & Drafts    |          |    - Tenant Secret Isolation       |          |    - Realtime & Durable Dispatch   |
|    - Immutable Published Snapshots |          |    - Zero Plaintext in Database    |          |    - HITL Escalation & Outbox      |
+------------------------------------+          +------------------------------------+          +------------------------------------+
            |                                                |                                                |
            v (GORM / pgx Pool)                              v (Path: secret/tenants/{id}/...)                v (Temporal SDK + Redpanda)
+------------------------------------+          +------------------------------------+          +------------------------------------+
|        PostgreSQL Database         |          |       HashiCorp Vault KV v2        |          |          Temporal Server           |
|  - Tenants, Users, Memberships     |          +------------------------------------+          |  - Resilient Orchestration Engine  |
|  - Agents, Versions, Audit Logs    |                                                          +------------------------------------+
|  - Review Cases, Outbox & Configs  |                                                                        |
+------------------------------------+                                                                        v
                                                                                                +------------------------------------+
                                                                                                |          Temporal Worker           |
                                                                                                |    (Task Queue: arda-v1-task-queue)|
                                                                                                +------------------------------------+
                                                                                                              |
                                                                                                              v
                                                                                                +------------------------------------+
                                                                                                |           Agent Runtime            |
                                                                                                |  - Prompt Template Rendering       |
                                                                                                |  - Budget Tracker (Tokens, Iter)   |
                                                                                                |  - Output Schema Validation        |
                                                                                                +------------------------------------+
                                                                                                       |                      |
                                                          +--------------------------------------------+                      |
                                                          | (Provider Dispatch)                                               | (Authorized Tool Calls)
                                                          v                                                                   v
                                       +------------------------------------+                           +------------------------------------+
                                       |       Multi-Provider LLM Client    |                           |            Tool Gateway            |
                                       | - Anthropic / Google Gemini        |                           |  - Mandatory Governance Chokepoint |
                                       | - OpenAI / Groq / Grok / OpenRouter|                           |  - Hard Guardrail Policy Gate      |
                                       +------------------------------------+                           |  - JSON Schema Draft-07 Validation |
                                                                                                        |  - Write Idempotency & Concurrency |
                                                                                                        |  - Audit Log & Secret Redaction    |
                                                                                                        +------------------------------------+
                                                                                                                          |
                                                                                                                          v
                                                                                                        +------------------------------------+
                                                                                                        |       MCP Connection Manager       |
                                                                                                        |   - Dynamic DB/Vault Server Lookup |
                                                                                                        |   - SSE / Streamable HTTP / stdio  |
                                                                                                        +------------------------------------+
                                                                                                                          |
                                                                                                                          v
                                                                                                        +------------------------------------+
                                                                                                        |   External & Simulated MCP Servers |
                                                                                                        |  - get_transaction (Read)          |
                                                                                                        |  - reverse_transaction (Write)     |
                                                                                                        +------------------------------------+
                                                                                                                          ^
                                                                                                                          |
                                      +---------------------------------------------+                                     |
                                      |          ARDA Reliability Service           |                                     |
                                      |   - Python gRPC Service (Port 50053)        |-------------------------------------+
                                      |   - Precedent Similarity (pgvector HNSW)    |  (Calibration & Human Escalation)
                                      |   - Redpanda / Kafka Feedback Stream        |
                                      +---------------------------------------------+
```

---

## 2. Core Execution Modes

ARDA supports two execution modes designed for high reliability:

1. **`durable`**: Resilient workflow execution orchestrated by Temporal. Every turn, tool invocation, and decision is recorded as an immutable event. Workflows survive process restarts, node failures, and transient downstream outages.
2. **`realtime`**: Ultra-low-latency direct synchronous agent execution without Temporal overhead, ideal for interactive customer-facing assistants and fast classification.

Both modes integrate with the **ARDA Reliability Service**. Every decision passes through the similarity calibration gate; low-confidence outcomes and periodic calibration samples ($1$ out of every $N$ autonomous executions) escalate to the Human-in-the-Loop review queue.

---

## 3. Core Services & Network Ports

| Service / Binary | Description | Default Ports |
|---|---|---|
| [`cmd/gateway`](./cmd/gateway) | API Gateway ingress, JWT/RBAC auth, WebSocket hub (`/ws/reviews`), `/healthz`, `/readyz`, `/metrics` | HTTP `8000` |
| [`cmd/registry`](./cmd/registry) | Agent Registry gRPC service + HTTP ops probes (`/healthz`, `/readyz`, `/metrics`) | gRPC `50051`, HTTP `8080` (local override `8089`) |
| [`cmd/execution`](./cmd/execution) | Standalone execution dispatch service + `/healthz`, `/readyz`, `/metrics` | HTTP `8081` |
| [`cmd/review`](./cmd/review) | Human-in-the-Loop Review gRPC service + Temporal workflow signaler + HTTP ops (`/healthz`, `/readyz`, `/metrics`) | gRPC `50052`, HTTP `8082` |
| [`cmd/worker`](./cmd/worker) | Temporal Background Worker (`arda-v1-task-queue`) + ops probes/metrics | HTTP `9091` |
| [`cmd/mcp-server`](./cmd/mcp-server) | External financial transaction system simulator via MCP (SSE) | HTTP `8085` |
| [`cmd/admin`](./cmd/admin) | Platform Super Admin CLI (`arda-admin`) | CLI |
| [`cmd/workflow`](./cmd/workflow) | Temporal verification workflow trigger CLI | CLI |
| **ARDA Reliability Service** | Precedent similarity evaluation & calibration engine (Python gRPC) | gRPC `50053` (ops HTTP `8081`) |
| **ARDA Frontend Console** | Multi-tenant web console for operators, admins, developers, and reviewers | `5174` |
| **PostgreSQL (`arda`)** | Primary relational database for tenants, users, agents, review cases, and audits | `5432` |
| **PostgreSQL (`arda_reliability`)** | Vector database with `pgvector` HNSW index for calibration embeddings | `5433` |
| **HashiCorp Vault** | BYOK secret storage with tenant KV v2 paths | `8200` |
| **Temporal Server & Web UI** | Durable workflow orchestration engine & debug interface | gRPC `7233` / UI `8233` |
| **Redpanda** | Distributed message broker for HMAC-signed human feedback streaming | `9092` / `19092` |
| **Observability Stack** | Prometheus (`9090`), Grafana (`3001`), Tempo (`3200`/`4317`/`4318`), Loki (`3100`), Alloy (`12345`) | Local Compose |

---

## 4. Role-Based Access Control (RBAC) Matrix

ARDA enforces strict tenant boundary isolation and least-privilege role boundaries across 4 operational roles:

| Resource Scope | `super_admin` | `company_admin` | `agent_developer` | `reviewer` |
|---|---|---|---|---|
| **Platform Clusters** (`/api/v1/platform/*`) | Full access | - | - | - |
| **Tenants** (`/api/v1/tenants`) | Full access | - | - | - |
| **Users & Members** (`/api/v1/users`, `/members`) | Full access | Full (own tenant) | Self profile (`/me`) | Self profile (`/me`) |
| **Agents & Versions** (`/api/v1/agents`) | Full access | Full (own tenant) | Full (own tenant) | Read-only |
| **Vault Credentials** (`/api/v1/credentials`) | Full access | Full (Create / Delete) | Read metadata only | - |
| **Tool Registry** (`/api/v1/tools`) | Full access | Full (Create / Update / Delete) | Read & Register | Read-only |
| **Review Queue** (`/api/v1/reviews`) | Full access | Read & Resolve | Read-only | Read & Resolve |
| **Execution Dispatch** (`/api/v1/agents/:id/execute`) | Full access | Full | Read & Execute | Read-only |

---

## 5. Getting Started

### 1. Prerequisites
- **Go**: `1.27.1` or newer (`go.mod`)
- **Python**: `3.15+` (for Reliability Service)
- **Node.js**: `20+` (for Frontend Console)
- **Docker & Docker Compose**: `v2+`

### 2. Launch Local Infrastructure
```bash
docker compose -f deployments/local/docker-compose.yml up -d
```

### 3. Run Database Migrations
```bash
./scripts/migrate.sh up
```
*(In cloud/Neon deployments, migrations run via `DATABASE_DIRECT_URL` while runtime services use pooled `DATABASE_URL`.)*

### 4. Build Binaries or Container Images
```bash
# Local binaries
go build -o bin/gateway ./cmd/gateway
go build -o bin/registry ./cmd/registry
go build -o bin/execution ./cmd/execution
go build -o bin/review ./cmd/review
go build -o bin/worker ./cmd/worker
go build -o bin/mcp-server ./cmd/mcp-server
go build -o bin/arda-admin ./cmd/admin

# Multi-target container build (targets: gateway, registry, execution, review, worker, admin, migrate)
docker build --target gateway -t arda-gateway:dev .
```

### 5. Platform Super Admin CLI (`arda-admin`)

Manage super administrators directly from the CLI:

```bash
# List all platform users and super_admin status
./bin/arda-admin list

# Create a new super administrator
./bin/arda-admin create superadmin@arda.security password123

# Set or reset a user's password
./bin/arda-admin passwd superadmin@arda.security password123

# Promote an existing user to super_admin
./bin/arda-admin promote ops-lead@arda.security
```

---

## 6. Testing & Quality Assurance

```bash
# Run static checks
go vet ./...

# Run unit tests (no external DB required)
go test ./cmd/... ./pkg/database/... ./pkg/metrics/... ./pkg/agentruntime/... \
  ./services/execution/... ./services/gateway/... \
  ./services/registry/domain/... ./services/registry/grpc/... ./services/registry/http/... ./services/registry/service/... \
  ./services/review/events/... ./services/review/grpc/... ./services/review/service/...

# Run full suite (requires local PostgreSQL / Temporal / Docker infra for store & recovery tests)
go test ./...

# Enable verbose HTTP middleware logs during test runs
ARDA_TEST_LOGS=1 go test -v ./services/gateway/...

# Run tests with race detector enabled
go test -race ./pkg/... ./services/...
```

See also: [`docs/`](./docs/) and [`TEMPORAL_WORKER_FAILURE_RECOVERY.md`](./TEMPORAL_WORKER_FAILURE_RECOVERY.md).
