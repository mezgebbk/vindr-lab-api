package report

import (
	"fmt"
	"sync"
)

// ReportTenantConfig holds Orthanc connection parameters for one hospital silo,
// used specifically by the report (SR) endpoints.
type ReportTenantConfig struct {
	OrthancURI      string
	OrthancUser     string
	OrthancPassword string
}

// ReportTenantRouter maps hospital_id JWT claims to per-hospital ReportOrthanC
// clients.  Mirrors the design of study.TenantRouter; both are built from the
// same tenant config block in main.go.
type ReportTenantRouter struct {
	mu      sync.RWMutex
	clients map[string]*ReportOrthanC
}

// NewReportTenantRouter builds the router at startup.
// Panics on empty input — a no-tenant deployment is a misconfiguration.
func NewReportTenantRouter(tenants map[string]ReportTenantConfig) *ReportTenantRouter {
	if len(tenants) == 0 {
		panic("ReportTenantRouter: no tenants configured")
	}
	clients := make(map[string]*ReportOrthanC, len(tenants))
	for id, cfg := range tenants {
		clients[id] = NewReportOrthanC(cfg.OrthancURI, cfg.OrthancUser, cfg.OrthancPassword)
	}
	return &ReportTenantRouter{clients: clients}
}

// Get returns the ReportOrthanC client for the given hospital_id.
// Returns a descriptive error (map to HTTP 403) when the ID is absent or unknown.
func (r *ReportTenantRouter) Get(hospitalID string) (*ReportOrthanC, error) {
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
