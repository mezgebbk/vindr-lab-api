package mw

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/ioutil"
	"net/http"
	"strings"
	"time"

	"vindr-lab-api/keycloak"
	"vindr-lab-api/utils"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt"
	"github.com/spf13/viper"
	"go.uber.org/zap"
)

var GIN_CONTEXT_AUTHINFO = "AuthInfo"
var JWT_KEYS *keycloak.JWTKeys

// keycloakHTTPClient is a dedicated client for fetching JWT public keys.
// It must NOT mutate http.DefaultTransport — doing so propagates
// InsecureSkipVerify to every other HTTP client in the process.
// Set keycloak.tls_skip_verify=true in config only for development.
var keycloakHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if viper.GetBool("keycloak.tls_skip_verify") {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func getJWTKeysFromKeycloak(uri string) keycloak.JWTKeys {
	utils.LogDebug(uri)
	client := keycloakHTTPClient()
	res, err := client.Get(uri)
	if err != nil {
		panic(err)
	}
	defer res.Body.Close()

	body, err := ioutil.ReadAll(res.Body)
	if err != nil {
		panic(err)
	}
	jwtKeys := keycloak.JWTKeys{}
	if err = json.Unmarshal(body, &jwtKeys); err != nil {
		panic(err)
	}

	return jwtKeys
}

func ParseJWTAccessToken(token string) (*Account, error) {

	if JWT_KEYS == nil {
		JWT_KEYS = &keycloak.JWTKeys{}
		*JWT_KEYS = getJWTKeysFromKeycloak(fmt.Sprintf("%s/auth/realms/%s",
			viper.GetString("keycloak.uri"), viper.GetString("keycloak.app_realm")))
	}

	isValid, err := VerifyTokenWithPubkey(token, JWT_KEYS.PublicKey)
	if err != nil {
		return nil, err
	}
	if !isValid {
		return nil, errors.New("token signature is invalid")
	}

	authClaim, err := parseClaims(token)
	if err != nil {
		return nil, err
	}

	if time.Now().Unix() > authClaim.Exp {
		return nil, errors.New("token expired")
	}

	account := authClaim.ConvertAuthClaimToAccount()
	if account.Username == "" {
		return nil, errors.New("token missing username")
	}
	return account, nil
}

// parseClaims extracts the claims from a JWT without re-verifying the signature.
// Callers MUST verify the signature separately (via VerifyTokenWithPubkey)
// before calling this — never use parseClaims as the sole gate on a token.
func parseClaims(token string) (*AuthClaim, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed token")
	}
	parsed, _, err := new(jwt.Parser).ParseUnverified(token, jwt.MapClaims{})
	if err != nil {
		return nil, err
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, errors.New("token claims are not a map")
	}
	jsonString, err := json.Marshal(claims)
	if err != nil {
		return nil, err
	}
	authClaim := &AuthClaim{}
	if err := json.Unmarshal(jsonString, authClaim); err != nil {
		return nil, err
	}
	return authClaim, nil
}

func WrapAuthInfo(logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		if authHeader == "" {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		splitted := strings.Split(authHeader, " ")
		if len(splitted) != 2 || splitted[0] != "Bearer" {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		authp, err := ParseJWTAccessToken(splitted[1])
		if err != nil || authp == nil {
			logger.Debug("JWT validation failed", zap.Error(err))
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		c.Set(GIN_CONTEXT_AUTHINFO, authp)
		c.Next()
	}
}

func GetAuthInfoFromGin(c *gin.Context) *Account {
	if inf, exists := c.Get(GIN_CONTEXT_AUTHINFO); exists {
		var account Account
		bytes, err := json.Marshal(inf)
		if err != nil {
			return nil
		}
		json.Unmarshal(bytes, &account)
		return &account
	}
	return nil
}

func ValidPerms(rResource, rScope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		authHeader := c.GetHeader("Authorization")
		splitted := strings.Split(authHeader, " ")
		if len(splitted) != 2 || splitted[0] != "Bearer" {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		token := splitted[1]

		// Verify the signature first.  ParseJWTAccessTokenToObject only
		// extracts claims — without this gate, a forged token with arbitrary
		// roles would pass authorization.
		if JWT_KEYS == nil {
			JWT_KEYS = &keycloak.JWTKeys{}
			*JWT_KEYS = getJWTKeysFromKeycloak(fmt.Sprintf("%s/auth/realms/%s",
				viper.GetString("keycloak.uri"), viper.GetString("keycloak.app_realm")))
		}
		isValid, err := VerifyTokenWithPubkey(token, JWT_KEYS.PublicKey)
		if err != nil || !isValid {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		p, err := ParseJWTAccessTokenToObject(token)
		if err != nil || p == nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		if time.Now().Unix() > p.Exp {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}

		for _, perm := range p.Authorization.Permissions {
			for _, scope := range perm.Scopes {
				if scope == rScope && perm.Rsname == rResource {
					c.Next()
					return
				}
			}
		}

		if hasRolePermission(p.RealmRoles, rResource, rScope) {
			c.Next()
			return
		}

		c.AbortWithStatus(http.StatusForbidden)
	}
}

// ParseJWTAccessTokenToObject extracts the AuthClaim from a JWT.  It does
// NOT verify the signature — the caller is responsible for that gate
// (see ValidPerms).  Treat the returned claims as untrusted until verified.
func ParseJWTAccessTokenToObject(token string) (*AuthClaim, error) {
	return parseClaims(token)
}

func VerifyTokenWithPubkey(token, keyData string) (bool, error) {
	if !strings.Contains(keyData, "BEGIN PUBLIC KEY") {
		keyData = fmt.Sprintf("-----BEGIN PUBLIC KEY-----\n%s\n-----END PUBLIC KEY-----", keyData)
	}

	key, err := jwt.ParseRSAPublicKeyFromPEM([]byte(keyData))
	if err != nil {
		return false, err
	}

	parts := strings.Split(token, ".")
	err = jwt.SigningMethodRS256.Verify(strings.Join(parts[0:2], "."), parts[2], key)
	if err != nil {
		return false, nil
	}
	return true, nil
}
