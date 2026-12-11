package collect_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/noderings/prometheus-virtfusion-exporter/internal/collect"
)

const (
	adminTok = "admin-token"
	userTok  = "user-token"
)

// fakeVF mimics the VirtFusion endpoints the credential checker calls.
type fakeVF struct {
	adminStatus int    // /api/v1/connect
	userStatus  int    // /api/connect
	userStatus2 int    // /api/v1/users/{id}; 0 means 200 with userBody
	userBody    string // body for /api/v1/users/{id}
	calls       []string
}

func (f *fakeVF) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		f.calls = append(f.calls, r.URL.Path+" "+auth)
		switch {
		case r.URL.Path == "/api/v1/connect":
			if auth != "Bearer "+adminTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(f.adminStatus)
			_, _ = w.Write([]byte("[]"))
		case r.URL.Path == "/api/connect":
			if auth != "Bearer "+userTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(f.userStatus)
			_, _ = w.Write([]byte("[]"))
		case strings.HasPrefix(r.URL.Path, "/api/v1/users/"):
			if auth != "Bearer "+adminTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if f.userStatus2 != 0 {
				w.WriteHeader(f.userStatus2)
			}
			_, _ = w.Write([]byte(f.userBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const activeUser = `{"data":{"id":5,"admin":false,"suspended":false,"name":"Node Rings"}}`

func byCheck(results []collect.CredentialResult) map[string]collect.CredentialResult {
	out := map[string]collect.CredentialResult{}
	for _, r := range results {
		out[r.Check] = r
	}
	return out
}

func assertResult(t *testing.T, got collect.CredentialResult, value float64, reason string) {
	t.Helper()
	if got.Value != value || got.Reason != reason {
		t.Fatalf("%s = (%v, %q), want (%v, %q)", got.Check, got.Value, got.Reason, value, reason)
	}
}

func TestCredentialChecker_AllHealthy(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userBody: activeUser}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, userTok, 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckAdminAPI], collect.CredOK, collect.ReasonOK)
	assertResult(t, got[collect.CredCheckUserAPI], collect.CredOK, collect.ReasonOK)
	assertResult(t, got[collect.CredCheckClientUser], collect.CredOK, collect.ReasonOK)
}

// A suspended client user: its User API token is rejected while the
// admin token still works.
func TestCredentialChecker_SuspendedClientUser(t *testing.T) {
	f := &fakeVF{
		adminStatus: 200,
		userStatus:  403,
		userBody:    `{"data":{"id":5,"admin":false,"suspended":true}}`,
	}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, userTok, 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckAdminAPI], collect.CredOK, collect.ReasonOK)
	assertResult(t, got[collect.CredCheckUserAPI], collect.CredFail, collect.ReasonForbidden)
	assertResult(t, got[collect.CredCheckClientUser], collect.CredFail, collect.ReasonSuspended)
}

func TestCredentialChecker_BadAdminToken(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userBody: activeUser}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, "wrong", userTok, 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckAdminAPI], collect.CredFail, collect.ReasonUnauthorized)
	assertResult(t, got[collect.CredCheckUserAPI], collect.CredOK, collect.ReasonOK)
	// The user lookup needs the admin token, so it is unknown, not failed.
	assertResult(t, got[collect.CredCheckClientUser], collect.CredUnknown, collect.ReasonAdminAPIFailed)
	for _, c := range f.calls {
		if strings.HasPrefix(c, "/api/v1/users/") {
			t.Fatalf("user lookup should be skipped when the admin token fails: %v", f.calls)
		}
	}
}

func TestCredentialChecker_RevokedUserToken(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userBody: activeUser}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, "revoked", 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckUserAPI], collect.CredFail, collect.ReasonUnauthorized)
	assertResult(t, got[collect.CredCheckClientUser], collect.CredOK, collect.ReasonOK)
}

func TestCredentialChecker_NotConfigured(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userBody: activeUser}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, "", 0, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckAdminAPI], collect.CredOK, collect.ReasonOK)
	assertResult(t, got[collect.CredCheckUserAPI], collect.CredFail, collect.ReasonNotConfigured)
	assertResult(t, got[collect.CredCheckClientUser], collect.CredFail, collect.ReasonNotConfigured)
}

func TestCredentialChecker_AdminAccountUsedAsClientUser(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userBody: `{"data":{"id":1,"admin":true,"suspended":false}}`}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, userTok, 1, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckClientUser], collect.CredFail, collect.ReasonAdminUser)
}

func TestCredentialChecker_UserNotFound(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userStatus2: 404, userBody: `{"msg":"user not found"}`}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, userTok, 99, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckClientUser], collect.CredFail, collect.ReasonUserNotFound)
}

// VirtFusion < 8.0 has no GET /users/{id}: report unknown, never a failure.
func TestCredentialChecker_OldVirtFusionWithoutUserLookup(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 200, userStatus2: 404, userBody: `<html>Not Found</html>`}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, userTok, 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckClientUser], collect.CredUnknown, collect.ReasonUnsupported)
}

func TestCredentialChecker_RateLimitedIsUnknown(t *testing.T) {
	f := &fakeVF{adminStatus: 429, userStatus: 429, userBody: activeUser}
	srv := f.server(t)
	got := byCheck(collect.NewCredentialChecker(srv.URL, adminTok, userTok, 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckAdminAPI], collect.CredUnknown, collect.ReasonRateLimited)
	assertResult(t, got[collect.CredCheckUserAPI], collect.CredUnknown, collect.ReasonRateLimited)
}

func TestCredentialChecker_UnreachableIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	got := byCheck(collect.NewCredentialChecker(url, adminTok, userTok, 5, false).Run(context.Background()))

	assertResult(t, got[collect.CredCheckAdminAPI], collect.CredUnknown, collect.ReasonNetworkError)
	assertResult(t, got[collect.CredCheckUserAPI], collect.CredUnknown, collect.ReasonNetworkError)
	assertResult(t, got[collect.CredCheckClientUser], collect.CredUnknown, collect.ReasonAdminAPIFailed)
}

func TestCredentialChecker_CollectEmitsOneSeriesPerCheck(t *testing.T) {
	f := &fakeVF{adminStatus: 200, userStatus: 403, userBody: `{"data":{"id":5,"suspended":true}}`}
	srv := f.server(t)
	fams := collect.NewCredentialChecker(srv.URL, adminTok, userTok, 5, false).Collect(context.Background())

	got := map[string]string{}
	for _, fam := range familyNamed(fams, "vf_credential_check") {
		for _, m := range fam.Metric {
			l := labelMap(m)
			got[l["check"]] = l["reason"]
			if l["check"] == collect.CredCheckClientUser && m.GetGauge().GetValue() != 0 {
				t.Fatalf("client_user value = %v, want 0", m.GetGauge().GetValue())
			}
		}
	}
	want := map[string]string{"admin_api": "ok", "user_api": "forbidden", "client_user": "suspended"}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("series %s reason = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	// Tokens must never appear in labels.
	for _, fam := range fams {
		for _, m := range fam.Metric {
			for _, l := range m.Label {
				if strings.Contains(l.GetValue(), "token") {
					t.Fatalf("label leaks a token: %v", l)
				}
			}
		}
	}
}
