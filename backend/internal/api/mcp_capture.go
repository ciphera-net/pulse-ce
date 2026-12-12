package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// * What each MCP client actually sends — one INFO line per /oauth/* request,
// * per MCP initialize and tools/list, and per /mcp request a browser Origin
// * refused (design §9.2 and §12; M4, PULSE-42). Hosted assistants (claude.ai,
// * chatgpt.com, Copilot Studio, Mistral) can be observed nowhere else: their
// * requests start on the vendor's servers, so "which protocol version did it
// * speak, did it send resource, what did it register" is answerable only here.
// * It stays after M4: "which client connected, and why did it fail" is the
// * first question of every support case.
// *
// * 🔴 AN ALLOW-LIST OF FIELDS, NEVER HEADERS OR BODIES WHOLESALE (threat model
// * T23). Codes, code verifiers, access and refresh tokens, state and
// * code_challenge are never read into a field. A response body is buffered
// * only when the status is >= 400 — a token response is a 200 and is never
// * held — and only to read its "error" code. Every client-chosen string is
// * cleaned by the visitor-string rule and bounded.

const mcpCaptureBodyMax = 512

// * captureField cleans a client-chosen string (controls, format and
// * invisible characters stripped) and bounds it in runes.
func captureField(s string, max int) string {
	s = strings.Join(strings.Fields(CleanVisitorString(s)), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// * captureURL logs a client-chosen URL as scheme, host, port and path only:
// * a redirect URI's path identifies a connector, its query, fragment and
// * userinfo are nobody's business. Only an ABSOLUTE, HIERARCHICAL URL has
// * those parts to keep; anything else is logged as its shape and nothing of
// * its content (the M4 review, 24-09-2026). Before that, two shapes were
// * logged whole, query and all, by an attacker or by any client:
// *   - an opaque URL (https:SECRET@x, urn:…, mailto:…) parses with the whole
// *     remainder in u.Opaque, which clearing Query/Fragment/User never touched;
// *   - an unparseable one (a bad port, an invalid %-escape) fell back to the
// *     raw string.
// * A scheme-less reference is logged as its shape too: with no authority to
// * delimit it, its "path" can hold anything (token@host/path). A private-use
// * scheme with a path (com.example.app:/oauth2redirect, RFC 8252 §7.1) is
// * hierarchical and keeps its path.
func captureURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "(unparseable)"
	case u.Opaque != "":
		return captureField(u.Scheme, 32) + ":(opaque)"
	case u.Scheme == "":
		return "(relative)"
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.User = "", false, "", nil
	return captureField(u.String(), 200)
}

func captureURLs(vals []string, max int) []string {
	out := make([]string, 0, len(vals))
	for i, v := range vals {
		if i == max {
			out = append(out, "…")
			break
		}
		out = append(out, captureURL(v))
	}
	return out
}

func captureList(vals []string, max int) []string {
	out := make([]string, 0, len(vals))
	for i, v := range vals {
		if i == max {
			out = append(out, "…")
			break
		}
		out = append(out, captureField(v, 64))
	}
	return out
}

// * resourceShape: absent, the canonical /mcp URI, the canonical URI with a
// * trailing slash (resourceOK accepts that one variant), or something else,
// * logged by captureURL's rule — a resource indicator is a client-chosen URL
// * like any redirect, and its query is no more ours to keep.
func resourceShape(vals []string, canonical string) []any {
	switch {
	case len(vals) == 0:
		return []any{"resource", "absent"}
	case len(vals) == 1 && vals[0] == canonical:
		return []any{"resource", "canonical"}
	case len(vals) == 1 && vals[0] == canonical+"/":
		return []any{"resource", "canonical_slash"}
	default:
		return []any{"resource", "other", "resource_value", captureURLs(vals, 3)}
	}
}

type captureWriter struct {
	gin.ResponseWriter
	buf []byte
}

func (w *captureWriter) keep(b []byte) {
	if w.Status() >= 400 && len(w.buf) < mcpCaptureBodyMax {
		n := min(mcpCaptureBodyMax-len(w.buf), len(b))
		w.buf = append(w.buf, b[:n]...)
	}
}

func (w *captureWriter) Write(b []byte) (int, error) {
	w.keep(b)
	return w.ResponseWriter.Write(b)
}

func (w *captureWriter) WriteString(s string) (int, error) {
	w.keep([]byte(s))
	return w.ResponseWriter.WriteString(s)
}

type peekedBody struct {
	io.Reader
	io.Closer
}

// * peekBody reads up to limit bytes and hands the handler the SAME stream
// * back, so its own MaxBytesReader still refuses an oversized body exactly as
// * before. An oversized body yields no fields.
func peekBody(c *gin.Context, limit int64) []byte {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return nil
	}
	orig := c.Request.Body
	b, _ := io.ReadAll(io.LimitReader(orig, limit+1))
	c.Request.Body = peekedBody{io.MultiReader(bytes.NewReader(b), orig), orig}
	if int64(len(b)) > limit {
		return nil
	}
	return b
}

func mediaType(c *gin.Context) string {
	mt, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	return mt
}

// * captureOutcome: "consent" (authorize sent the person to /connect), the
// * OAuth error code the client received (in a redirect or a JSON body), "ok",
// * or http_<status> when a refusal carried no code.
func captureOutcome(status int, location string, body []byte, consentPrefix string) string {
	if status == http.StatusFound || status == http.StatusSeeOther {
		if strings.HasPrefix(location, consentPrefix) {
			return "consent"
		}
		if u, err := url.Parse(location); err == nil {
			if e := u.Query().Get("error"); e != "" {
				return captureField(e, 40)
			}
		}
		return "redirect"
	}
	if status >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			return captureField(e.Error, 40)
		}
		return "http_" + strconv.Itoa(status)
	}
	return "ok"
}

// * capture wraps one /oauth/* endpoint.
func (o *MCPOAuth) capture(endpoint string) gin.HandlerFunc {
	canonical := MCPResourceURL(o.BaseURL)
	consent := strings.TrimRight(o.FrontendURL, "/") + "/connect?"
	return func(c *gin.Context) {
		var fields []any
		switch endpoint {
		case "authorize":
			q := c.Request.URL.Query()
			fields = append(fields, "client_id", captureField(q.Get("client_id"), 200),
				"redirect_uri", captureURL(q.Get("redirect_uri")),
				"response_type", captureField(q.Get("response_type"), 20),
				"code_challenge_method", captureField(q.Get("code_challenge_method"), 10),
				"scope", captureField(q.Get("scope"), 100))
			fields = append(fields, resourceShape(q["resource"], canonical)...)
		case "token", "revoke":
			if mediaType(c) == "application/x-www-form-urlencoded" {
				if b := peekBody(c, mcpFormMaxBody); b != nil {
					if f, err := url.ParseQuery(string(b)); err == nil {
						fields = append(fields, "client_id", captureField(f.Get("client_id"), 200))
						if endpoint == "token" {
							fields = append(fields, "grant_type", captureField(f.Get("grant_type"), 40),
								"redirect_uri", captureURL(f.Get("redirect_uri")),
								"has_code_verifier", f.Get("code_verifier") != "",
								"scope", captureField(f.Get("scope"), 100))
							fields = append(fields, resourceShape(f["resource"], canonical)...)
						} else {
							fields = append(fields, "token_type_hint", captureField(f.Get("token_type_hint"), 20))
						}
					}
				}
			} else {
				fields = append(fields, "content_type", captureField(c.GetHeader("Content-Type"), 60))
			}
		case "register":
			if mediaType(c) == "application/json" {
				if b := peekBody(c, mcpDCRMaxBody); b != nil {
					fields = append(fields, captureRegistration(b)...)
				}
			} else {
				fields = append(fields, "content_type", captureField(c.GetHeader("Content-Type"), 60))
			}
		}

		w := &captureWriter{ResponseWriter: c.Writer}
		c.Writer = w
		c.Next()

		status := w.Status()
		attrs := []any{"endpoint", endpoint, "status", status,
			"outcome", captureOutcome(status, w.Header().Get("Location"), w.buf, consent),
			"user_agent", captureField(c.Request.UserAgent(), 160)}
		if origin := c.GetHeader("Origin"); origin != "" {
			attrs = append(attrs, "origin", captureField(origin, 100))
		}
		slog.Info("mcp oauth request", append(attrs, fields...)...)
	}
}

// * captureRegistration names what a DCR client registered: the fields the AS
// * reads, plus the sorted list of every top-level key (logo_uri, software_id,
// * client_uri… — which clients send what is an M4 question).
func captureRegistration(b []byte) []any {
	var raw map[string]json.RawMessage
	if json.Unmarshal(b, &raw) != nil {
		return []any{"registration", "not_json"}
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(raw[k], &s)
		return s
	}
	list := func(k string) []string {
		var l []string
		_ = json.Unmarshal(raw[k], &l)
		return l
	}
	return []any{"client_name", captureField(str("client_name"), 100), "redirect_uris", captureURLs(list("redirect_uris"), 5),
		"grant_types", captureList(list("grant_types"), 5), "response_types", captureList(list("response_types"), 5),
		"token_endpoint_auth_method", captureField(str("token_endpoint_auth_method"), 40),
		"scope", captureField(str("scope"), 100), "software_id", captureField(str("software_id"), 80),
		"software_version", captureField(str("software_version"), 40), "keys", captureList(keys, 25)}
}

// * mcpCaptureSessions logs initialize (the requested and negotiated protocol
// * versions) and tools/list — a 2026-07-28 client never sends initialize, so
// * tools/list is where its version and name are seen. The SDK's own
// * accessors read both eras: ClientInfo() and ProtocolVersion() take the
// * per-request _meta when present, else the session's initialize. With the
// * principal kind and, for an OAuth connection, which client it is.
// * Registered as SDK receiving middleware, so it runs after authentication.
func mcpCaptureSessions(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if method != "initialize" && method != "tools/list" {
			return res, err
		}
		attrs := []any{"method", method}
		if ex := req.GetExtra(); ex != nil {
			if ex.Header != nil {
				attrs = append(attrs, "protocol_version_header", captureField(ex.Header.Get("MCP-Protocol-Version"), 32),
					"user_agent", captureField(ex.Header.Get("User-Agent"), 160))
			}
			attrs = append(attrs, principalAttrs(ex.TokenInfo)...)
		}
		var info *mcp.Implementation
		if r, ok := req.(interface{ ClientInfo() *mcp.Implementation }); ok {
			info = r.ClientInfo()
		}
		version := ""
		if r, ok := req.(interface{ ProtocolVersion() string }); ok {
			version = r.ProtocolVersion()
		}
		if ip, ok := req.GetParams().(*mcp.InitializeParams); ok && ip != nil {
			attrs = append(attrs, "protocol_version_requested", captureField(ip.ProtocolVersion, 32))
			if ip.ClientInfo != nil {
				info = ip.ClientInfo
			}
		}
		if ir, ok := res.(*mcp.InitializeResult); ok && ir != nil {
			version = ir.ProtocolVersion
		}
		attrs = append(attrs, "protocol_version", captureField(version, 32))
		if info != nil {
			attrs = append(attrs, "client_name", captureField(info.Name, 64), "client_version", captureField(info.Version, 32))
		}
		if err != nil {
			attrs = append(attrs, "error", captureField(err.Error(), 160))
		}
		slog.Info("mcp session", attrs...)
		return res, err
	}
}

// * principalAttrs names who is calling: the principal kind and, for an OAuth
// * connection, which client it is.
func principalAttrs(ti *auth.TokenInfo) []any {
	p := principalFromTokenInfo(ti)
	if p == nil {
		return nil
	}
	attrs := []any{"principal", p.Kind()}
	if g, ok := p.(grantPrincipal); ok && g.g != nil {
		attrs = append(attrs, "client_id", captureField(g.g.ClientID, 200))
	}
	return attrs
}

// * mcpOriginNote logs the one /mcp refusal the edge and the client cannot
// * explain on their own: a request carrying a browser Origin, which
// * APINoCORSMiddleware answers 400 (T21). A hosted client that ever starts
// * sending Origin fails here, and this line is how that is seen.
func mcpOriginNote() gin.HandlerFunc {
	return func(c *gin.Context) {
		if origin := c.GetHeader("Origin"); origin != "" {
			slog.Info("mcp request with a browser origin refused", "origin", captureField(origin, 100),
				"user_agent", captureField(c.Request.UserAgent(), 160),
				"protocol_version_header", captureField(c.GetHeader("MCP-Protocol-Version"), 32))
		}
		c.Next()
	}
}

// * mcpUndeclaredMethods belong to capabilities this server does not declare
// * (prompts, resources, completions, logging). The SDK answers the list
// * methods with empty lists regardless; a server that handles a capability's
// * methods MUST declare it (SEP-2575), and one that does not declare it has
// * nothing to answer. Refused as method-not-found, like any unknown method.
var mcpUndeclaredMethods = map[string]bool{
	"prompts/list": true, "prompts/get": true,
	"resources/list": true, "resources/read": true, "resources/templates/list": true,
	"resources/subscribe": true, "resources/unsubscribe": true,
	"completion/complete": true, "logging/setLevel": true,
}

// * mcpRefuseUndeclared refuses them. It does NOT log: mcpNoteUndeclared does,
// * for both protocol eras, because this middleware never sees three of them
// * in the newer one.
func mcpRefuseUndeclared(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if !mcpUndeclaredMethods[method] {
			return next(ctx, method, req)
		}
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found: " + method}
	}
}

// * mcpNoteUndeclared logs every request for a method in mcpUndeclaredMethods
// * — a client that calls one regardless, rather than reading the
// * capabilities, is exactly what the M4 client runs need to see.
// *
// * 🔴 IT CANNOT LIVE IN THE SDK'S RECEIVING MIDDLEWARE (the M4 review,
// * 24-09-2026). For a 2026-07-28 request, go-sdk's ServerSession.handle
// * refuses logging/setLevel and resources/(un)subscribe — methods that era
// * removed — BEFORE any middleware runs, and reports it only to the SDK's
// * own logger, which is a discard handler unless set. So the method is read
// * from the body here, after authentication and just ahead of gin.WrapH, in
// * one place for both eras. Every method in the set is refused in either
// * era, by the SDK or by mcpRefuseUndeclared, so a line here is always a
// * refusal. The logged method is one of the set's fixed names; nothing else
// * of the body is read (T23).
func mcpNoteUndeclared() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodPost && mediaType(c) == "application/json" {
			if b := peekBody(c, mcpMaxRequestBytes); b != nil {
				for _, method := range undeclaredMethodsIn(b) {
					attrs := []any{"method", method,
						"user_agent", captureField(c.Request.UserAgent(), 160),
						"protocol_version_header", captureField(c.GetHeader("MCP-Protocol-Version"), 32)}
					attrs = append(attrs, principalAttrs(auth.TokenInfoFromContext(c.Request.Context()))...)
					slog.Info("mcp method for an undeclared capability refused", attrs...)
				}
			}
		}
		c.Next()
	}
}

// * undeclaredMethodsIn reads the method of one JSON-RPC message, or of each
// * message in a batch (the SDK still accepts a batch from a client older
// * than 2025-06-18, and VS Code's requests without MCP-Protocol-Version are
// * served as 2025-03-26), and returns those in mcpUndeclaredMethods.
func undeclaredMethodsIn(b []byte) []string {
	type envelope struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
	}
	var msgs []envelope
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) > 0 && t[0] == '[' {
		if json.Unmarshal(t, &msgs) != nil {
			return nil
		}
	} else {
		var one envelope
		if json.Unmarshal(t, &one) != nil {
			return nil
		}
		msgs = []envelope{one}
	}
	var out []string
	for _, m := range msgs {
		if m.JSONRPC == "2.0" && mcpUndeclaredMethods[m.Method] {
			out = append(out, m.Method)
		}
	}
	return out
}
