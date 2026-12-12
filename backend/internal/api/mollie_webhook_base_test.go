package api

// Where the Mollie webhook URL comes from, and what the base that now feeds it must not move.
//
// MOLLIE_WEBHOOK_BASE_URL lets the host Mollie's servers call differ from PULSE_APP_URL. Two things
// have to stay true, and the handler tests cannot see both: no place builds the URL inline any more,
// and the two Google redirect URIs, which a browser follows, stay on PULSE_APP_URL.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
)

// TestMollieWebhookURLHasOneBuilder pins that no non-test source in this package names the webhook
// route's path: every Mollie create call takes its URL from Config.MollieWebhookURL, so the base
// reaches every payment and subscription.
//
// 🔴 WHY A SOURCE TEST. Only two of the seven call sites have a handler test that reads the URL
// back (the checkout and the first-payment webhook); the mandate update, the resumed subscription,
// the downgrade, the upgrade and the proration webhook have none. A site that went back to
// PulseAppURL plus the path would pass every other test, and in production it would not even
// misbehave: only an environment that sets the base (staging) would hand Mollie a callback host
// that never answers, and nothing would say so.
func TestMollieWebhookURLHasOneBuilder(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING && strings.Contains(n.Value, "/api/webhooks/mollie") {
					t.Errorf("%s names the Mollie webhook path in a string literal: build the URL with "+
						"cfg.MollieWebhookURL(), or MOLLIE_WEBHOOK_BASE_URL will not reach it", fset.Position(n.Pos()))
				}
			case *ast.SelectorExpr:
				if n.Sel.Name == "MollieWebhookURL" {
					calls[name]++
				}
			}
			return true
		})
	}

	// * Liveness: the walk must still SEE the call sites it guards. If the handlers move or the
	// * method is renamed, a pass over nothing would read as a pass.
	for _, name := range []string{"billing_handlers.go", "billing_webhooks.go"} {
		if calls[name] == 0 {
			t.Errorf("%s has no call to MollieWebhookURL(): the walk no longer sees the call sites "+
				"this test guards, so it is checking nothing. Point it at where they went.", name)
		}
	}
}

// TestMollieWebhookBaseLeavesTheGoogleCallbacksOnPulseAppURL: PULSE_APP_URL builds the Google
// redirect URIs, and a Mollie base naming another host must not move them. Google sends a browser
// back to a redirect URI that has to be one registered with it; Mollie's servers are a different
// caller of a different route. GA4's is checked here; Search Console's, a paid feature of the
// self-hosted editions, in gsc_redirect_test.go.
func TestMollieWebhookBaseLeavesTheGoogleCallbacksOnPulseAppURL(t *testing.T) {
	cfg := &config.Config{PulseAppURL: "https://app.pulse.test", MollieWebhookBaseURL: "https://hooks.pulse.test"}
	if got, want := ga4RedirectURI(cfg), "https://app.pulse.test/api/v1/integrations/ga4/callback"; got != want {
		t.Errorf("ga4RedirectURI = %q, want %q", got, want)
	}
}
