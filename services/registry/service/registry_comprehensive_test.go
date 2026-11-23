package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aswinsreeraj/arda/services/registry/domain"
	"github.com/aswinsreeraj/arda/services/registry/service"
	"github.com/aswinsreeraj/arda/services/registry/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Helper to construct a standard registry test environment backed by MemoryStore
func newRegistryTestEnv() (*service.RegistryService, store.Store, uuid.UUID) {
	memStore := store.NewMemoryStore()
	svc := service.NewRegistryService(memStore)
	tenantID := uuid.New()
	return svc, memStore, tenantID
}

func testValidConfig(prompt string) domain.Configuration {
	return domain.Configuration{
		PromptTemplate:       prompt,
		ExecutionMode:        domain.ExecutionModeAutonomous,
		ReliabilityThreshold: 0.85,
	}
}

// ============================================================================
// 1. Agent Creation and Retrieval Tests
// ============================================================================

func TestRegistryService_AgentCreation_And_Retrieval(t *testing.T) {
	ctx := context.Background()
	svc, _, tenantID := newRegistryTestEnv()

	t.Run("create agent with valid name succeeds", func(t *testing.T) {
		req := service.CreateAgentRequest{
			Name: "Customer-Support-Agent",
		}
		detail, err := svc.CreateAgent(ctx, tenantID, req)
		require.NoError(t, err)
		assert.Equal(t, "Customer-Support-Agent", detail.Agent.Name)
		assert.Equal(t, tenantID, detail.Agent.TenantID)
		assert.NotEqual(t, uuid.Nil, detail.Agent.ID)
		assert.Nil(t, detail.DraftVersion)
		assert.Nil(t, detail.LatestPublishedVersion)
	})

	t.Run("create agent with initial version configuration creates both atomically", func(t *testing.T) {
		req := service.CreateAgentRequest{
			Name: "Financial-Dispute-Agent",
			Configuration: &domain.Configuration{
				PromptTemplate:       "Evaluate dispute: {{input.claim}}",
				Tools:                []string{"query_transactions", "freeze_card"},
				ReliabilityThreshold: 0.90,
				ExecutionMode:        domain.ExecutionModeGated,
			},
		}

		detail, err := svc.CreateAgent(ctx, tenantID, req)
		require.NoError(t, err)
		assert.Equal(t, "Financial-Dispute-Agent", detail.Agent.Name)
		require.NotNil(t, detail.DraftVersion)
		assert.Equal(t, 1, detail.DraftVersion.VersionNumber)
		assert.False(t, detail.DraftVersion.Published)
		assert.Equal(t, 0.90, detail.DraftVersion.Configuration.ReliabilityThreshold)
		assert.Equal(t, domain.ExecutionModeGated, detail.DraftVersion.Configuration.ExecutionMode)
		assert.Len(t, detail.DraftVersion.Configuration.Tools, 2)
	})

	t.Run("create agent with flat configuration fields creates v1 draft", func(t *testing.T) {
		threshold := 0.88
		req := service.CreateAgentRequest{
			Name:                 "Flat-Config-Agent",
			PromptTemplate:       "Summarize: {{input.text}}",
			Tools:                []string{"summarizer"},
			ReliabilityThreshold: &threshold,
			ExecutionMode:        domain.ExecutionModeAutonomous,
			LLMProvider:          "openai",
			LLMModel:             "gpt-4o",
		}

		detail, err := svc.CreateAgent(ctx, tenantID, req)
		require.NoError(t, err)
		require.NotNil(t, detail.DraftVersion)
		assert.Equal(t, 1, detail.DraftVersion.VersionNumber)
		assert.Equal(t, "openai", detail.DraftVersion.Configuration.LLMConfig.Provider)
		assert.Equal(t, "gpt-4o", detail.DraftVersion.Configuration.LLMConfig.Model)
	})

	t.Run("create agent with invalid names is rejected", func(t *testing.T) {
		invalidNames := []struct {
			name string
			desc string
		}{
			{name: "", desc: "empty name"},
			{name: "   ", desc: "whitespace only"},
			{name: strings.Repeat("A", 256), desc: "name exceeds 255 characters"},
		}

		for _, tc := range invalidNames {
			t.Run(tc.desc, func(t *testing.T) {
				_, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{Name: tc.name})
				require.Error(t, err)
				var domErr *domain.DomainError
				require.True(t, errors.As(err, &domErr))
				assert.Equal(t, domain.CodeValidationFailed, domErr.Code)
			})
		}
	})

	t.Run("create agent with invalid configuration is rejected", func(t *testing.T) {
		invalidConfigs := []struct {
			desc string
			cfg  domain.Configuration
		}{
			{
				desc: "negative reliability threshold",
				cfg: domain.Configuration{
					PromptTemplate:       "test",
					ReliabilityThreshold: -0.5,
					ExecutionMode:        domain.ExecutionModeAutonomous,
				},
			},
			{
				desc: "reliability threshold > 1.0",
				cfg: domain.Configuration{
					PromptTemplate:       "test",
					ReliabilityThreshold: 1.5,
					ExecutionMode:        domain.ExecutionModeAutonomous,
				},
			},
			{
				desc: "unsupported execution mode",
				cfg: domain.Configuration{
					PromptTemplate: "test",
					ExecutionMode:  "unsupported_mode",
				},
			},
		}

		for _, tc := range invalidConfigs {
			t.Run(tc.desc, func(t *testing.T) {
				_, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{
					Name:          "Invalid-Agent",
					Configuration: &tc.cfg,
				})
				require.Error(t, err)
				var domErr *domain.DomainError
				require.True(t, errors.As(err, &domErr))
				assert.Equal(t, domain.CodeValidationFailed, domErr.Code)
			})
		}
	})

	t.Run("get agent returns agent details with published and draft version pointers", func(t *testing.T) {
		cfg1 := testValidConfig("v1 prompt")
		agentDetail, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{
			Name:          "Detailed-Agent",
			Configuration: &cfg1,
		})
		require.NoError(t, err)

		// Publish v1
		_, err = svc.PublishVersion(ctx, tenantID, agentDetail.Agent.ID, agentDetail.DraftVersion.ID)
		require.NoError(t, err)

		// Create draft v2
		draftV2, err := svc.CreateDraftVersion(ctx, tenantID, agentDetail.Agent.ID, testValidConfig("v2 prompt"))
		require.NoError(t, err)

		// Query agent
		fetched, err := svc.GetAgent(ctx, tenantID, agentDetail.Agent.ID)
		require.NoError(t, err)
		assert.Equal(t, agentDetail.Agent.ID, fetched.Agent.ID)
		require.NotNil(t, fetched.LatestPublishedVersion)
		assert.Equal(t, 1, fetched.LatestPublishedVersion.VersionNumber)
		assert.True(t, fetched.LatestPublishedVersion.Published)
		require.NotNil(t, fetched.DraftVersion)
		assert.Equal(t, draftV2.ID, fetched.DraftVersion.ID)
		assert.Equal(t, 2, fetched.DraftVersion.VersionNumber)
		assert.False(t, fetched.DraftVersion.Published)
	})

	t.Run("list agents with pagination strictly scoped to tenant", func(t *testing.T) {
		listTenantID := uuid.New()
		for i := 1; i <= 5; i++ {
			_, err := svc.CreateAgent(ctx, listTenantID, service.CreateAgentRequest{
				Name: "Paged-Agent-" + uuid.New().String()[:8],
			})
			require.NoError(t, err)
		}

		// Page 1: limit 2, offset 0
		page1, total, err := svc.ListAgents(ctx, listTenantID, 2, 0)
		require.NoError(t, err)
		assert.Equal(t, 5, total)
		assert.Len(t, page1, 2)

		// Page 2: limit 2, offset 2
		page2, total, err := svc.ListAgents(ctx, listTenantID, 2, 2)
		require.NoError(t, err)
		assert.Equal(t, 5, total)
		assert.Len(t, page2, 2)

		// Page 3: limit 2, offset 4
		page3, total, err := svc.ListAgents(ctx, listTenantID, 2, 4)
		require.NoError(t, err)
		assert.Equal(t, 5, total)
		assert.Len(t, page3, 1)
	})

	t.Run("delete agent removes agent and all of its versions", func(t *testing.T) {
		cfgDel := testValidConfig("will be deleted")
		created, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{
			Name:          "Agent-To-Delete",
			Configuration: &cfgDel,
		})
		require.NoError(t, err)

		// Delete agent
		err = svc.DeleteAgent(ctx, tenantID, created.Agent.ID)
		require.NoError(t, err)

		// Verification: agent should no longer exist
		_, err = svc.GetAgent(ctx, tenantID, created.Agent.ID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)

		// Verification: versions should no longer exist
		_, err = svc.GetVersion(ctx, tenantID, created.Agent.ID, created.DraftVersion.ID)
		require.Error(t, err)
	})
}

// ============================================================================
// 2. Version Creation and Sequential Increment Tests
// ============================================================================

func TestRegistryService_VersionCreation_SequentialIncrement(t *testing.T) {
	ctx := context.Background()
	svc, _, tenantID := newRegistryTestEnv()

	agent, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{Name: "Version-Test-Agent"})
	require.NoError(t, err)

	t.Run("creating sequential draft versions increments version numbers", func(t *testing.T) {
		// Version 1
		v1, err := svc.CreateDraftVersion(ctx, tenantID, agent.Agent.ID, testValidConfig("Version 1 prompt"))
		require.NoError(t, err)
		assert.Equal(t, 1, v1.VersionNumber)
		assert.False(t, v1.Published)

		// Publish v1
		_, err = svc.PublishVersion(ctx, tenantID, agent.Agent.ID, v1.ID)
		require.NoError(t, err)

		// Version 2
		v2, err := svc.CreateDraftVersion(ctx, tenantID, agent.Agent.ID, testValidConfig("Version 2 prompt"))
		require.NoError(t, err)
		assert.Equal(t, 2, v2.VersionNumber)
		assert.False(t, v2.Published)

		// Publish v2
		_, err = svc.PublishVersion(ctx, tenantID, agent.Agent.ID, v2.ID)
		require.NoError(t, err)

		// Version 3
		v3, err := svc.CreateDraftVersion(ctx, tenantID, agent.Agent.ID, testValidConfig("Version 3 prompt"))
		require.NoError(t, err)
		assert.Equal(t, 3, v3.VersionNumber)
		assert.False(t, v3.Published)

		// Verify ListVersions returns all 3 versions ordered descending
		vers, err := svc.ListVersions(ctx, tenantID, agent.Agent.ID)
		require.NoError(t, err)
		require.Len(t, vers, 3)
		assert.Equal(t, 3, vers[0].VersionNumber)
		assert.Equal(t, 2, vers[1].VersionNumber)
		assert.Equal(t, 1, vers[2].VersionNumber)
	})

	t.Run("create draft version for non-existent agent returns 404 NOT_FOUND", func(t *testing.T) {
		_, err := svc.CreateDraftVersion(ctx, tenantID, uuid.New(), testValidConfig("orphan version"))
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})
}

// ============================================================================
// 3. Publishing and Unpublished Versions Tests
// ============================================================================

func TestRegistryService_Publishing_And_Drafts(t *testing.T) {
	ctx := context.Background()
	svc, _, tenantID := newRegistryTestEnv()

	cfgPub := testValidConfig("v1 draft")
	agent, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{
		Name:          "Publish-Test-Agent",
		Configuration: &cfgPub,
	})
	require.NoError(t, err)

	t.Run("get latest published version when none published returns 404", func(t *testing.T) {
		_, err := svc.GetLatestPublishedVersion(ctx, tenantID, agent.Agent.ID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})

	t.Run("publish draft version sets published true and published_at", func(t *testing.T) {
		pubVer, err := svc.PublishVersion(ctx, tenantID, agent.Agent.ID, agent.DraftVersion.ID)
		require.NoError(t, err)
		assert.True(t, pubVer.Published)
		require.NotNil(t, pubVer.PublishedAt)

		// Now latest published version should resolve to this version
		latestPub, err := svc.GetLatestPublishedVersion(ctx, tenantID, agent.Agent.ID)
		require.NoError(t, err)
		assert.Equal(t, pubVer.ID, latestPub.ID)
		assert.Equal(t, 1, latestPub.VersionNumber)
	})

	t.Run("publishing already published version returns 409 CONFLICT", func(t *testing.T) {
		_, err := svc.PublishVersion(ctx, tenantID, agent.Agent.ID, agent.DraftVersion.ID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeAlreadyPublished, domErr.Code)
	})

	t.Run("publishing non-existent version ID returns 404 NOT_FOUND", func(t *testing.T) {
		_, err := svc.PublishVersion(ctx, tenantID, agent.Agent.ID, uuid.New())
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})
}

// ============================================================================
// 4. Version Immutability Tests
// ============================================================================

func TestRegistryService_VersionImmutability(t *testing.T) {
	ctx := context.Background()
	svc, _, tenantID := newRegistryTestEnv()

	cfgImm := testValidConfig("Original draft template")
	agent, err := svc.CreateAgent(ctx, tenantID, service.CreateAgentRequest{
		Name:          "Immutability-Agent",
		Configuration: &cfgImm,
	})
	require.NoError(t, err)
	draftID := agent.DraftVersion.ID

	t.Run("draft version can be updated while unpublished", func(t *testing.T) {
		updated, err := svc.UpdateDraftVersion(ctx, tenantID, agent.Agent.ID, draftID, testValidConfig("Updated draft template before publishing"))
		require.NoError(t, err)
		assert.Equal(t, "Updated draft template before publishing", updated.Configuration.PromptTemplate)
		assert.False(t, updated.Published)
	})

	t.Run("updating published version is strictly rejected with 409 Conflict", func(t *testing.T) {
		// Publish the draft version
		pubVer, err := svc.PublishVersion(ctx, tenantID, agent.Agent.ID, draftID)
		require.NoError(t, err)
		require.True(t, pubVer.Published)

		// Attempt to update the now published version
		_, err = svc.UpdateDraftVersion(ctx, tenantID, agent.Agent.ID, pubVer.ID, testValidConfig("Malicious modification of published snapshot"))
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodePublishedImmutable, domErr.Code)
		assert.Contains(t, domErr.Message, "published versions are immutable")

		// Verify version content in store remained unchanged
		fetched, err := svc.GetVersion(ctx, tenantID, agent.Agent.ID, pubVer.ID)
		require.NoError(t, err)
		assert.Equal(t, "Updated draft template before publishing", fetched.Configuration.PromptTemplate)
	})

	t.Run("deleting published version is strictly rejected with 409 Conflict", func(t *testing.T) {
		err := svc.DeleteDraftVersion(ctx, tenantID, agent.Agent.ID, draftID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodePublishedImmutable, domErr.Code)
		assert.Contains(t, domErr.Message, "published versions are immutable")
	})

	t.Run("deleting draft version succeeds while unpublished", func(t *testing.T) {
		v2Draft, err := svc.CreateDraftVersion(ctx, tenantID, agent.Agent.ID, testValidConfig("Draft v2 to delete"))
		require.NoError(t, err)

		err = svc.DeleteDraftVersion(ctx, tenantID, agent.Agent.ID, v2Draft.ID)
		require.NoError(t, err)

		// Verify v2 no longer exists
		_, err = svc.GetVersion(ctx, tenantID, agent.Agent.ID, v2Draft.ID)
		require.Error(t, err)
	})
}

// ============================================================================
// 5. Tenant-Scoped Isolation and Boundary Tests
// ============================================================================

func TestRegistryService_TenantIsolation_StrictBoundaries(t *testing.T) {
	ctx := context.Background()
	svc, _, tenantA := newRegistryTestEnv()
	tenantB := uuid.New()

	// Provision Agent under Tenant A
	cfgA := testValidConfig("Tenant A confidential data")
	agentA, err := svc.CreateAgent(ctx, tenantA, service.CreateAgentRequest{
		Name:          "TenantA-Agent",
		Configuration: &cfgA,
	})
	require.NoError(t, err)
	agentAID := agentA.Agent.ID
	versionAID := agentA.DraftVersion.ID

	// Publish Version A
	_, err = svc.PublishVersion(ctx, tenantA, agentAID, versionAID)
	require.NoError(t, err)

	// Provision Agent under Tenant B
	agentB, err := svc.CreateAgent(ctx, tenantB, service.CreateAgentRequest{
		Name: "TenantB-Agent",
	})
	require.NoError(t, err)

	t.Run("tenant B cannot retrieve tenant A's agent", func(t *testing.T) {
		_, err := svc.GetAgent(ctx, tenantB, agentAID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})

	t.Run("tenant B listing agents never returns tenant A's agents", func(t *testing.T) {
		agentsB, total, err := svc.ListAgents(ctx, tenantB, 10, 0)
		require.NoError(t, err)
		assert.Equal(t, 1, total)
		require.Len(t, agentsB, 1)
		assert.Equal(t, agentB.Agent.ID, agentsB[0].Agent.ID)
		assert.NotEqual(t, agentAID, agentsB[0].Agent.ID)
	})

	t.Run("tenant B cannot retrieve tenant A's agent version", func(t *testing.T) {
		_, err := svc.GetVersion(ctx, tenantB, agentAID, versionAID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})

	t.Run("tenant B cannot create draft version on tenant A's agent", func(t *testing.T) {
		_, err := svc.CreateDraftVersion(ctx, tenantB, agentAID, testValidConfig("Tenant B tampering attempt"))
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})

	t.Run("tenant B cannot publish tenant A's agent version", func(t *testing.T) {
		_, err := svc.PublishVersion(ctx, tenantB, agentAID, versionAID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)
	})

	t.Run("tenant B cannot delete tenant A's agent", func(t *testing.T) {
		err := svc.DeleteAgent(ctx, tenantB, agentAID)
		require.Error(t, err)
		var domErr *domain.DomainError
		require.True(t, errors.As(err, &domErr))
		assert.Equal(t, domain.CodeNotFound, domErr.Code)

		// Ensure tenant A's agent still exists intact
		fetched, err := svc.GetAgent(ctx, tenantA, agentAID)
		require.NoError(t, err)
		assert.Equal(t, agentAID, fetched.Agent.ID)
	})
}
