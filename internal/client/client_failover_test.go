package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

const (
	testTimestamp = 1700000000000
	validBody     = `{"code":200,"data":"v/zG8lNkC6aoh7xSpHFhvw=="}` // 用 testTimestamp 加密的 {}
)

func TestInvalidResponsesMoveOnToTheNextDomain(t *testing.T) {
	domains := newTestDomains(t)
	valid := domains.start("valid", respond(http.StatusOK, "application/json", validBody))

	brokenHandlers := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"plain text", respond(530, "text/plain", "error code: 1016")},
		{"HTML", respond(http.StatusOK, "text/html", "<html>expired</html>")},
		{"HTML with BOM", respond(http.StatusOK, "text/plain", "\ufeff<html>blocked</html>")},
		{"empty body", respond(http.StatusOK, "text/plain", "")},
		{"dropped connection", dropConnection(t)},
		{"interrupted body", interruptBody(t)},
		{"bad gateway", respond(http.StatusBadGateway, "text/plain", "bad gateway")},
		{"error code with HTTP 500", respond(http.StatusInternalServerError, "application/json", `{"code":500}`)},
		{"error code with HTTP 503", respond(http.StatusServiceUnavailable, "application/json", `{"code":403}`)},
		{"success code without data", respond(http.StatusOK, "application/json", `{"code":200,"data":""}`)},
		{"JSON without code", respond(http.StatusOK, "application/json", `{"message":"parked"}`)},
		{"JSON with null code", respond(http.StatusOK, "application/json", `{"code":null}`)},
		{"damaged data", respond(http.StatusOK, "application/json", `{"code":200,"data":"bad!"}`)},
	}
	var brokenNames, brokenURLs []string
	for _, broken := range brokenHandlers {
		brokenNames = append(brokenNames, broken.name)
		brokenURLs = append(brokenURLs, domains.start(broken.name, broken.handler))
	}

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		for i, name := range brokenNames {
			t.Run(method+" "+name, func(t *testing.T) {
				c := newFailoverTestClient(t, brokenURLs[i], valid)
				if err := sendTestRequest(t.Context(), c, method, "/"); err != nil {
					t.Fatal(err)
				}
				domains.assertRequests(t, name, "valid")
				if got, want := c.domains.Snapshot(), []string{valid, brokenURLs[i]}; !slices.Equal(got, want) {
					t.Fatalf("order after the request = %q, want %q", got, want)
				}
			})
		}
		t.Run(method+" with every kind of failure in front", func(t *testing.T) {
			c := newFailoverTestClient(t, append(slices.Clone(brokenURLs), valid)...)
			if err := sendTestRequest(t.Context(), c, method, "/"); err != nil {
				t.Fatal(err)
			}
			domains.assertRequests(t, append(slices.Clone(brokenNames), "valid")...)
			if got := c.BaseURL(); got != valid {
				t.Fatalf("first domain = %s, want the valid one %s", got, valid)
			}
		})
	}
}

func TestValidJSONIsAcceptedWhateverItsContentType(t *testing.T) {
	domains := newTestDomains(t)
	first := domains.start("first", respond(http.StatusOK, "text/html", validBody))
	second := domains.start("second", respond(http.StatusOK, "application/json", validBody))
	if err := sendTestRequest(t.Context(), newFailoverTestClient(t, first, second), http.MethodPost, "/"); err != nil {
		t.Fatal(err)
	}
	domains.assertRequests(t, "first")
}

func TestRejectionNeedsTwoDomains(t *testing.T) {
	invalid := respond(530, "text/plain", "error code: 1016")
	accepting := respond(http.StatusOK, "application/json", validBody)
	denied := respond(http.StatusOK, "application/json", `{"code":403,"errorMsg":"denied"}`)
	wrongPassword := respond(http.StatusUnauthorized, "application/json", `{"code":401,"data":[],"errorMsg":"wrong password"}`)
	limited := respond(http.StatusTooManyRequests, "application/json", `{"code":429}`)

	for _, tc := range []struct {
		name         string
		handlers     []http.HandlerFunc
		wantRequests []string
		want         *RejectionError // 两个域名都拒绝时返回的拒绝
		wantText     []string        // 没有成功、也没有两个域名拒绝时，错误里要有的内容
		rejecting    string          // 这时唯一拒绝的域名
	}{
		{"one domain rejects", []http.HandlerFunc{denied, invalid, accepting}, []string{"0", "1", "2"}, nil, nil, ""},
		{"two domains reject", []http.HandlerFunc{invalid, denied, invalid, wrongPassword, accepting}, []string{"0", "1", "2", "3"},
			&RejectionError{http.StatusUnauthorized, 401, "wrong password"}, nil, ""},
		{"the others are unusable", []http.HandlerFunc{limited, invalid, invalid}, []string{"0", "1", "2"}, nil, []string{"code=429", "status=530"}, "0"},
		{"the last one rejects", []http.HandlerFunc{invalid, denied}, []string{"0", "1"}, nil, []string{"code=403", "denied"}, "1"},
		{"only one domain", []http.HandlerFunc{denied}, []string{"0"}, nil, []string{"code=403", "denied"}, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			domains := newTestDomains(t)
			var baseURLs []string
			for i, handler := range tc.handlers {
				baseURLs = append(baseURLs, domains.start(strconv.Itoa(i), handler))
			}
			c := newFailoverTestClient(t, baseURLs...)

			err := sendTestRequest(t.Context(), c, http.MethodPost, "/login")
			domains.assertRequests(t, tc.wantRequests...)
			var rejection *RejectionError
			if tc.wantText != nil {
				if err == nil || errors.As(err, &rejection) {
					t.Fatalf("error = %v, want a failure that is not the answer of the upstream", err)
				}
				// 唯一拒绝的域名和最后失败的域名都要写明
				for _, text := range append(tc.wantText, baseURLs[slices.Index(tc.wantRequests, tc.rejecting)], baseURLs[len(baseURLs)-1]) {
					if !strings.Contains(err.Error(), text) {
						t.Errorf("error = %v, want %q", err, text)
					}
				}
				return
			}
			if tc.want == nil {
				if err != nil || c.BaseURL() != baseURLs[len(tc.wantRequests)-1] {
					t.Fatalf("error = %v, preferred domain = %s, want the accepting domain", err, c.BaseURL())
				}
				return
			}
			if !errors.As(err, &rejection) || *rejection != *tc.want || !strings.Contains(err.Error(), "http://") {
				t.Fatalf("error = %v, want rejection %+v with its domain", err, *tc.want)
			}
			if got := c.domains.Snapshot(); !slices.Equal(got, baseURLs) {
				t.Fatalf("order after the rejection = %q, want %q", got, baseURLs)
			}
		})
	}
}

func TestRequestExplainsWhyEveryDomainFailed(t *testing.T) {
	domains := newTestDomains(t)
	silent := domains.start("silent", dropConnection(t))
	html := domains.start("html", respond(http.StatusOK, "text/html", "<html>expired</html>"))
	failing := domains.start("failing", respond(http.StatusInternalServerError, "application/json", `{"code":500,"errorMsg":"maintenance"}`))
	c := newFailoverTestClient(t, silent, html, failing)

	err := sendTestRequest(t.Context(), c, http.MethodPost, "/")
	if err == nil {
		t.Fatal("request succeeded without a valid response")
	}
	for _, want := range []string{"3 个 API 域名", failing, "status=500", "maintenance"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to mention %q", err, want)
		}
	}
	var rejection *RejectionError
	if errors.As(err, &rejection) {
		t.Errorf("error %q is a rejection although the server answered with HTTP 500", err)
	}
	domains.assertRequests(t, "silent", "html", "failing")
	if got, want := c.domains.Snapshot(), []string{html, failing, silent}; !slices.Equal(got, want) {
		t.Fatalf("order = %q, want only the silent domain moved to the end: %q", got, want)
	}
}

func TestSilentDomainIsTriedOnlyAfterTheOthersFail(t *testing.T) {
	domains := newTestDomains(t)
	// 路径里列出的域名返回无效响应，其余返回有效响应
	answer := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, name) {
				respond(http.StatusOK, "text/plain", "unavailable")(w, r)
				return
			}
			respond(http.StatusOK, "application/json", validBody)(w, r)
		}
	}
	silent := domains.start("silent", dropConnection(t))
	b, c := domains.start("b", answer("b")), domains.start("c", answer("c"))
	requester := newFailoverTestClient(t, silent, b, c)

	for _, step := range []struct {
		path  string
		fails bool
		want  []string
	}{
		{path: "/", want: []string{"silent", "b"}},
		{path: "/b", want: []string{"b", "c"}},
		{path: "/c", want: []string{"c", "b"}},
		{path: "/b/c", fails: true, want: []string{"b", "c", "silent"}},
		{path: "/", want: []string{"b"}},
	} {
		if err := sendTestRequest(t.Context(), requester, http.MethodGet, step.path); (err != nil) != step.fails {
			t.Fatalf("%s: error = %v, want failure = %v", step.path, err, step.fails)
		}
		domains.assertRequests(t, step.want...)
	}
}

func TestTimedOutDomainIsAwaitedOnceByAllClients(t *testing.T) {
	domains := newTestDomains(t)
	stalled := domains.start("stalled", domains.stall)
	backup := domains.start("backup", respond(http.StatusOK, "application/json", validBody))

	pool := NewDomainPool([]string{stalled, backup})
	for range 2 {
		c, err := NewEphemeral(t.Context(), pool, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := sendTestRequest(t.Context(), c, http.MethodPost, "/"); err != nil {
				t.Fatal(err)
			}
		}
	}
	domains.assertRequests(t, "stalled", "backup", "backup", "backup", "backup")
}

// endingContext 被取消后报告 err，不用真实等待就能模拟整轮超时
type endingContext struct {
	context.Context
	err error
}

func (c endingContext) Err() error {
	if c.Context.Err() == nil {
		return nil
	}
	return c.err
}

func TestEndedContextStopsTheRequestAndKeepsTheOrder(t *testing.T) {
	invalid := respond(http.StatusOK, "text/plain", "unavailable")
	for _, tc := range []struct {
		name string
		// 第二个域名的行为，cancel 结束请求的 context
		handler func(domains *testDomains, cancel context.CancelFunc) http.HandlerFunc
		check   func(cancel context.CancelFunc) error
		wantErr error
	}{
		{
			name: "canceled before the response",
			handler: func(domains *testDomains, cancel context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					cancel()
					domains.stall(w, r)
				}
			},
			wantErr: context.Canceled,
		},
		{
			name: "canceled while reading the body",
			handler: func(domains *testDomains, cancel context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, `{"code":`)
					_ = http.NewResponseController(w).Flush()
					cancel()
					domains.stall(w, r)
				}
			},
			wantErr: context.Canceled,
		},
		{
			name: "canceled while an accepted response is checked",
			handler: func(*testDomains, context.CancelFunc) http.HandlerFunc {
				return respond(http.StatusOK, "application/json", validBody)
			},
			check: func(cancel context.CancelFunc) error {
				cancel()
				return nil
			},
			wantErr: context.Canceled,
		},
		{
			name: "deadline of the whole run",
			handler: func(domains *testDomains, expire context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					expire()
					domains.stall(w, r)
				}
			},
			wantErr: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := endingContext{parent, tc.wantErr}

			domains := newTestDomains(t)
			first := domains.start("first", invalid)
			interrupted := domains.start("interrupted", tc.handler(domains, cancel))
			baseURLs := []string{first, interrupted, domains.start("untried", invalid)}
			c := newFailoverTestClient(t, baseURLs...)

			resp, err := c.Get(ctx, "/", nil, func(resp *Response) error {
				if string(resp.Body) == "unavailable" {
					return errors.New("invalid response")
				}
				return tc.check(cancel)
			})
			if !errors.Is(err, tc.wantErr) || resp != nil {
				t.Fatalf("result = %v, %v, want %v", resp, err, tc.wantErr)
			}
			domains.assertRequests(t, "first", "interrupted")
			if got := c.domains.Snapshot(); !slices.Equal(got, baseURLs) {
				t.Fatalf("order = %q, want unchanged %q", got, baseURLs)
			}

			if _, err := c.Get(ctx, "/", nil, acceptAny); !errors.Is(err, tc.wantErr) {
				t.Fatalf("request with an ended context = %v, want %v", err, tc.wantErr)
			}
			domains.assertRequests(t)
		})
	}
}

func TestInterruptedOutageKeepsTheOnlyWorkingDomain(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	domains := newTestDomains(t)
	var isOffline atomic.Bool
	working := domains.start("working", func(w http.ResponseWriter, r *http.Request) {
		if isOffline.Load() {
			dropConnection(t)(w, r)
			return
		}
		respond(http.StatusOK, "application/json", validBody)(w, r)
	})
	broken := domains.start("broken", func(w http.ResponseWriter, r *http.Request) {
		if isOffline.Load() {
			cancel()
			domains.stall(w, r)
			return
		}
		respond(530, "text/plain", "error code: 1016")(w, r)
	})
	c := newFailoverTestClient(t, working, broken)
	if err := sendTestRequest(t.Context(), c, http.MethodPost, "/"); err != nil {
		t.Fatal(err)
	}

	isOffline.Store(true)
	if err := sendTestRequest(ctx, c, http.MethodPost, "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("request during the outage = %v, want %v", err, context.Canceled)
	}
	isOffline.Store(false)

	domains.reset()
	c.domains.Merge([]string{broken})
	if err := sendTestRequest(t.Context(), c, http.MethodPost, "/"); err != nil {
		t.Fatalf("request after the outage: %v", err)
	}
	domains.assertRequests(t, "broken", "working")
}

func TestLateResultsCannotRestoreARemovedDomain(t *testing.T) {
	for _, tc := range []struct {
		name string
		late http.HandlerFunc
		want []string
	}{
		{"late success", respond(http.StatusOK, "application/json", validBody), []string{"removed"}},
		{"late failure", dropConnection(t), []string{"removed", "current"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			domains := newTestDomains(t)
			started, release := make(chan struct{}), make(chan struct{})
			removed := domains.start("removed", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/late" {
					respond(530, "text/plain", "error code: 1016")(w, r)
					return
				}
				close(started)
				<-release
				tc.late(w, r)
			})
			current := domains.start("current", respond(http.StatusOK, "application/json", validBody))
			c := newFailoverTestClient(t, removed, current)

			result := make(chan error, 1)
			go func() { result <- sendTestRequest(t.Context(), c, http.MethodPost, "/late") }()
			select {
			case <-started:
			case err := <-result:
				t.Fatalf("late request ended before reaching the domain: %v", err)
			}
			requestErr := sendTestRequest(t.Context(), c, http.MethodPost, "/")
			c.domains.Merge([]string{current})
			close(release)
			if err := errors.Join(requestErr, <-result); err != nil {
				t.Fatal(err)
			}

			domains.reset()
			if err := sendTestRequest(t.Context(), c, http.MethodPost, "/"); err != nil {
				t.Fatal(err)
			}
			domains.assertRequests(t, "current")
			if got, want := c.domains.Snapshot(), []string{current}; !slices.Equal(got, want) {
				t.Fatalf("domains = %q, want %q", got, want)
			}
		})
	}
}

func TestRequestWithoutDomainsFailsUntilThePoolIsFilled(t *testing.T) {
	domains := newTestDomains(t)
	c := newFailoverTestClient(t)
	if err := sendTestRequest(t.Context(), c, http.MethodGet, "/"); err == nil {
		t.Fatal("request succeeded without any domain")
	}
	c.domains.Merge([]string{domains.start("filled", respond(http.StatusOK, "application/json", validBody))})
	if err := sendTestRequest(t.Context(), c, http.MethodGet, "/"); err != nil {
		t.Fatal(err)
	}
	domains.assertRequests(t, "filled")
}

func TestEveryDomainSwitchIsLoggedWithItsReason(t *testing.T) {
	log := captureInfoLog(t)
	domains := newTestDomains(t)
	silent := domains.start("silent", dropConnection(t))
	html := domains.start("html", respond(http.StatusOK, "text/html", "<html>blocked</html>"))
	failing := domains.start("failing", respond(http.StatusInternalServerError, "application/json", `{"code":500,"errorMsg":"maintenance"}`))
	c := newFailoverTestClient(t, silent, html, failing)

	for _, want := range [][]string{
		{silent + " EOF", html + " HTML"},
		// 顺序没有再变化，仍要记录换了哪些域名
		{html + " HTML", failing + " maintenance"},
	} {
		if err := sendTestRequest(t.Context(), c, http.MethodPost, "/"); err == nil {
			t.Fatal("request succeeded without a valid response")
		}
		lines := strings.Split(strings.TrimSpace(log()), "\n")
		if len(lines) != len(want) {
			t.Fatalf("log = %q, want %d entries", lines, len(want))
		}
		for i, line := range lines {
			baseURL, reason, _ := strings.Cut(want[i], " ")
			if !strings.Contains(line, `"base_url": "`+baseURL+`"`) || !strings.Contains(line, reason) {
				t.Errorf("log entry = %q, want domain %s and reason %q", line, baseURL, reason)
			}
		}
	}
}

// testDomains 启动一组本地域名，按到达顺序记录收到请求的域名
type testDomains struct {
	t        *testing.T
	finished chan struct{}
	finish   func()

	mu       sync.Mutex
	requests []string
}

func newTestDomains(t *testing.T) *testDomains {
	finished := make(chan struct{})
	return &testDomains{t: t, finished: finished, finish: sync.OnceFunc(func() { close(finished) })}
}

func (d *testDomains) start(name string, handler http.HandlerFunc) string {
	d.t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.requests = append(d.requests, name)
		d.mu.Unlock()
		handler(w, r)
	}))
	d.t.Cleanup(server.Close)
	// 关闭服务器会等待未完成的请求，要先放行 stall
	d.t.Cleanup(d.finish)
	return server.URL
}

// stall 不再返回任何内容，直到测试结束
func (d *testDomains) stall(http.ResponseWriter, *http.Request) {
	<-d.finished
}

func (d *testDomains) reset() []string {
	d.mu.Lock()
	defer d.mu.Unlock()

	requests := d.requests
	d.requests = nil
	return requests
}

// assertRequests 检查上次检查之后依次收到请求的域名
func (d *testDomains) assertRequests(t *testing.T, want ...string) {
	t.Helper()
	if got := d.reset(); !slices.Equal(got, want) {
		t.Fatalf("requested domains = %q, want %q", got, want)
	}
}

func respond(status int, contentType, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func dropConnection(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack connection: %v", err)
			return
		}
		_ = conn.Close()
	}
}

func interruptBody(t *testing.T) http.HandlerFunc {
	drop := dropConnection(t)
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"code":200`)
		_ = http.NewResponseController(w).Flush()
		drop(w, r)
	}
}

func newFailoverTestClient(t *testing.T, baseURLs ...string) *Client {
	t.Helper()
	c, err := NewEphemeral(t.Context(), NewDomainPool(baseURLs), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// sendTestRequest 发送带 token 的请求，能解密的响应才算有效
func sendTestRequest(ctx context.Context, c *Client, method, path string) error {
	check := func(resp *Response) error {
		_, err := c.DecryptResponse(resp, testTimestamp)
		return err
	}
	var err error
	if method == http.MethodGet {
		_, err = c.GetWithToken(ctx, path, testTimestamp, "2.0.20", check)
	} else {
		_, err = c.PostFormWithToken(ctx, path, map[string]string{"key": "value"}, testTimestamp, "2.0.20", check)
	}
	return err
}

func acceptAny(*Response) error {
	return nil
}

// captureInfoLog 把全局日志改写到临时文件，返回读取新增内容的函数
func captureInfoLog(t *testing.T) func() string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "client.log"))
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = file
	err = logger.Init(config.LogConfig{Level: "info"})
	os.Stdout = stdout
	t.Cleanup(func() {
		if initErr := logger.Init(config.LogConfig{Level: "error"}); initErr != nil {
			t.Error(initErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var consumed int
	return func() string {
		content, err := os.ReadFile(file.Name())
		if err != nil {
			t.Fatal(err)
		}
		added := string(content[consumed:])
		consumed = len(content)
		return added
	}
}
