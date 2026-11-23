# ARDA Temporal Worker Failure and Recovery Testing Guide

## 1. Overview & Architecture

ARDA relies on Temporal for durable agent execution. To guarantee that long-running and asynchronous agent workflows survive infrastructure disruptions (worker restarts, node evictions, process crashes) without corrupting execution state or duplicating governed external actions, ARDA applies a two-layer defense-in-depth architecture:

1. **Temporal Workflow Durability & Replay Safety**:
   - The workflow function (`AgentExecutionWorkflow`) is strictly deterministic: all time-dependent and I/O operations are driven by Temporal SDK primitives (`workflow.Now`, `workflow.GetLogger`, `workflow.ExecuteActivity`, `workflow.GetSignalChannel`).
   - When a worker crashes, the workflow state remains preserved in Temporal's event history.
   - Upon worker restart, Temporal replays the recorded events. Activities that previously succeeded are resolved immediately from history without re-executing.

2. **Tool Gateway Governed Idempotency**:
   - If a worker crashes *during* activity execution or an activity retries due to a transient network timeout, the Tool Gateway enforces deterministic action deduplication.
   - Every governed write operation derives a deterministic invocation ID:
     $$\text{invID} = \text{inv\_} + \text{executionID} + \text{\_} + \text{toolName} + \text{\_} + \text{hash}(\text{args})[:16]$$
   - Once an action completes successfully on an external downstream system (such as an MCP server), its result is marked `COMPLETED` in the Tool Gateway store (`toolgateway.Store`).
   - Any retry or duplicate call with matching arguments returns the cached result immediately, guaranteeing zero duplicate external side effects.

```
       +-----------------------------------------------------------------+
       |                      Temporal Cluster                           |
       |  Workflow History: [Scheduled] -> [Activity Completed] -> [Wait] |
       +-------------------------------+---------------------------------+
                                       |
                   +-------------------+-------------------+
                   | Task Queue: queue-recovery-xyz        |
                   +-------------------+-------------------+
                                       |
                +----------------------+----------------------+
                |                                             |
         +------+-------+                             +-------+------+
         |   Worker 1   |                             |   Worker 2   |
         | (Terminated) |                             | (Restarted)  |
         +------+-------+                             +-------+------+
                |                                             |
                +----------------------+----------------------+
                                       |
                             +---------v---------+
                             |   Tool Gateway    |
                             |  (Idempotency &   |
                             |  Store Cache)     |
                             +---------+---------+
                                       |
                             +---------v---------+
                             |  MCP Transaction  |
                             |  Simulator Server |
                             +-------------------+
```

---

## 2. Starting the Test Environment

### 2.1 Starting Local Infrastructure
The test environment requires Temporal Server and PostgreSQL, configured in `deployments/local/docker-compose.yml`:

```bash
# Start required local infrastructure
docker compose -f deployments/local/docker-compose.yml up -d postgres temporal temporal-ui

# Verify Temporal cluster health
docker exec arda-temporal temporal operator cluster health --address temporal:7233
```

When healthy, Temporal is accessible on:
- Frontend gRPC: `127.0.0.1:7233`
- Web UI: `http://127.0.0.1:8233`

### 2.2 Running Workflow Lifecycle & Recovery Tests
Run the automated test suite directly using the Go toolchain:

```bash
# Run all Temporal workflow lifecycle and worker recovery tests
go test -v ./pkg/temporal/...

# Run worker failure and recovery integration test specifically
go test -v -run TestWorkerRecovery_GovernedExecution_WorkerTerminationAndRestart ./pkg/temporal/...

# Run all workflow lifecycle unit tests (fast, in-memory)
go test -v -run TestWorkflowLifecycle ./pkg/temporal/...
```

---

## 3. Triggering Worker Termination

To demonstrate actual worker failure rather than simply simulating an activity error, the test scenario performs physical worker stoppage:

1. **Worker 1 Initialization**:
   `Worker 1` starts on an isolated, dynamic task queue (e.g. `queue-recovery-4f4fb62f`) and polls for tasks:
   ```go
   worker1, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(env.Runtime))
   err = worker1.Start()
   ```

2. **Governed Action Execution**:
   The workflow starts and dispatches `AgentExecutionActivity`. The agent LLM loop invokes `reverse_transaction` with `$150.00` on the simulated MCP server. The tool completes successfully, and the agent pauses in `ESCALATED` awaiting human review.

3. **Physical Worker Termination**:
   While the workflow is in progress (paused in Temporal awaiting human decision signal), `Worker 1` is terminated:
   ```go
   // Gracefully terminates worker polling loops and interrupts in-flight dispatch
   worker1.Stop()
   ```
   At this point, **zero workers** are polling the task queue. Temporal cluster records that the worker has disconnected.

---

## 4. Restarting the Worker

Worker restart is demonstrated by launching `Worker 2` on the exact same task queue and namespace:

```go
// Worker 2 starts on the identical task queue
worker2, err := temporal.NewWorker(cfg, c.RawClient(), temporal.WithAgentRuntime(env.Runtime))
err = worker2.Start()
defer worker2.Stop()
```

When `Worker 2` connects:
1. Temporal routes the pending workflow task to `Worker 2`.
2. `Worker 2` loads the workflow history from the Temporal cluster.
3. `AgentExecutionWorkflow` replays:
   - Activity 1 (`AgentExecutionActivity`) is already marked completed in history; Temporal injects the cached result and does **not** re-invoke the activity.
   - The workflow reaches the signal receive channel.
4. When the human reviewer submits approval via `SignalWorkflow`, `Worker 2` receives the signal, processes the decision, and transitions the workflow to `RESOLVED`.

---

## 5. Observing Recovery in Workflow State

Workflow execution transitions can be observed through the Temporal Web UI or CLI:

```bash
# List workflows
docker exec arda-temporal temporal workflow list --address temporal:7233

# Inspect workflow event history for a specific execution
docker exec arda-temporal temporal workflow show -w <workflow-id> --address temporal:7233
```

### Typical Recovery History Sequence:
1. `WorkflowExecutionStarted`: Workflow registered.
2. `ActivityTaskScheduled` & `ActivityTaskCompleted`: Governed action `reverse_transaction` executed by Worker 1.
3. `WorkflowTaskCompleted`: Workflow pauses waiting for signal.
4. *(Worker 1 terminates; task queue is idle)*.
5. *(Worker 2 starts)*.
6. `WorkflowExecutionSignaled`: Human resolution signal delivered.
7. `WorkflowTaskScheduled` & `WorkflowTaskStarted`: Worker 2 picks up task, replays history, consumes signal.
8. `WorkflowExecutionCompleted`: Workflow completes with status `RESOLVED` and output containing reviewer details.

---

## 6. Detecting Duplicate Actions

In financial and governed AI systems, executing an external write action twice (e.g. duplicate refunds or balance reversals) is unacceptable.

ARDA uses two verification mechanisms:

1. **Simulated MCP Server Call Accounting**:
   The test environment uses `simulator.TransactionSimulator`, which maintains thread-safe execution counters:
   ```go
   // Must equal exactly 1 before and after worker crash and restart
   assert.Equal(t, 1, env.Simulator.CallCount("reverse_transaction"))
   ```

2. **Tool Gateway Idempotency Audit**:
   Every tool invocation checks `toolgateway.MemoryStore`:
   - If an invocation for `invID` is already in state `StatusCompleted`, the gateway returns the cached response without contacting the MCP server:
     ```go
     if existingInv.Status == StatusCompleted {
         return ToolExecutionResponse{
             Allowed: true,
             Result:  existingInv.Result,
             Output:  existingInv.Output,
         }, nil
     }
     ```
   - If an invocation key is re-used with tampered arguments, the gateway raises `IDEMPOTENCY_CONFLICT` (`ErrIdempotencyKeyMismatch`).

---

## 7. Known Limitations & Operational Considerations

1. **Activity Crash Before Status Persistence**:
   - If a worker process abruptly crashes (e.g. `SIGKILL`) *after* an external MCP server completes an action but *before* the Tool Gateway persists `StatusCompleted` to its store, an activity retry could dispatch a second request.
   - *Mitigation*: Downstream MCP servers and financial APIs should accept and enforce the ARDA-provided `_idempotency_key` or `transaction_id`.

2. **Store Scope in Clustered Deployments**:
   - In single-worker test environments, `toolgateway.NewMemoryStore()` is process-local.
   - *Production Requirement*: Clustered deployments with multiple worker nodes must back `toolgateway.Store` with a distributed store (e.g., PostgreSQL or Redis) to share idempotency records across all worker instances.

3. **Workflow Determinism Strictness**:
   - Workflow code must never generate UUIDs, access network sockets, read system environment variables, or read system clocks directly. All non-deterministic logic must reside inside Temporal Activities.
   - ARDA validates workflow history determinism using `worker.WorkflowReplayer`:
     ```go
     replayer := worker.NewWorkflowReplayer()
     replayer.RegisterWorkflow(temporal.AgentExecutionWorkflow)
     err := replayer.ReplayWorkflowExecution(ctx, client.WorkflowService(), nil, namespace, execution)
     ```
