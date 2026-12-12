package safelog

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// addressKeys are the slog keys that carry an address: a site's (its domain, a page's host, a URL Pulse opened, a
// Search Console or Bing property) or a person's (an email).
var addressKeys = map[string]bool{
	"domain": true, "page_host": true, "host": true, "hostname": true, "url": true, "targetURL": true, "target_url": true,
	"property": true, "previousProperty": true, "site_url": true, "siteURL": true, "previousSiteURL": true, "email": true,
	"origin": true, "referrer": true, "page_url": true,
}

// addressLinesAllowed are the lines whose address key names no site of a customer and no person. Keyed by the file, the
// message and the key, so a new line in the same file is not let through by an old one.
var addressLinesAllowed = map[string]string{
	"internal/api/mcp_oauth.go|mcp: client metadata document refused|host":         "an AI client's own metadata host (claude.ai, chatgpt.com), not a site",
	"internal/api/mcp_capture.go|mcp request with a browser origin refused|origin": "the refused request's own Origin header, cut to 100 characters, not a site Pulse holds",
	"internal/api/billing_webhooks.go|mollie webhook: refund-in mirrored|origin":   "where a refund came from (a word), not an address",
	"internal/billing/odoo.go|odoo client initialized|url":                         "Ciphera's own Odoo",
	"internal/whatsnew/feed.go|whats new: could not read the docs feed|url":        "Ciphera's own docs feed",
	"cmd/server/cloud.go|notification relay enabled|url":                           "Ciphera's own relay",
	"cmd/server/cloud.go|iris producer configured|url":                             "Ciphera's own Iris",
	"cmd/server/cloud.go|billing: Mollie webhook URL|url":                          "Pulse's own webhook address",
}

// TestNoLogLineNamesASiteAddress (R90, 10-12-2026): no log line carries a site's address, a Search Console or Bing
// property, or a person's email under an address key. A line names the site by its id and a failure by its class
// (RequestCause, gsc.ErrorClass). It reads every slog call in internal/ and cmd/ (tests aside), whichever lines its
// arguments run over.
//
// MUTATION CHECK: put "domain", site.Domain back on any line (the purge, the page-decay watcher, the install-silent
// job) or "property" on a Search Console line and this goes red; let the walk miss a directory and the count check goes
// red.
func TestNoLogLineNamesASiteAddress(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	files, calls := 0, 0
	seen := map[string]bool{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.Walk(filepath.Join(root, dir), func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "slog" || len(call.Args) == 0 {
					return true
				}
				calls++
				msg := ""
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					msg, _ = strconv.Unquote(lit.Value)
				}
				for i := 1; i < len(call.Args); i += 2 {
					lit, ok := call.Args[i].(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					key, _ := strconv.Unquote(lit.Value)
					if !addressKeys[key] {
						continue
					}
					id := rel + "|" + msg + "|" + key
					if _, ok := addressLinesAllowed[id]; ok {
						seen[id] = true
						continue
					}
					t.Errorf("%s:%d: %q logs %q: name the site by its id and a failure by its class",
						rel, fset.Position(call.Pos()).Line, msg, key)
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if files < 500 || calls < 1000 {
		t.Fatalf("read %d files and %d log calls: the walk is not looking at the tree, and the test would pass vacuously", files, calls)
	}
	for id, why := range addressLinesAllowed {
		if !seen[id] {
			t.Errorf("allowed line %q (%s) is gone: remove it from the list", id, why)
		}
	}
}
