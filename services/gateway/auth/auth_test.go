package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aswinsreeraj/arda/services/gateway/auth"
	registryhttp "github.com/aswinsreeraj/arda/services/registry/http"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	gin.SetMode(gin.TestMode)
}

var (
	testSecret   = []byte("test-jwt-secret-key-at-least-32-bytes-long!")
	wrongSecret  = []byte("wrong-jwt-secret-key-at-least-32-bytes-long!")
	testIssuer   = "arda-auth"
	testAudience = "arda-api"
)

func newTestValidator(t *testing.T) *auth.TokenValidator {
	v, err := auth.NewTokenValidator(auth.JWTConfig{
		Secret:   testSecret,
		Issuer:   testIssuer,
		Audience: testAudience,
	})
	require.NoError(t, err)
	return v
}

// ---------------------------------------------------------------------------
// 1. JWT Configuration & Token Validator Tests
// ---------------------------------------------------------------------------

func TestJWTConfig_Validation(t *testing.T) {
	t.Run("empty secret fails closed", func(t *testing.T) {
		cfg := auth.JWTConfig{Secret: nil}
		assert.Error(t, cfg.Validate())
		_, err := auth.NewTokenValidator(cfg)
		assert.Error(t, err)
	})

	t.Run("secret less than 16 bytes rejected", func(t *testing.T) {
		cfg := auth.JWTConfig{Secret: []byte("too-short")}
		assert.Error(t, cfg.Validate())
		_, err := auth.NewTokenValidator(cfg)
		assert.Error(t, err)
	})

	t.Run("valid secret accepted", func(t *testing.T) {
		cfg := auth.JWTConfig{Secret: testSecret}
		assert.NoError(t, cfg.Validate())
		v, err := auth.NewTokenValidator(cfg)
		assert.NoError(t, err)
		assert.NotNil(t, v)
	})
}

func TestTokenValidator_ValidateToken(t *testing.T) {
	v := newTestValidator(t)
	tenantID := uuid.New()
	userID := "usr_" + uuid.New().String()

	t.Run("valid token produces correct identity", func(t *testing.T) {
		tok, err := v.IssueToken(auth.Identity{
			UserID:   userID,
			TenantID: tenantID,
			Role:     auth.RoleAgentDeveloper,
		}, 10*time.Minute)
		require.NoError(t, err)

		id, err := v.ValidateToken(tok)
		require.NoError(t, err)
		assert.Equal(t, userID, id.UserID)
		assert.Equal(t, tenantID, id.TenantID)
		assert.Equal(t, auth.RoleAgentDeveloper, id.Role)
	})

	t.Run("empty token string fails", func(t *testing.T) {
		_, err := v.ValidateToken("")
		assert.Error(t, err)
	})

	t.Run("token signed with wrong secret fails", func(t *testing.T) {
		wrongCfg := auth.JWTConfig{
			Secret:   wrongSecret,
			Issuer:   testIssuer,
			Audience: testAudience,
		}
		tok, err := auth.GenerateTestToken(auth.Identity{
			UserID:   userID,
			TenantID: tenantID,
			Role:     auth.RoleCompanyAdmin,
		}, wrongCfg, 10*time.Minute)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
	})

	t.Run("expired token fails", func(t *testing.T) {
		tok, err := auth.GenerateTestToken(auth.Identity{
			UserID:   userID,
			TenantID: tenantID,
			Role:     auth.RoleReviewer,
		}, v.Config(), -5*time.Minute)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token validation failed")
	})

	t.Run("token with algorithm 'none' rejected", func(t *testing.T) {
		token := jwt.NewWithClaims(jwt.SigningMethodNone, auth.Claims{
			TenantID: tenantID.String(),
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		})
		noneTok, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)

		_, err = v.ValidateToken(noneTok)
		assert.Error(t, err)
	})

	t.Run("missing sub claim fails", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: tenantID.String(),
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   "",
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing or empty 'sub'")
	})

	t.Run("missing tenant_id claim fails", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: "",
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing 'tenant_id'")
	})

	t.Run("malformed non-uuid tenant_id claim fails", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: "not-a-uuid",
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid 'tenant_id'")
	})

	t.Run("nil uuid tenant_id claim fails", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: uuid.Nil.String(),
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid 'tenant_id'")
	})

	t.Run("missing role claim fails", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: tenantID.String(),
			Role:     "",
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "missing 'role'")
	})

	t.Run("unknown role claim fails", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: tenantID.String(),
			Role:     "superuser_hacker",
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid 'role'")
	})

	t.Run("issuer mismatch rejected", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: tenantID.String(),
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    "impostor-issuer",
				Audience:  jwt.ClaimStrings{testAudience},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token issuer")
	})

	t.Run("audience mismatch rejected", func(t *testing.T) {
		claims := auth.Claims{
			TenantID: tenantID.String(),
			Role:     string(auth.RoleCompanyAdmin),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   userID,
				Issuer:    testIssuer,
				Audience:  jwt.ClaimStrings{"wrong-audience"},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(10 * time.Minute)),
			},
		}
		tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
		require.NoError(t, err)

		_, err = v.ValidateToken(tok)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "token audience")
	})
}

// ---------------------------------------------------------------------------
// 2. AuthenticateMiddleware & Anti-Spoofing Tests
// ---------------------------------------------------------------------------

func testWriteError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	})
}

func TestAuthenticateMiddleware(t *testing.T) {
	v := newTestValidator(t)
	tenantA := uuid.New()
	tenantB := uuid.New()

	router := gin.New()
	router.Use(auth.AuthenticateMiddleware(v, testWriteError))
	router.GET("/protected", func(c *gin.Context) {
		id, ok := auth.IdentityFromContext(c.Request.Context())
		if !ok {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "no identity"})
			return
		}
		regTenantID, _ := registryhttp.TenantIDFromContext(c.Request.Context())
		c.JSON(http.StatusOK, gin.H{
			"user_id":            id.UserID,
			"tenant_id":          id.TenantID.String(),
			"role":               string(id.Role),
			"registry_tenant_id": regTenantID.String(),
			"header_tenant":      c.GetHeader(registryhttp.TenantHeader),
		})
	})

	t.Run("missing authorization header returns 401", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/protected", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), "UNAUTHENTICATED")
		assert.Contains(t, rec.Body.String(), "missing authorization header")
	})

	t.Run("malformed header format (not Bearer) returns 401", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/protected", nil)
		req.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid authorization header format")
	})

	t.Run("empty bearer token returns 401", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/protected", nil)
		req.Header.Set("Authorization", "Bearer    ")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), "bearer token is empty")
	})

	t.Run("expired bearer token returns 401", func(t *testing.T) {
		expiredTok, err := auth.GenerateTestToken(auth.Identity{
			UserID:   "dev-1",
			TenantID: tenantA,
			Role:     auth.RoleAgentDeveloper,
		}, v.Config(), -10*time.Minute)
		require.NoError(t, err)

		req := httptest.NewRequest("GET", "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+expiredTok)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), "invalid or expired bearer token")
	})

	t.Run("untrusted client-supplied X-Tenant-ID header is stripped and identity strictly originates from JWT", func(t *testing.T) {
		validTok, err := v.IssueToken(auth.Identity{
			UserID:   "usr-tenant-a",
			TenantID: tenantA,
			Role:     auth.RoleCompanyAdmin,
		}, 15*time.Minute)
		require.NoError(t, err)

		req := httptest.NewRequest("GET", "/protected", nil)
		req.Header.Set("Authorization", "Bearer "+validTok)
		// Attacker attempts to spoof Tenant B
		req.Header.Set(registryhttp.TenantHeader, tenantB.String())

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))

		// Identity must be strictly Tenant A
		assert.Equal(t, tenantA.String(), body["tenant_id"])
		assert.Equal(t, tenantA.String(), body["registry_tenant_id"])
		// The client header must have been deleted
		assert.Equal(t, "", body["header_tenant"])
		assert.NotEqual(t, tenantB.String(), body["tenant_id"])
	})
}

// ---------------------------------------------------------------------------
// 3. RequireActiveTenantMiddleware Tests
// ---------------------------------------------------------------------------

type mockTenantChecker struct {
	activeMap map[uuid.UUID]bool
	errMap    map[uuid.UUID]error
}

func (m *mockTenantChecker) IsTenantActive(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	if err, ok := m.errMap[tenantID]; ok {
		return false, err
	}
	if active, ok := m.activeMap[tenantID]; ok {
		return active, nil
	}
	return true, nil
}

func TestRequireActiveTenantMiddleware(t *testing.T) {
	checker := &mockTenantChecker{
		activeMap: make(map[uuid.UUID]bool),
		errMap:    make(map[uuid.UUID]error),
	}

	router := gin.New()
	router.Use(func(c *gin.Context) {
		// Mock authentication context injection
		tenantStr := c.GetHeader("X-Mock-Tenant")
		roleStr := c.GetHeader("X-Mock-Role")
		if tenantStr != "" {
			tid, _ := uuid.Parse(tenantStr)
			c.Request = c.Request.WithContext(auth.WithIdentity(c.Request.Context(), auth.Identity{
				UserID:   "usr-1",
				TenantID: tid,
				Role:     auth.Role(roleStr),
			}))
		}
		c.Next()
	})
	router.Use(auth.RequireActiveTenantMiddleware(checker, testWriteError))
	router.GET("/active-only", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	activeTenant := uuid.New()
	suspendedTenant := uuid.New()
	errorTenant := uuid.New()

	checker.activeMap[activeTenant] = true
	checker.activeMap[suspendedTenant] = false
	checker.errMap[errorTenant] = errors.New("db connection failure")

	t.Run("active tenant passes through", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/active-only", nil)
		req.Header.Set("X-Mock-Tenant", activeTenant.String())
		req.Header.Set("X-Mock-Role", string(auth.RoleCompanyAdmin))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("suspended tenant blocked with 403 TENANT_SUSPENDED", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/active-only", nil)
		req.Header.Set("X-Mock-Tenant", suspendedTenant.String())
		req.Header.Set("X-Mock-Role", string(auth.RoleCompanyAdmin))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "TENANT_SUSPENDED")
	})

	t.Run("tenant verification error returns 403 TENANT_ERROR", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/active-only", nil)
		req.Header.Set("X-Mock-Tenant", errorTenant.String())
		req.Header.Set("X-Mock-Role", string(auth.RoleCompanyAdmin))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "TENANT_ERROR")
	})

	t.Run("super_admin bypasses tenant suspension", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/active-only", nil)
		req.Header.Set("X-Mock-Tenant", suspendedTenant.String())
		req.Header.Set("X-Mock-Role", string(auth.RoleSuperAdmin))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

// ---------------------------------------------------------------------------
// 4. Role-Based Access Control (RBAC) & Policy Tests
// ---------------------------------------------------------------------------

func TestRBACPolicy_FullMatrix(t *testing.T) {
	// 1. AgentDeveloper permissions
	t.Run("AgentDeveloper permissions", func(t *testing.T) {
		dev := auth.Identity{Role: auth.RoleAgentDeveloper, TenantID: uuid.New()}

		// Allowed actions
		assert.NoError(t, auth.Authorize(dev, auth.ActionAgentCreate))
		assert.NoError(t, auth.Authorize(dev, auth.ActionAgentRead))
		assert.NoError(t, auth.Authorize(dev, auth.ActionAgentExecute))
		assert.NoError(t, auth.Authorize(dev, auth.ActionVersionCreate))
		assert.NoError(t, auth.Authorize(dev, auth.ActionVersionUpdate))
		assert.NoError(t, auth.Authorize(dev, auth.ActionToolCreate))
		assert.NoError(t, auth.Authorize(dev, auth.ActionToolRead))
		assert.NoError(t, auth.Authorize(dev, auth.ActionToolUpdate))
		assert.NoError(t, auth.Authorize(dev, auth.ActionToolExecute))
		assert.NoError(t, auth.Authorize(dev, auth.ActionAuditRead))
		assert.NoError(t, auth.Authorize(dev, auth.ActionReliabilityGate))
		assert.NoError(t, auth.Authorize(dev, auth.ActionCredentialRead))

		// Forbidden actions
		assert.Error(t, auth.Authorize(dev, auth.ActionVersionPublish), "developer cannot publish versions")
		assert.Error(t, auth.Authorize(dev, auth.ActionAgentDelete), "developer cannot delete agents")
		assert.Error(t, auth.Authorize(dev, auth.ActionVersionDelete), "developer cannot delete versions")
		assert.Error(t, auth.Authorize(dev, auth.ActionCredentialManage), "developer cannot manage credentials")
		assert.Error(t, auth.Authorize(dev, auth.ActionTenantManage), "developer cannot manage tenants")
		assert.Error(t, auth.Authorize(dev, auth.ActionPlatformManage), "developer cannot manage platform")
		assert.Error(t, auth.Authorize(dev, auth.ActionReviewRead), "developer cannot access review queue")
		assert.Error(t, auth.Authorize(dev, auth.ActionReviewResolve), "developer cannot resolve reviews")
		assert.Error(t, auth.Authorize(dev, auth.ActionToolDelete), "developer cannot delete tools")
	})

	// 2. Reviewer permissions
	t.Run("Reviewer permissions", func(t *testing.T) {
		rev := auth.Identity{Role: auth.RoleReviewer, TenantID: uuid.New()}

		// Allowed actions
		assert.NoError(t, auth.Authorize(rev, auth.ActionAgentRead))
		assert.NoError(t, auth.Authorize(rev, auth.ActionVersionPublish))
		assert.NoError(t, auth.Authorize(rev, auth.ActionReviewRead))
		assert.NoError(t, auth.Authorize(rev, auth.ActionReviewResolve))
		assert.NoError(t, auth.Authorize(rev, auth.ActionToolRead))
		assert.NoError(t, auth.Authorize(rev, auth.ActionAuditRead))
		assert.NoError(t, auth.Authorize(rev, auth.ActionReliabilityGate))

		// Forbidden actions
		assert.Error(t, auth.Authorize(rev, auth.ActionAgentCreate), "reviewer cannot create agents")
		assert.Error(t, auth.Authorize(rev, auth.ActionAgentExecute), "reviewer cannot execute agents")
		assert.Error(t, auth.Authorize(rev, auth.ActionAgentDelete), "reviewer cannot delete agents")
		assert.Error(t, auth.Authorize(rev, auth.ActionVersionCreate), "reviewer cannot create versions")
		assert.Error(t, auth.Authorize(rev, auth.ActionVersionUpdate), "reviewer cannot update versions")
		assert.Error(t, auth.Authorize(rev, auth.ActionVersionDelete), "reviewer cannot delete versions")
		assert.Error(t, auth.Authorize(rev, auth.ActionCredentialManage), "reviewer cannot manage credentials")
		assert.Error(t, auth.Authorize(rev, auth.ActionCredentialRead), "reviewer cannot read credentials")
		assert.Error(t, auth.Authorize(rev, auth.ActionToolCreate), "reviewer cannot create tools")
		assert.Error(t, auth.Authorize(rev, auth.ActionToolUpdate), "reviewer cannot update tools")
		assert.Error(t, auth.Authorize(rev, auth.ActionToolDelete), "reviewer cannot delete tools")
		assert.Error(t, auth.Authorize(rev, auth.ActionToolExecute), "reviewer cannot execute tools")
	})

	// 3. CompanyAdmin permissions
	t.Run("CompanyAdmin permissions", func(t *testing.T) {
		admin := auth.Identity{Role: auth.RoleCompanyAdmin, TenantID: uuid.New()}

		// Allowed within tenant
		assert.NoError(t, auth.Authorize(admin, auth.ActionAgentCreate))
		assert.NoError(t, auth.Authorize(admin, auth.ActionAgentRead))
		assert.NoError(t, auth.Authorize(admin, auth.ActionAgentExecute))
		assert.NoError(t, auth.Authorize(admin, auth.ActionAgentDelete))
		assert.NoError(t, auth.Authorize(admin, auth.ActionVersionCreate))
		assert.NoError(t, auth.Authorize(admin, auth.ActionVersionUpdate))
		assert.NoError(t, auth.Authorize(admin, auth.ActionVersionPublish))
		assert.NoError(t, auth.Authorize(admin, auth.ActionVersionDelete))
		assert.NoError(t, auth.Authorize(admin, auth.ActionToolCreate))
		assert.NoError(t, auth.Authorize(admin, auth.ActionToolRead))
		assert.NoError(t, auth.Authorize(admin, auth.ActionToolUpdate))
		assert.NoError(t, auth.Authorize(admin, auth.ActionToolDelete))
		assert.NoError(t, auth.Authorize(admin, auth.ActionToolExecute))
		assert.NoError(t, auth.Authorize(admin, auth.ActionAuditRead))
		assert.NoError(t, auth.Authorize(admin, auth.ActionCredentialManage))
		assert.NoError(t, auth.Authorize(admin, auth.ActionCredentialRead))
		assert.NoError(t, auth.Authorize(admin, auth.ActionReviewRead))
		assert.NoError(t, auth.Authorize(admin, auth.ActionReviewResolve))
		assert.NoError(t, auth.Authorize(admin, auth.ActionTenantMemberManage))
		assert.NoError(t, auth.Authorize(admin, auth.ActionTenantMemberRead))

		// Forbidden platform-level actions
		assert.Error(t, auth.Authorize(admin, auth.ActionTenantCreate), "company admin cannot create root platform tenants")
		assert.Error(t, auth.Authorize(admin, auth.ActionTenantManage), "company admin cannot manage platform tenants")
		assert.Error(t, auth.Authorize(admin, auth.ActionPlatformManage), "company admin cannot manage platform config")
	})

	// 4. SuperAdmin permissions
	t.Run("SuperAdmin permissions", func(t *testing.T) {
		super := auth.Identity{Role: auth.RoleSuperAdmin, TenantID: uuid.New()}

		// Allowed platform actions
		assert.NoError(t, auth.Authorize(super, auth.ActionTenantCreate))
		assert.NoError(t, auth.Authorize(super, auth.ActionTenantManage))
		assert.NoError(t, auth.Authorize(super, auth.ActionTenantRead))
		assert.NoError(t, auth.Authorize(super, auth.ActionPlatformManage))

		// Forbidden tenant-scoped resource creation
		assert.Error(t, auth.Authorize(super, auth.ActionAgentCreate))
		assert.Error(t, auth.Authorize(super, auth.ActionAgentExecute))
		assert.Error(t, auth.Authorize(super, auth.ActionToolCreate))
		assert.Error(t, auth.Authorize(super, auth.ActionCredentialManage))
	})

	// 5. Unknown role
	t.Run("Unknown role fails all actions", func(t *testing.T) {
		unknown := auth.Identity{Role: "intruder", TenantID: uuid.New()}
		assert.Error(t, auth.Authorize(unknown, auth.ActionAgentRead))
	})
}

func TestRequireActionMiddleware(t *testing.T) {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		roleStr := c.GetHeader("X-Mock-Role")
		if roleStr != "" {
			c.Request = c.Request.WithContext(auth.WithIdentity(c.Request.Context(), auth.Identity{
				UserID:   "usr-1",
				TenantID: uuid.New(),
				Role:     auth.Role(roleStr),
			}))
		}
		c.Next()
	})

	router.POST("/publish",
		auth.RequireActionMiddleware(auth.ActionVersionPublish, testWriteError),
		func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"published": true})
		},
	)

	t.Run("unauthenticated request returns 401", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/publish", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), "UNAUTHENTICATED")
	})

	t.Run("agent_developer attempting to publish returns 403 FORBIDDEN", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/publish", nil)
		req.Header.Set("X-Mock-Role", string(auth.RoleAgentDeveloper))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "FORBIDDEN")
		assert.Contains(t, rec.Body.String(), "not authorized to perform action")
	})

	t.Run("reviewer attempting to publish succeeds with 200", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/publish", nil)
		req.Header.Set("X-Mock-Role", string(auth.RoleReviewer))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("company_admin attempting to publish succeeds with 200", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/publish", nil)
		req.Header.Set("X-Mock-Role", string(auth.RoleCompanyAdmin))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
	})
}
