package httptransport

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStatisticsAreInstallationAdminOnly(t *testing.T) {
	auth := NewStaticBearerAuthenticator([]TokenBinding{
		{Token: "reader", Principal: Principal{Subject: "read", Roles: []Role{RoleViewer}}},
		{Token: "operator", Principal: Principal{Subject: "run", Roles: []Role{RoleOperator}}},
		{Token: "admin", Principal: Principal{Subject: "manage", Roles: []Role{RoleAdmin}}},
	})
	const off = `{"enabled":false,"features":false}`
	for _, test := range []struct {
		mode, token, method, body string
		status                    int
	}{
		{"token", "", "GET", "", 401},
		{"token", "reader", "GET", "", 403},
		{"token", "operator", "PUT", off, 403},
		{"cloud", "admin", "GET", "", 404},
		{"cloud", "admin", "PUT", off, 404},
		{"token", "admin", "GET", "", 200},
		{"token", "admin", "PUT", `{"enabled":true}`, 400},
		{"token", "admin", "PUT", `{"enabled":false,"features":true}`, 400},
		{"token", "admin", "PUT", `{"enabled":false,"features":false,"id":"untrusted"}`, 400},
		{"token", "admin", "PUT", off, 503},
	} {
		handler := NewRouter(Dependencies{Authenticator: auth, AuthMode: test.mode})
		request := httptest.NewRequest(test.method, "/api/statistics", strings.NewReader(test.body))
		request.Header.Set("Authorization", "Bearer "+test.token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.status {
			t.Fatalf("%s %s %s: got %d, want %d", test.mode, test.token, test.method, response.Code, test.status)
		}
		if response.Code == http.StatusOK && (response.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(response.Body.String()) != `{"available":false,"enabled":false,"features":false}`) {
			t.Fatal("unexpected statistics response for a development build")
		}
	}
}
