package dashboard

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"praxis/internal/domain"
	"praxis/internal/inference/localmodel"
	"praxis/internal/modules/guardrail"
	"praxis/internal/modules/memory"
	"praxis/internal/modules/progress"
	"praxis/internal/testkit"
	thttp "praxis/internal/transport/http"
)

func newDashEval() *testkit.FullStubEval {
	return &testkit.FullStubEval{
		StubEval: testkit.StubEval{
			EvalName: "noop",
			Decision: testkit.InsertDecision("architecture", "invariant"),
		},
	}
}

func newTestDeps(t *testing.T, dbPath string, eval domain.Evaluator, modelsDir string, hooks thttp.DashboardHooks) Deps {
	t.Helper()
	if dbPath == "" {
		dbPath = ":memory:"
	}
	if modelsDir == "" {
		modelsDir = t.TempDir()
	}
	mem, err := memory.Open(dbPath, eval)
	if err != nil {
		t.Fatalf("memory.Open: %v", err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	prog := progress.New(mem)
	gr := guardrail.New(mem, prog)
	mgr := localmodel.NewManager(modelsDir)
	mem.Router().AttachLocalManager(mgr)
	return Deps{
		Memory:     mem,
		Progress:   prog,
		Guardrail:  gr,
		LocalModel: mgr,
		Hooks:      hooks,
	}
}

func doHX(t *testing.T, method, targetURL string, form url.Values) (int, string) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		t.Fatalf("NewRequest %s %s: %v", method, targetURL, err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("HX-Request", "true")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, targetURL, err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(b)
}

func doSessionReq(h http.Handler, method, host, path string, hx bool, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, "http://"+host+path, body)
	req.Host = host
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if hx {
		req.Header.Set("HX-Request", "true")
	}
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func loginSessionCookie(t *testing.T, h http.Handler, host, token string) *http.Cookie {
	t.Helper()
	rec := doSessionReq(h, http.MethodPost, host, "/login", false, url.Values{"token": {token}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /login expected 303, got %d (%s)", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == domain.SessionCookieName {
			return c
		}
	}
	t.Fatalf("missing session cookie on /login response")
	return nil
}
