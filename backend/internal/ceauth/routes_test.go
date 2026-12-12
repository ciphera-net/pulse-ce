//go:build community

package ceauth

import (
	"database/sql"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// mountedRoutes is every "METHOD path" Mount registers on /api/v1/auth, from the router itself.
func mountedRoutes(t *testing.T) map[string]bool {
	t.Helper()
	gin.SetMode(gin.TestMode)
	s := New(func() *sql.DB { return nil }, nil, strings.Repeat("j", 48), "https://analytics.example.com", nil,
		Options{AppURL: "https://analytics.example.com", SetupCode: testSetupCode})
	r := gin.New()
	s.Mount(r.Group("/api/v1/auth"))
	out := map[string]bool{}
	for _, rt := range r.Routes() {
		out[rt.Method+" "+rt.Path] = true
	}
	return out
}

// emailLinkRoutes are the paid edition's flows through an emailed link: the reset by email, the change's
// confirmation, and the calls about a change waiting for its link.
var emailLinkRoutes = []string{
	"POST /api/v1/auth/password/forgot",
	"POST /api/v1/auth/password/reset",
	"POST /api/v1/auth/user/email/confirm",
	"GET /api/v1/auth/user/email/pending",
	"POST /api/v1/auth/user/email/cancel",
	"POST /api/v1/auth/user/email/resend",
}

// TestCommunityAccountRoutesOfEveryEdition: both editions answer a person's own change of address and the server
// admin's reset of another account's password.
func TestCommunityAccountRoutesOfEveryEdition(t *testing.T) {
	got := mountedRoutes(t)
	for _, want := range []string{"POST /api/v1/auth/user/email/request", "POST /api/v1/auth/admin/users/:id/password",
		"PUT /api/v1/auth/user/password", "POST /api/v1/auth/login"} {
		if !got[want] {
			keys := make([]string, 0, len(got))
			for k := range got {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Errorf("%s is not mounted; the routes are:\n%s", want, strings.Join(keys, "\n"))
		}
	}
}
