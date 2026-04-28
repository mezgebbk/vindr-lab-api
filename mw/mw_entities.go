package mw

import (
	"encoding/json"
)

type AuthClaim struct {
	Exp          int64  `json:"exp"`
	Iat          int    `json:"iat"`
	AuthTime     int    `json:"auth_time"`
	Jti          string `json:"jti"`
	Iss          string `json:"iss"`
	Aud          string `json:"aud"`
	Sub          string `json:"sub"`
	Typ          string `json:"typ"`
	Azp          string `json:"azp"`
	SessionState string `json:"session_state"`
	Acr          string `json:"acr"`
	RealmAccess  struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
	ResourceAccess map[string]interface{} `json:"resource_access"`
	Authorization  struct {
		Permissions []struct {
			Scopes []string `json:"scopes"`
			Rsid   string   `json:"rsid"`
			Rsname string   `json:"rsname"`
		} `json:"permissions"`
	} `json:"authorization"`
	Scope             string   `json:"scope"`
	RealmRoles        []string `json:"realm_roles"`
	EmailVerified     bool     `json:"email_verified"`
	PreferredUsername string   `json:"preferred_username"`
	// HospitalID is populated by the Keycloak user-attribute protocol mapper.
	// Every user must have hospital_id set in Keycloak; missing it results in
	// HTTP 403 on any Orthanc-backed endpoint.
	HospitalID string `json:"hospital_id"`
}

type Account struct {
	ID          string   `json:"id"`
	Username    string   `json:"username"`
	SystemRoles []string `json:"system_roles"`
	ExpTime     int64    `json:"exp_time"`
	// HospitalID is the tenant identifier extracted from the JWT hospital_id claim.
	// It is used by the tenant router to direct Orthanc API calls to the
	// correct per-hospital Orthanc silo.
	HospitalID string `json:"hospital_id"`
}

func (object *Account) String() string {
	b, _ := json.Marshal(object)
	return string(b)
}

func (object *AuthClaim) String() string {
	b, _ := json.Marshal(object)
	return string(b)
}

func (authClaim *AuthClaim) ConvertAuthClaimToAccount() *Account {
	// Prefer the custom realm_roles claim (set by vinlab-frontend mapper).
	// Fall back to realm_access.roles when the token is a UMA RPT (audience
	// vinlab-backend) which does not carry the custom claim.
	roles := authClaim.RealmRoles
	if len(roles) == 0 {
		roles = authClaim.RealmAccess.Roles
	}
	return &Account{
		ID:          authClaim.Sub,
		SystemRoles: roles,
		ExpTime:     authClaim.Exp,
		Username:    authClaim.PreferredUsername,
		HospitalID:  authClaim.HospitalID,
	}
}
