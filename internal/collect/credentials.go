package collect

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog/log"

	"github.com/noderings/prometheus-virtfusion-exporter/internal/metrics"
)

// Credential check names (the "check" label of vf_credential_check).
const (
	CredCheckAdminAPI   = "admin_api"
	CredCheckUserAPI    = "user_api"
	CredCheckClientUser = "client_user"
)

// Credential check values.
const (
	CredFail    = 0.0
	CredOK      = 1.0
	CredUnknown = -1.0
)

// Credential check reasons (the "reason" label). Kept to a small fixed set so
// the series count stays bounded.
const (
	ReasonOK             = "ok"
	ReasonNotConfigured  = "not_configured"
	ReasonUnauthorized   = "unauthorized"  // HTTP 401
	ReasonForbidden      = "forbidden"     // HTTP 403
	ReasonRateLimited    = "rate_limited"  // HTTP 429
	ReasonHTTPError      = "http_error"    // any other non-2xx
	ReasonNetworkError   = "network_error" // DNS, TLS, timeout, refused
	ReasonSuspended      = "suspended"
	ReasonAdminUser      = "admin_user"
	ReasonUserNotFound   = "user_not_found"
	ReasonUnsupported    = "unsupported"      // VirtFusion < 8.0 has no GET /users/{id}
	ReasonAdminAPIFailed = "admin_api_failed" // cannot look the user up
)

// CredentialResult is the outcome of one credential check.
type CredentialResult struct {
	Check      string
	Value      float64
	Reason     string
	StatusCode int
}

// CredentialChecker verifies the two VirtFusion credentials the agent holds:
// the Global (admin) API token and the client user + its User API token.
//
// Plain orders only need the admin token. Orders that carry cloud-init
// (Instant Apps, user-data) or a chosen password are built through the User
// API as the client user, so a suspended client user or a bad User API token
// only shows up on those orders. These checks surface both up front.
type CredentialChecker struct {
	baseURL      string
	adminToken   string
	userAPIToken string
	userID       int
	httpClient   *http.Client
}

// NewCredentialChecker builds a checker. userAPIToken and userID may be empty
// or zero; the user checks then report not_configured.
func NewCredentialChecker(baseURL, adminToken, userAPIToken string, userID int, insecureSkipTLS bool) *CredentialChecker {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if insecureSkipTLS {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // G402: opt-in --insecure-skip-tls flag for panels with self-signed certificates
	}
	return &CredentialChecker{
		baseURL:      strings.TrimRight(baseURL, "/"),
		adminToken:   strings.TrimSpace(adminToken),
		userAPIToken: strings.TrimSpace(userAPIToken),
		userID:       userID,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   20 * time.Second,
		},
	}
}

// Run performs all checks. It never returns an error: every failure is a result.
func (c *CredentialChecker) Run(ctx context.Context) []CredentialResult {
	admin := c.checkAdminAPI(ctx)
	return []CredentialResult{
		admin,
		c.checkUserAPI(ctx),
		c.checkClientUser(ctx, admin),
	}
}

// Collect runs the checks and returns them as metric families.
func (c *CredentialChecker) Collect(ctx context.Context) []*dto.MetricFamily {
	results := c.Run(ctx)
	families := make([]*dto.MetricFamily, 0, len(results))
	for _, r := range results {
		families = append(families, gaugeFamily(metrics.CredentialCheck, r.Value, r.Check, r.Reason))
		ev := log.Info()
		if r.Value != CredOK {
			ev = log.Warn()
		}
		ev.Str("check", r.Check).
			Str("reason", r.Reason).
			Int("status", r.StatusCode).
			Msg("virtfusion credential check")
	}
	metrics.ExporterLastSuccess.WithLabelValues("credentials").Set(float64(time.Now().Unix()))
	return families
}

// checkAdminAPI: GET /api/v1/connect with the Global API token.
func (c *CredentialChecker) checkAdminAPI(ctx context.Context) CredentialResult {
	r := CredentialResult{Check: CredCheckAdminAPI}
	if c.adminToken == "" {
		r.Value, r.Reason = CredFail, ReasonNotConfigured
		return r
	}
	status, _, err := c.get(ctx, "/api/v1/connect", c.adminToken)
	r.StatusCode = status
	r.Value, r.Reason = classifyAuthCall(status, err)
	return r
}

// checkUserAPI: GET /api/connect with the client user's User API token.
// VirtFusion rejects this token when the user is suspended or the token was
// revoked, which is exactly what breaks cloud-init builds.
func (c *CredentialChecker) checkUserAPI(ctx context.Context) CredentialResult {
	r := CredentialResult{Check: CredCheckUserAPI}
	if c.userAPIToken == "" {
		r.Value, r.Reason = CredFail, ReasonNotConfigured
		return r
	}
	status, _, err := c.get(ctx, "/api/connect", c.userAPIToken)
	r.StatusCode = status
	r.Value, r.Reason = classifyAuthCall(status, err)
	return r
}

// checkClientUser: GET /api/v1/users/{id} with the admin token (VirtFusion 8.0+).
// The client user must exist, not be suspended, and not be an administrator.
func (c *CredentialChecker) checkClientUser(ctx context.Context, admin CredentialResult) CredentialResult {
	r := CredentialResult{Check: CredCheckClientUser}
	if c.userID <= 0 {
		r.Value, r.Reason = CredFail, ReasonNotConfigured
		return r
	}
	if admin.Value != CredOK {
		r.Value, r.Reason = CredUnknown, ReasonAdminAPIFailed
		return r
	}
	status, body, err := c.get(ctx, fmt.Sprintf("/api/v1/users/%d", c.userID), c.adminToken)
	r.StatusCode = status
	if err != nil {
		r.Value, r.Reason = CredUnknown, ReasonNetworkError
		return r
	}
	switch {
	case status == http.StatusOK:
		var envelope struct {
			Data struct {
				ID        int  `json:"id"`
				Admin     bool `json:"admin"`
				Suspended bool `json:"suspended"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			r.Value, r.Reason = CredUnknown, ReasonHTTPError
			return r
		}
		switch {
		case envelope.Data.Suspended:
			r.Value, r.Reason = CredFail, ReasonSuspended
		case envelope.Data.Admin:
			r.Value, r.Reason = CredFail, ReasonAdminUser
		default:
			r.Value, r.Reason = CredOK, ReasonOK
		}
	case status == http.StatusNotFound && strings.Contains(strings.ToLower(string(body)), "user not found"):
		r.Value, r.Reason = CredFail, ReasonUserNotFound
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		// Route missing: VirtFusion older than 8.0. The user_api check still
		// catches a suspended user, because its token is rejected.
		r.Value, r.Reason = CredUnknown, ReasonUnsupported
	case status == http.StatusTooManyRequests:
		r.Value, r.Reason = CredUnknown, ReasonRateLimited
	default:
		r.Value, r.Reason = CredUnknown, ReasonHTTPError
	}
	return r
}

// classifyAuthCall maps a token-check response to a value and reason.
// Rate limiting and network trouble are unknown, not failures: they say
// nothing about whether the token is valid.
func classifyAuthCall(status int, err error) (float64, string) {
	if err != nil {
		return CredUnknown, ReasonNetworkError
	}
	switch {
	case status >= 200 && status < 300:
		return CredOK, ReasonOK
	case status == http.StatusUnauthorized:
		return CredFail, ReasonUnauthorized
	case status == http.StatusForbidden:
		return CredFail, ReasonForbidden
	case status == http.StatusTooManyRequests:
		return CredUnknown, ReasonRateLimited
	default:
		return CredUnknown, ReasonHTTPError
	}
}

const maxCredentialBody = 64 * 1024

func (c *CredentialChecker) get(ctx context.Context, path, token string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCredentialBody))
	if err != nil && !errors.Is(err, io.EOF) {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}
