package api

import (
	"bytes"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
)

// recoverySecrets are what a request on a token route carries that no log line may hold: the link's token in the
// path, a query value, the credentials, the session cookie, the visitor's address and browser, the page it came from.
var recoverySecrets = []string{
	"tok_path_secret_0123", "query_secret_4567", "auth_secret_89", "Authorization", "Bearer",
	"cookie_secret_12", "203.0.113.77", "ua_secret_34", "referer-secret.example",
}

// recoveryRequest is a request on a token route, carrying every secret above.
func recoveryRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/public/reports/tok_path_secret_0123?k=query_secret_4567", nil)
	req.Header.Set("Authorization", "Bearer auth_secret_89")
	req.Header.Set("Cookie", "pulse_session=cookie_secret_12")
	req.Header.Set("X-Forwarded-For", "203.0.113.77")
	req.Header.Set("User-Agent", "ua_secret_34")
	req.Header.Set("Referer", "https://referer-secret.example/page")
	return req
}

// recoveryServe serves recoveryRequest through recovery on a route whose handler panics with rec, and returns the
// answer.
func recoveryServe(recovery gin.HandlerFunc, rec any) *httptest.ResponseRecorder {
	r := gin.New()
	r.Use(recovery)
	r.GET("/api/v1/public/reports/:token", func(*gin.Context) { panic(rec) })
	w := httptest.NewRecorder()
	r.ServeHTTP(w, recoveryRequest())
	return w
}

// A panic on a token route is answered 500 and logged with its value, the route's pattern and the stack, and no log
// line holds anything of the request: not the token in the path, not a query value, not a header's value. A broken
// connection, the case gin's own recovery printed the request for in every mode, is one line naming its kind.
//
// The control is gin's own recovery on the same request: it prints the token and the cookie, so this test can see a
// request that reaches the log.
//
// MUTATION CHECK: log c.Request.URL.Path (or the request's headers) in recoveryWith and the secrets go red; log the
// panic's value with a broken connection and its line names an address; answer anything but 500 and the status goes
// red.
func TestRecoveryNeverLogsTheRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// The control: gin's own recovery prints the request for a broken connection, in any mode.
	var leaked bytes.Buffer
	brokenPipe := &net.OpError{Op: "write", Net: "tcp", Err: os.NewSyscallError("write", syscall.EPIPE)}
	recoveryServe(gin.RecoveryWithWriter(&leaked), brokenPipe)
	if !strings.Contains(leaked.String(), "tok_path_secret_0123") || !strings.Contains(leaked.String(), "cookie_secret_12") {
		t.Fatalf("the control failed: gin's recovery did not print the request (%q), so the checks below prove nothing", leaked.String())
	}

	for _, tc := range []struct {
		name     string
		rec      any
		wantCode int
		wantLine []string
	}{
		{"a plain panic", "the handler broke", http.StatusInternalServerError,
			[]string{`"level":"ERROR"`, `"msg":"panic recovered"`, "the handler broke", "/api/v1/public/reports/:token", `"method":"GET"`, "recovery_test.go"}},
		{"an error", os.ErrInvalid, http.StatusInternalServerError,
			[]string{`"msg":"panic recovered"`, "invalid argument"}},
		{"a broken pipe", brokenPipe, 0, []string{`"level":"WARN"`, `"kind":"broken_pipe"`, "/api/v1/public/reports/:token"}},
		{"a reset connection", &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, 0,
			[]string{`"kind":"connection_reset"`}},
		{"an aborted handler", http.ErrAbortHandler, 0, []string{`"kind":"aborted"`}},
	} {
		var logs bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		w := recoveryServe(recoveryWith(func() *slog.Logger { return logger }), tc.rec)
		if tc.wantCode != 0 && w.Code != tc.wantCode {
			t.Errorf("%s: answered %d, want %d", tc.name, w.Code, tc.wantCode)
		}
		if n := strings.Count(strings.TrimSpace(logs.String()), "\n") + 1; logs.Len() == 0 || n != 1 {
			t.Errorf("%s: %d log line(s), want one: %s", tc.name, n, logs.String())
		}
		for _, want := range tc.wantLine {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("%s: the log line lacks %q: %s", tc.name, want, logs.String())
			}
		}
		for _, secret := range recoverySecrets {
			if strings.Contains(logs.String(), secret) {
				t.Errorf("%s: the log line holds %q from the request: %s", tc.name, secret, logs.String())
			}
		}
		// A broken connection's error names the addresses of both ends: never its text.
		if tc.wantCode == 0 && strings.Contains(logs.String(), `"error"`) {
			t.Errorf("%s: the line carries the error's text: %s", tc.name, logs.String())
		}
	}
}

// No engine of this server recovers with gin's own handler: every gin.New() engine that recovers uses
// RecoveryMiddleware, and gin.Default (which mounts gin's recovery and its request logger) is never used. Read from the
// source, test files and vendor aside.
//
// MUTATION CHECK: put gin.Recovery() back on main.go's router or on the spool replay's engine and this fails.
func TestNoEngineRecoversWithGinsOwnHandler(t *testing.T) {
	ginRecovery := regexp.MustCompile(`gin\.(Recovery|RecoveryWithWriter|CustomRecovery|CustomRecoveryWithWriter|Default)\(`)
	root := filepath.Join("..", "..")
	var found []string
	read := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		read++
		for i, line := range strings.Split(string(b), "\n") {
			if ginRecovery.MatchString(line) && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				found = append(found, path+":"+strconv.Itoa(i+1))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if read < 100 {
		t.Fatalf("read only %d Go files from %s: the walk is not reading the module", read, root)
	}
	if len(found) > 0 {
		t.Errorf("gin's own recovery is mounted at %v: use RecoveryMiddleware, which never logs the request", found)
	}
	// The two engines that recover use this package's handler.
	for _, f := range []string{filepath.Join(root, "cmd", "server", "main.go"), "spool_replay.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "RecoveryMiddleware()") {
			t.Errorf("%s does not mount RecoveryMiddleware", f)
		}
	}
}
