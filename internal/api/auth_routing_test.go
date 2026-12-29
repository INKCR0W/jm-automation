package api

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/logtest"
	"github.com/INKCR0W/jm-automation/pkg/crypto"
	fhttp "github.com/bogdanfinn/fhttp"
)

func TestLoginRoutesByConfirmedCachedSession(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string // 为空时返回能解密的会话数据
		jsonGateway bool
		usesCache   bool
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, body: `{"code":429}`},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"code":401}`},
		{name: "server error", status: http.StatusInternalServerError, body: `{"code":500}`},
		{name: "business rejection", status: http.StatusOK, body: `{"code":403,"errorMsg":"session expired"}`},
		{name: "damaged ciphertext", status: http.StatusOK, body: `{"code":200,"data":"bad!"}`},
		{name: "JSON gateway error followed by rate limit", status: http.StatusTooManyRequests, body: `{"code":429}`, jsonGateway: true},
		{name: "session data with HTTP error", status: http.StatusForbidden},
		{name: "cached session accepted", status: http.StatusOK, usesCache: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var primaryChecks, backupChecks, primaryLogins, backupLogins atomic.Int32
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == PathFavorite:
					primaryChecks.Add(1)
					if tc.jsonGateway {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusServiceUnavailable)
						writeRoutingResponse(t, w, `{"code":503}`)
						return
					}
					w.Header().Set("Content-Type", "text/html")
					w.WriteHeader(http.StatusBadGateway)
					writeRoutingResponse(t, w, "<html>temporary gateway error</html>")
				case r.Method == http.MethodPost && r.URL.Path == PathLogin:
					primaryLogins.Add(1)
					if err := r.ParseForm(); err != nil || r.Form.Get("username") != "test-user" ||
						r.Form.Get("password") != "test-password" || r.Form.Get("login_remember") != "on" {
						t.Error("credential request did not carry the expected form")
					}
					writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user","username":"test-user","s":"avs"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(primary.Close)
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == PathFavorite:
					backupChecks.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					if tc.body == "" {
						writeEncryptedRoutingResponse(t, w, r, `{"list":[]}`)
						return
					}
					writeRoutingResponse(t, w, tc.body)
				case r.Method == http.MethodPost && r.URL.Path == PathLogin:
					backupLogins.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					writeRoutingResponse(t, w, `{"code":503,"errorMsg":"backup login unavailable"}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(backup.Close)

			c := newRoutingTestClient(t, primary.URL, backup.URL)
			c.SetJWTToken("fixture-jwt")
			c.SetUserInfo("cached-user", "test-user")

			result, err := NewAuthAPI(c).Login(t.Context(), "test-user", "test-password")
			if err != nil {
				t.Fatalf("login failed (primary POSTs=%d, backup POSTs=%d): %v", primaryLogins.Load(), backupLogins.Load(), err)
			}
			wantUID, wantBaseURL, wantLogins := "fresh-user", primary.URL, int32(1)
			if tc.usesCache {
				wantUID, wantBaseURL, wantLogins = "cached-user", backup.URL, 0
			}
			if result.UID != wantUID || c.BaseURL() != wantBaseURL {
				t.Fatalf("login UID and preferred URL = %q, %q; want %q, %q", result.UID, c.BaseURL(), wantUID, wantBaseURL)
			}
			if primaryChecks.Load() != 1 || backupChecks.Load() != 1 || primaryLogins.Load() != wantLogins || backupLogins.Load() != 0 {
				t.Fatalf("GETs (primary, backup) = (%d, %d), POSTs = (%d, %d); want (1, 1), (%d, 0)",
					primaryChecks.Load(), backupChecks.Load(), primaryLogins.Load(), backupLogins.Load(), wantLogins)
			}
		})
	}
}

func TestUnusableSessionIsLoggedWithItsReason(t *testing.T) {
	readLog := logtest.Capture(t, "info")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathFavorite {
			writeRoutingResponse(t, w, `{"code":200,"data":""}`)
			return
		}
		writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user","username":"test-user","s":"avs"}`)
	}))
	t.Cleanup(srv.Close)

	c := newRoutingTestClient(t, srv.URL)
	c.SetJWTToken("fixture-jwt")
	c.SetUserInfo("cached-user", "test-user")
	if _, err := NewAuthAPI(c).Login(t.Context(), "test-user", "test-password"); err != nil {
		t.Fatal(err)
	}

	log := readLog()
	for line := range strings.Lines(log) {
		if strings.Contains(line, "已保存的登录状态无效") && strings.Contains(line, "缺少 data") {
			return
		}
	}
	t.Fatalf("log = %q, want the reason why the session was not used", log)
}

// 首选只坏 GET，备用只坏登录
func TestLoginSucceedsWhenEachDomainBreaksADifferentRequest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		isSilent    bool // 首选对 GET 直接断开连接
		hasRemember bool
		setsAVS     bool // 失败响应也下发 AVS
	}{
		{name: "JWT only"},
		{name: "session with remember", hasRemember: true},
		{name: "failed responses set AVS", setsAVS: true},
		{name: "session with remember and failed responses set AVS", hasRemember: true, setsAVS: true},
		{name: "preferred domain does not answer", isSilent: true, hasRemember: true, setsAVS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fail := func(w http.ResponseWriter, status int, body string) {
				if tc.setsAVS {
					http.SetCookie(w, &http.Cookie{Name: "AVS", Value: "anonymous", Path: "/"})
				}
				w.WriteHeader(status)
				writeRoutingResponse(t, w, body)
			}
			var requests requestRecorder
			primary := requests.start(t, "primary", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == PathLogin:
					writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user","username":"test-user","s":"avs"}`)
				case tc.isSilent:
					dropRoutingConnection(t, w)
				default:
					fail(w, http.StatusBadGateway, "bad gateway")
				}
			})
			backup := requests.start(t, "backup", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == PathLogin {
					fail(w, http.StatusServiceUnavailable, `{"code":503}`)
					return
				}
				fail(w, http.StatusUnauthorized, `{"code":401}`)
			})
			c := newRoutingTestClient(t, primary, backup)
			if tc.hasRemember {
				c.SetCookies([]*fhttp.Cookie{{Name: "remember", Value: "stored", Path: "/"}})
			}
			c.SetJWTToken("expired")
			c.SetUserInfo("cached-user", "test-user")

			result, err := NewAuthAPI(c).Login(t.Context(), "test-user", "test-password")
			if err != nil || result.UID != "fresh-user" {
				t.Fatalf("login = %+v, %v, want fresh-user", result, err)
			}
			want := []string{"primary /favorite", "backup /favorite", "primary /login"}
			if tc.isSilent {
				want = []string{"primary /favorite", "backup /favorite", "backup /login", "primary /login"}
			}
			requests.assert(t, want...)
		})
	}
}

func TestLoginMovesOnFromInvalidResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		plaintext string
	}{
		{name: "plain text error", status: 530, body: "error code: 1016"},
		{name: "missing data", status: http.StatusOK, body: `{"code":200,"data":""}`},
		{name: "unexpected plaintext", status: http.StatusOK, plaintext: `["not a login result"]`},
		{name: "null plaintext", status: http.StatusOK, plaintext: `null`},
		{name: "login data without uid", status: http.StatusOK, plaintext: `{"username":"other","s":"other-avs","jwttoken":"other-jwt","level":9}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests requestRecorder
			broken := requests.start(t, "broken", func(w http.ResponseWriter, r *http.Request) {
				if tc.plaintext != "" {
					writeEncryptedRoutingResponse(t, w, r, tc.plaintext)
					return
				}
				w.WriteHeader(tc.status)
				writeRoutingResponse(t, w, tc.body)
			})
			working := requests.start(t, "working", func(w http.ResponseWriter, r *http.Request) {
				writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user","s":"avs"}`)
			})
			c := newRoutingTestClient(t, broken, working)

			result, err := NewAuthAPI(c).Login(t.Context(), "test-user", "test-password")
			if err != nil {
				t.Fatal(err)
			}
			requests.assert(t, "broken /login", "working /login")
			if want := (LoginData{UID: "fresh-user", Username: "test-user", S: "avs"}); *result != want || c.GetJWTToken() != "" {
				t.Fatalf("login = %+v, JWT = %q, want only the accepted response: %+v", *result, c.GetJWTToken(), want)
			}
		})
	}
}

func TestAccountSucceedsAfterAnotherAccountRestoresItsBrokenDomain(t *testing.T) {
	var requests requestRecorder
	started, release := make(chan struct{}), make(chan struct{})
	picky := requests.start(t, "picky", func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("username") != "lucky" {
			writeRoutingResponse(t, w, `{"code":200,"data":""}`)
			return
		}
		close(started)
		<-release
		writeEncryptedRoutingResponse(t, w, r, `{"uid":"lucky","s":"avs"}`)
	})
	backup := requests.start(t, "backup", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathLogin {
			writeEncryptedRoutingResponse(t, w, r, `{"uid":"unlucky","s":"avs"}`)
			return
		}
		writeEncryptedRoutingResponse(t, w, r, `{"list":[{"id":"current-task"}]}`)
	})
	domains := client.NewDomainPool([]string{picky, backup})
	clients := make([]*client.Client, 2)
	for i := range clients {
		c, err := client.NewEphemeral(t.Context(), domains, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		clients[i] = c
	}

	luckyResult := make(chan error, 1)
	go func() {
		_, err := NewAuthAPI(clients[0]).Login(t.Context(), "lucky", "password")
		luckyResult <- err
	}()
	select {
	case <-started:
	case err := <-luckyResult:
		t.Fatalf("login ended before reaching the picky domain: %v", err)
	}
	_, unluckyErr := NewAuthAPI(clients[1]).Login(t.Context(), "unlucky", "password")
	// 迟到的成功把 picky 放回最前，unlucky 的下一个请求又会先打到它
	close(release)
	if err := errors.Join(unluckyErr, <-luckyResult); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCheckInAPI(clients[1], "unlucky", time.UTC).GetDailyList(t.Context(), 2026); err != nil {
		t.Fatal(err)
	}
	requests.assert(t, "picky /login", "picky /login", "backup /login", "picky "+PathDailyList, "backup "+PathDailyList)
}

func TestLoginSubmitsRejectedPasswordToTwoDomains(t *testing.T) {
	var requests requestRecorder
	reject := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		writeRoutingResponse(t, w, `{"code":401,"data":[],"errorMsg":"无效的用户名和/或密码!"}`)
	}
	first, second := requests.start(t, "first", reject), requests.start(t, "second", reject)
	untried := requests.start(t, "untried", func(w http.ResponseWriter, r *http.Request) {
		writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user"}`)
	})

	_, err := NewAuthAPI(newRoutingTestClient(t, first, second, untried)).Login(t.Context(), "test-user", "wrong-password")
	var rejection *client.RejectionError
	if !errors.As(err, &rejection) || rejection.Code != http.StatusUnauthorized || !strings.Contains(err.Error(), "无效的用户名和/或密码!") {
		t.Fatalf("login error = %v, want the upstream rejection", err)
	}
	requests.assert(t, "first /login", "second /login")
}

func TestSessionRejectedByTwoDomainsIsReplaced(t *testing.T) {
	var requests requestRecorder
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathLogin {
			writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		writeRoutingResponse(t, w, `{"code":401}`)
	}
	c := newRoutingTestClient(t, requests.start(t, "first", handler), requests.start(t, "second", handler), requests.start(t, "untried", handler))
	c.SetJWTToken("expired")
	c.SetUserInfo("cached-user", "test-user")

	result, err := NewAuthAPI(c).Login(t.Context(), "test-user", "test-password")
	if err != nil || result.UID != "fresh-user" {
		t.Fatalf("login = %+v, %v, want fresh-user", result, err)
	}
	requests.assert(t, "first /favorite", "second /favorite", "first /login")
}

func TestSessionRejectedByOneDomainIsReplaced(t *testing.T) {
	var requests requestRecorder
	expired := requests.start(t, "expired", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathLogin {
			writeEncryptedRoutingResponse(t, w, r, `{"uid":"fresh-user"}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		writeRoutingResponse(t, w, `{"code":401}`)
	})
	// 不检查登录状态，收藏夹总是可用，登录不可用
	careless := requests.start(t, "careless", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathLogin {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		writeEncryptedRoutingResponse(t, w, r, `{"list":[]}`)
	})
	c := newRoutingTestClient(t, expired, careless)
	c.SetJWTToken("expired")
	c.SetUserInfo("cached-user", "test-user")

	result, err := NewAuthAPI(c).Login(t.Context(), "test-user", "test-password")
	if err != nil || result.UID != "fresh-user" {
		t.Fatalf("login = %+v, %v, want fresh-user", result, err)
	}
	requests.assert(t, "expired /favorite", "careless /favorite", "careless /login", "expired /login")
}

func newRoutingTestClient(t *testing.T, baseURLs ...string) *client.Client {
	t.Helper()
	c, err := client.NewEphemeral(t.Context(), client.NewDomainPool(baseURLs), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// requestRecorder 按到达顺序记录各个域名收到的请求，格式为“域名 路径”
type requestRecorder struct {
	mu       sync.Mutex
	requests []string
}

func (r *requestRecorder) start(t *testing.T, name string, handler http.HandlerFunc) string {
	t.Helper()
	// 响应后立即断开，否则客户端会一直等待网络读取，synctest 不推进时间
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.requests = append(r.requests, name+" "+req.URL.Path)
		r.mu.Unlock()
		handler(w, req)
	}))
	server.Config.SetKeepAlivesEnabled(false)
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func (r *requestRecorder) assert(t *testing.T, want ...string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.requests, want) {
		t.Fatalf("requests = %q, want %q", r.requests, want)
	}
}

func dropRoutingConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Errorf("hijack connection: %v", err)
		return
	}
	if err := conn.Close(); err != nil {
		t.Errorf("drop connection: %v", err)
	}
}

func writeEncryptedRoutingResponse(t *testing.T, w http.ResponseWriter, r *http.Request, plaintext string) {
	t.Helper()
	ts, _, ok := strings.Cut(r.Header.Get("tokenparam"), ",")
	if !ok {
		t.Error("request is missing tokenparam")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	data := encryptECB(t, []byte(plaintext), []byte(crypto.MD5Hex(ts+crypto.AppDataSecret)))
	w.Header().Set("Content-Type", "application/json")
	writeRoutingResponse(t, w, fmt.Sprintf(`{"code":200,"data":%q}`, data))
}

func writeRoutingResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write fixture response: %v", err)
	}
}
