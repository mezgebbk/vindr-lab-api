package study

import (
	"fmt"
	"sync"
)

// TenantConfig holds the Orthanc connection parameters for one hospital silo.
//
// In production these values must come from a secrets manager (Kubernetes
// Secrets, HashiCorp Vault, AWS Secrets Manager, etc.) — never from a
// plain config file that is committed to git.
type TenantConfig struct {
	OrthancURI      string
	OrthancUser     string
	OrthancPassword string
}

// TenantRouter maps hospital_id JWT claims to pre-created, per-hospital
// StudyOrthanC clients.
//
// Construction happens once at startup (NewTenantRouter) and the map is
// read-only for the lifetime of the process.  The RWMutex is in place so
// that future hot-reload of newly onboarded hospitals (without a restart)
// can be added without breaking existing callers.
type TenantRouter struct {
	mu      sync.RWMutex
	clients map[string]*StudyOrthanC
}

// NewTenantRouter builds a router from a map of hospital_id → TenantConfig.
// Call this once at startup; the returned router is safe for concurrent use.
//
// Panics if tenants is empty — a deployment with no configured hospitals
// is a misconfiguration, not a runtime error that should be silently swallowed.
func NewTenantRouter(tenants map[string]TenantConfig) *TenantRouter {
	if len(tenants) == 0 {
		panic("TenantRouter: no tenants configured — set [tenants.*] in config")
	}
	clients := make(map[string]*StudyOrthanC, len(tenants))
	for id, cfg := range tenants {
		clients[id] = NewStudyOrthanC(cfg.OrthancURI, cfg.OrthancUser, cfg.OrthancPassword)
	}
	return &TenantRouter{clients: clients}
}

// Get returns the Orthanc client for the given hospital_id.
//
// Returns a descriptive error (never nil + nil) when the ID is empty or
// unknown.  Callers should map this to HTTP 403 Forbidden — it indicates
// either a misconfigured user (no hospital_id attribute in Keycloak) or an
// attempt to access a hospital silo that has not been provisioned yet.
func (r *TenantRouter) Get(hospitalID string) (*StudyOrthanC, error) {
	if hospitalID == "" {
		return nil, fmt.Errorf("hospital_id claim is missing from JWT — " +
			"set the hospital_id user attribute in Keycloak for this user")
	}
	r.mu.RLock()
	client, ok := r.clients[hospitalID]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("hospital_id %q is not a known tenant in this deployment", hospitalID)
	}
	return client, nil
}
