package scheduler

import (
	"bytes"
	"context"
	"crypto/aes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/jm-automation/internal/api"
	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/pkg/crypto"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

func TestRefreshKeepsWorkingDomainUntilNewCandidatePassesProbe(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/check-route" {
			http.NotFound(w, r)
			return
		}
		writeDomainFixture(t, w, "working route")
	}))
	t.Cleanup(old.Close)

	var newRouteLive atomic.Bool
	var probes atomic.Int32
	var candidates []string
	for i := range 5 {
		candidate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case api.PathSetting:
				probes.Add(1)
				if i != 0 || !newRouteLive.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				writeSettingFixture(t, w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(candidate.Close)
		candidates = append(candidates, candidate.URL)
	}

	var primaryCalls, backupCalls atomic.Int32
	primaryMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(primaryMirror.Close)
	configJSON, err := json.Marshal(map[string][]string{"Server": candidates})
	if err != nil {
		t.Fatal(err)
	}
	configBody := encryptDomainFixture(t, configJSON, api.HostConfigSecret)
	backupMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		backupCalls.Add(1)
		writeDomainFixture(t, w, configBody)
	}))
	t.Cleanup(backupMirror.Close)
	replaceDomainSources(t, []string{primaryMirror.URL, backupMirror.URL}, candidates)

	s := &Scheduler{
		lifetime:        t.Context(),
		config:          &config.Config{Server: config.ServerConfig{Timeout: 2}},
		clientMap:       make(map[string]*client.Client),
		domains:         client.NewDomainPool([]string{old.URL}),
		resolveBaseURLs: api.Resolve,
	}
	t.Chdir(t.TempDir())
	c, err := s.getOrCreateClient("cached-account")
	if err != nil {
		t.Fatal(err)
	}
	if _, requestErr := c.Get(t.Context(), "/check-route", nil, acceptAny); requestErr != nil {
		t.Fatal(requestErr)
	}
	if runErr := s.RunOnce(t.Context()); runErr != nil {
		t.Fatal(runErr)
	}
	if primaryCalls.Load() != 1 || backupCalls.Load() != 1 || probes.Load() != int32(len(candidates)) {
		t.Fatalf("mirror requests = (%d, %d), probes = %d; want (1, 1), %d",
			primaryCalls.Load(), backupCalls.Load(), probes.Load(), len(candidates))
	}
	newClient, err := s.getOrCreateClient("new-account")
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []*client.Client{c, newClient} {
		if account.BaseURL() != old.URL {
			t.Fatalf("preferred URL after failed probes = %q, want %q", account.BaseURL(), old.URL)
		}
		resp, err := account.Get(t.Context(), "/check-route", nil, acceptAny)
		if err != nil || resp.StatusCode != http.StatusOK || string(resp.Body) != "working route" {
			t.Fatalf("request to previous route = %v, %v, want working route", resp, err)
		}
	}

	newRouteLive.Store(true)
	if runErr := s.RunOnce(t.Context()); runErr != nil {
		t.Fatal(runErr)
	}
	if probes.Load() != int32(len(candidates)+1) || c.BaseURL() != candidates[0] || newClient.BaseURL() != candidates[0] {
		t.Fatalf("successful refresh added %d probes and picked (%q, %q), want one probe and %q",
			probes.Load()-int32(len(candidates)), c.BaseURL(), newClient.BaseURL(), candidates[0])
	}
}

func TestRunOnceRecoversThroughUnverifiedRemoteDomain(t *testing.T) {
	plainText := respondWith(530, "error code: 1016")
	html := respondWith(http.StatusOK, "<html>expired</html>")
	badGateway := respondWith(http.StatusBadGateway, "bad gateway")
	missingData := respondWith(http.StatusOK, `{"code":200,"data":""}`)
	withoutCode := respondWith(http.StatusOK, `{"message":"parked"}`)

	type failure = func(*testing.T, http.ResponseWriter)
	for _, tc := range []struct {
		name        string
		expired     []failure // 每个旧域名失效后的响应
		isWithdrawn bool      // 旧域名不再出现在解析结果里，没处理过业务请求，刷新时就会移除
		hasSession  bool
	}{
		{name: "one domain with plain text", expired: []failure{plainText}},
		{name: "withdrawn domain with plain text", expired: []failure{plainText}, isWithdrawn: true},
		{name: "five domains with plain text", expired: []failure{plainText, plainText, plainText, plainText, plainText}},
		{name: "five domains with plain text and a stored session", expired: []failure{plainText, plainText, plainText, plainText, plainText}, hasSession: true},
		{name: "every kind of failure", expired: []failure{html, dropConnection, plainText, badGateway, missingData, withoutCode}},
		{name: "every kind of failure with a stored session", expired: []failure{html, dropConnection, plainText, badGateway, missingData, withoutCode}, hasSession: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hasExpired atomic.Bool
			var requests requestLog
			var oldURLs []string
			for i, fail := range tc.expired {
				oldURLs = append(oldURLs, requests.start(t, fmt.Sprintf("old-%d", i), func(w http.ResponseWriter, r *http.Request) {
					if hasExpired.Load() {
						fail(t, w)
						return
					}
					writeSettingFixture(t, w, r)
				}))
			}
			unverified := requests.start(t, "new", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == api.PathSetting {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				serveAccount(t, w, r)
			})
			mirror := newShortConnectionServer(t, func(w http.ResponseWriter, _ *http.Request) {
				servers := oldURLs
				if hasExpired.Load() {
					servers = []string{unverified}
				}
				configJSON, err := json.Marshal(map[string][]string{"Server": servers})
				if err != nil {
					t.Error(err)
				}
				writeDomainFixture(t, w, encryptDomainFixture(t, configJSON, api.HostConfigSecret))
			})
			builtin := oldURLs
			if tc.isWithdrawn {
				builtin = nil
			}
			replaceDomainSources(t, []string{mirror.URL}, builtin)
			chdirToSessionDir(t)

			synctest.Test(t, func(t *testing.T) {
				s, err := New(t.Context(), &config.Config{
					Server:    config.ServerConfig{Timeout: 2},
					Accounts:  enabledAccounts("tester"),
					Scheduler: config.SchedulerConfig{Timezone: "UTC"},
				})
				if err != nil {
					t.Fatal(err)
				}
				s.refreshBaseURLs(t.Context())
				if got := s.domains.Snapshot(); !slices.Equal(got, oldURLs) {
					t.Fatalf("domains before they expired = %q, want %q", got, oldURLs)
				}
				if tc.hasSession {
					c, err := s.getOrCreateClient("tester")
					if err != nil {
						t.Fatal(err)
					}
					c.SetJWTToken("tester")
					c.SetUserInfo("tester", "tester")
				}

				hasExpired.Store(true)
				if err := s.RunOnce(t.Context()); err != nil {
					t.Fatalf("run after the old domains expired: %v", err)
				}
			})

			first, rest := api.PathLogin, []string{api.PathDailyList, api.PathDailyChk}
			if tc.hasSession {
				first = api.PathFavorite
			}
			for i := range tc.expired {
				want := 1
				if tc.isWithdrawn {
					want = 0
				}
				if got := requests.count(fmt.Sprintf("old-%d", i), "tester", first); got != want {
					t.Errorf("%s requests to old-%d = %d, want %d", first, i, got, want)
				}
			}
			for _, path := range append(rest, first) {
				if got := requests.count("new", "tester", path); got != 1 {
					t.Errorf("%s requests to the new domain = %d, want 1", path, got)
				}
			}
		})
	}
}

func TestConcurrentAccountsSucceedWhenADomainFailsForOneOfThem(t *testing.T) {
	for _, tc := range []struct {
		name        string
		brokenPaths []string
		response    string
	}{
		{"every request", []string{api.PathLogin, api.PathDailyList, api.PathDailyChk}, `{"code":200,"data":""}`},
		{"login only", []string{api.PathLogin}, `{"code":200,"data":""}`},
		{"every request rejected", []string{api.PathLogin, api.PathDailyList, api.PathDailyChk}, `{"code":403,"errorMsg":"denied"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests requestLog
			// 三个账号都先请求 picky，其他账号的成功晚于 unlucky 在 picky 上的失败
			othersArrived, unluckyMovedOn := make(chan struct{}, 2), make(chan struct{}, 2)
			await := func(signal <-chan struct{}) {
				select {
				case <-signal:
				case <-time.After(time.Second):
					t.Error("accounts did not reach the expected domains")
				}
			}
			picky := requests.start(t, "picky", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case requestAccount(r) == "unlucky" && slices.Contains(tc.brokenPaths, r.URL.Path):
					writeDomainFixture(t, w, tc.response)
					return
				case requestAccount(r) != "unlucky" && r.URL.Path == api.PathLogin:
					othersArrived <- struct{}{}
					await(unluckyMovedOn)
				}
				serveAccount(t, w, r)
			})
			backup := requests.start(t, "backup", func(w http.ResponseWriter, r *http.Request) {
				if requestAccount(r) == "unlucky" && r.URL.Path == api.PathLogin {
					for range 2 {
						await(othersArrived)
						unluckyMovedOn <- struct{}{}
					}
				}
				serveAccount(t, w, r)
			})
			chdirToSessionDir(t)

			accounts := []string{"unlucky", "second", "third"}
			synctest.Test(t, func(t *testing.T) {
				s := newRefreshTestScheduler(t, picky, backup)
				s.config.Accounts = enabledAccounts(accounts...)
				if err := s.RunOnce(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
			for _, account := range accounts {
				for _, path := range []string{api.PathLogin, api.PathDailyList, api.PathDailyChk} {
					pickyRequests, backupRequests := requests.count("picky", account, path), requests.count("backup", account, path)
					if account == "unlucky" && slices.Contains(tc.brokenPaths, path) {
						if pickyRequests > 1 || backupRequests != 1 {
							t.Errorf("%s of %s: requests (picky, backup) = (%d, %d), want at most 1 and 1", path, account, pickyRequests, backupRequests)
						}
					} else if pickyRequests+backupRequests != 1 {
						t.Errorf("%s of %s was sent %d times, want once", path, account, pickyRequests+backupRequests)
					}
				}
			}
		})
	}
}

func TestSilentDomainStaysLastForEveryAccountAndRound(t *testing.T) {
	var requests requestLog
	silent := requests.start(t, "silent", func(w http.ResponseWriter, _ *http.Request) { dropConnection(t, w) })
	// broken 账号的登录在所有有应答的域名上都失败
	serve := func(w http.ResponseWriter, r *http.Request) {
		if requestAccount(r) == "broken" {
			respondWith(http.StatusInternalServerError, `{"code":500}`)(t, w)
			return
		}
		serveAccount(t, w, r)
	}
	candidates := []string{silent, requests.start(t, "b", serve), requests.start(t, "c", serve)}
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		s := newRefreshTestScheduler(t, candidates...)
		for i, round := range []struct {
			resolution api.Resolution
			accounts   []string
			wantSilent map[string]int
		}{
			{api.Resolution{BaseURLs: candidates}, []string{"first"}, map[string]int{"first": 1}},
			{api.Resolution{BaseURLs: candidates}, []string{"first", "second", "broken"}, map[string]int{"broken": 3}},
			{api.Resolution{BaseURLs: candidates, Remote: true}, []string{"first", "second", "third"}, nil},
			{api.Resolution{BaseURLs: []string{candidates[1], silent, candidates[2]}, Live: true}, []string{"first", "fourth"}, nil},
		} {
			requests.reset()
			s.config.Accounts = enabledAccounts(round.accounts...)
			s.resolveBaseURLs = func(context.Context, string) api.Resolution { return round.resolution }
			err := s.RunOnce(t.Context())
			if hasBroken := slices.Contains(round.accounts, "broken"); (err != nil) != hasBroken {
				t.Fatalf("round %d: error = %v, want failure = %v", i, err, hasBroken)
			}
			for _, account := range round.accounts {
				if got := requests.count("silent", account, ""); got != round.wantSilent[account] {
					t.Errorf("round %d: %s requested the silent domain %d times, want %d", i, account, got, round.wantSilent[account])
				}
			}
		}
	})
}

func TestProbedDomainWithBrokenBusinessIsTriedOncePerRound(t *testing.T) {
	var requests requestLog
	probed := requests.start(t, "probed", func(w http.ResponseWriter, _ *http.Request) {
		respondWith(530, "error code: 1016")(t, w)
	})
	silent := requests.start(t, "silent", func(w http.ResponseWriter, _ *http.Request) { dropConnection(t, w) })
	working := requests.start(t, "working", func(w http.ResponseWriter, r *http.Request) { serveAccount(t, w, r) })
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		s := newRefreshTestScheduler(t, probed, silent, working)
		s.config.Accounts = enabledAccounts("tester")
		live := api.Resolution{BaseURLs: []string{probed, silent, working}, Remote: true, Live: true}
		s.resolveBaseURLs = func(context.Context, string) api.Resolution { return live }
		for round, wantSilent := range []int{1, 0, 0} {
			requests.reset()
			if err := s.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			if gotProbed, gotSilent := requests.count("probed", "", ""), requests.count("silent", "", ""); gotProbed != 1 || gotSilent != wantSilent {
				t.Fatalf("round %d: requests (probed, silent) = (%d, %d), want (1, %d)", round, gotProbed, gotSilent, wantSilent)
			}
		}
	})
}

func TestDomainRejectingEverythingDoesNotBlockTheOthers(t *testing.T) {
	var requests requestLog
	rejecting := requests.start(t, "rejecting", func(w http.ResponseWriter, _ *http.Request) {
		respondWith(http.StatusOK, `{"code":403,"errorMsg":"domain disabled"}`)(t, w)
	})
	working := requests.start(t, "working", func(w http.ResponseWriter, r *http.Request) { serveAccount(t, w, r) })
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		s := newRefreshTestScheduler(t, rejecting, working)
		s.config.Accounts = enabledAccounts("tester")
		for round, wantRejected := range []int{1, 0} {
			requests.reset()
			if err := s.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := requests.count("rejecting", "tester", ""); got != wantRejected {
				t.Fatalf("round %d: requests to the rejecting domain = %d, want %d", round, got, wantRejected)
			}
		}
	})
}

func TestCheckInReachesTheWorkingDomainInAnyOrder(t *testing.T) {
	type respond = func(*testing.T, http.ResponseWriter, *http.Request)
	fixed := func(body string) respond {
		return func(t *testing.T, w http.ResponseWriter, _ *http.Request) { writeDomainFixture(t, w, body) }
	}
	encrypted := func(plaintext string) respond {
		return func(t *testing.T, w http.ResponseWriter, r *http.Request) {
			writeEncryptedDomainFixture(t, w, r, plaintext)
		}
	}
	for _, tc := range []struct {
		name    string
		checkIn respond // refusing 对签到的响应，其他请求正常
		others  respond // empty 对所有请求的响应
	}{
		{"error code and missing data", fixed(`{"code":403,"errorMsg":"check-in disabled"}`), fixed(`{"code":200,"data":""}`)},
		{"unsuccessful result and empty list", encrypted(`{"success":false,"message":"closed"}`), encrypted(`{"list":[]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests requestLog
			refusing := requests.start(t, "refusing", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == api.PathDailyChk {
					tc.checkIn(t, w, r)
					return
				}
				serveAccount(t, w, r)
			})
			empty := requests.start(t, "empty", func(w http.ResponseWriter, r *http.Request) { tc.others(t, w, r) })
			working := requests.start(t, "working", func(w http.ResponseWriter, r *http.Request) { serveAccount(t, w, r) })

			for _, order := range [][]string{
				{refusing, empty, working}, {refusing, working, empty}, {empty, refusing, working},
				{empty, working, refusing}, {working, refusing, empty}, {working, empty, refusing},
			} {
				chdirToSessionDir(t)
				synctest.Test(t, func(t *testing.T) {
					s := newRefreshTestScheduler(t, order...)
					s.config.Accounts = enabledAccounts("tester")
					for round := range 3 {
						requests.reset()
						if err := s.RunOnce(t.Context()); err != nil {
							t.Fatalf("order %q, round %d: %v", order, round, err)
						}
						if got := requests.count("working", "tester", api.PathDailyChk); got != 1 {
							t.Fatalf("order %q, round %d: check-ins at the working domain = %d, want 1", order, round, got)
						}
					}
				})
			}
		})
	}
}

func TestRefreshReordersDomainsForAllClients(t *testing.T) {
	type round struct {
		remote   bool
		live     bool // resolved 的第一个探活通过
		resolved []string
		want     []string
		servedBy string // 刷新后由这个域名处理一次请求，排在它前面的都失败
	}
	for _, tc := range []struct {
		name      string
		initial   []string
		confirmed string // 第一次刷新前已经处理过业务请求的域名
		rounds    []round
	}{
		{"unverified domains are appended", []string{"old", "backup"}, "", []round{
			{remote: true, resolved: []string{"new", "backup", "old"}, want: []string{"old", "backup", "new"}},
		}},
		{"withdrawn domains that never worked are dropped", []string{"old", "backup"}, "", []round{
			{remote: true, resolved: []string{"new"}, want: []string{"new"}},
		}},
		{"unverified domains do not accumulate", []string{"old"}, "old", []round{
			{remote: true, resolved: []string{"a"}, want: []string{"old", "a"}},
			{remote: true, resolved: []string{"b"}, want: []string{"old", "b"}},
			{remote: true, resolved: []string{"c", "d"}, want: []string{"old", "c", "d"}},
		}},
		{"withdrawn domain is dropped after another one works", []string{"old"}, "old", []round{
			{remote: true, resolved: []string{"a", "b"}, want: []string{"old", "a", "b"}, servedBy: "a"},
			{remote: true, resolved: []string{"a", "b"}, want: []string{"a", "b"}},
		}},
		{"business results survive unverified refreshes", []string{"old", "backup"}, "", []round{
			{remote: true, resolved: []string{"old", "backup"}, want: []string{"old", "backup"}, servedBy: "backup"},
			{remote: true, resolved: []string{"old", "backup", "new"}, want: []string{"backup", "old", "new"}},
			{resolved: []string{"old", "builtin"}, want: []string{"backup", "old", "new"}},
		}},
		{"live domain goes first and withdrawn ones are dropped", []string{"old", "backup"}, "", []round{
			{remote: true, live: true, resolved: []string{"new", "old"}, want: []string{"new", "old"}},
		}},
		{"live domain moves ahead of the business order", []string{"old", "backup", "a"}, "", []round{
			{remote: true, live: true, resolved: []string{"old", "backup", "a"}, want: []string{"old", "backup", "a"}, servedBy: "a"},
			{remote: true, live: true, resolved: []string{"backup", "a", "old"}, want: []string{"backup", "a", "old"}},
			{remote: true, live: true, resolved: []string{"old", "backup", "a"}, want: []string{"old", "backup", "a"}},
		}},
		{"live domain does not replace the working one until it works", []string{"old", "backup"}, "old", []round{
			{remote: true, live: true, resolved: []string{"new", "backup"}, want: []string{"new", "old", "backup"}},
			{remote: true, live: true, resolved: []string{"new", "backup"}, want: []string{"new", "old", "backup"}, servedBy: "new"},
			{remote: true, live: true, resolved: []string{"new", "backup"}, want: []string{"new", "backup"}},
		}},
		{"live domain without the remote configuration", []string{"old", "new"}, "", []round{
			{live: true, resolved: []string{"builtin", "old"}, want: []string{"builtin", "old", "new"}},
			{live: true, resolved: []string{"builtin", "old"}, want: []string{"builtin", "old", "new"}, servedBy: "builtin"},
			{remote: true, resolved: []string{"a"}, want: []string{"builtin", "a"}},
		}},
		{"empty list adopts built-in domains", nil, "", []round{
			{resolved: []string{"a", "b"}, want: []string{"a", "b"}},
		}},
		{"empty list adopts unverified domains", nil, "", []round{
			{remote: true, resolved: []string{"a", "b"}, want: []string{"a", "b"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			routes := newRouteFixture(t, "old", "backup", "new", "builtin", "a", "b", "c", "d")
			s := newRefreshTestScheduler(t, routes.urls(tc.initial...)...)
			existing, err := s.getOrCreateClient("existing")
			if err != nil {
				t.Fatal(err)
			}
			serveBy := func(name string) {
				t.Helper()
				if _, requestErr := existing.Get(t.Context(), "/"+name, nil, acceptRoute); requestErr != nil {
					t.Fatal(requestErr)
				}
			}
			if tc.confirmed != "" {
				serveBy(tc.confirmed)
			}
			for i, r := range tc.rounds {
				refreshWith(s, api.Resolution{
					BaseURLs: routes.urls(r.resolved...),
					Remote:   r.remote,
					Live:     r.live,
				})
				created, err := s.getOrCreateClient(fmt.Sprintf("created-%d", i))
				if err != nil {
					t.Fatal(err)
				}
				for name, c := range map[string]*client.Client{"existing": existing, "created": created} {
					if got := routes.attempts(t, c); !slices.Equal(got, r.want) {
						t.Fatalf("round %d: %s client tried %v, want %v", i, name, got, r.want)
					}
				}
				if r.servedBy != "" {
					serveBy(r.servedBy)
				}
			}
		})
	}
}

func TestRefreshLogsDistinguishResolutionOutcomes(t *testing.T) {
	const updated, unverified, unavailable = "候选已更新", "按远程配置增减候选", "沿用现有候选"
	readLog := captureLog(t, "info")

	s := newRefreshTestScheduler(t, "https://old.example.test")
	remote := api.Resolution{BaseURLs: []string{"https://new.example.test"}, Remote: true}
	degraded := api.Resolution{BaseURLs: []string{"https://builtin.example.test"}}
	live := api.Resolution{BaseURLs: []string{"https://live.example.test"}, Remote: true, Live: true}
	another := api.Resolution{BaseURLs: []string{"https://another.example.test", "https://live.example.test"}, Live: true}
	var logged int
	for _, step := range []struct {
		name       string
		resolution api.Resolution
		want       []string
	}{
		{"new unverified domain", remote, []string{updated, unverified}},
		{"same unverified domain", remote, []string{unverified}},
		{"nothing resolved", degraded, []string{unavailable}},
		{"new live domain", live, []string{updated}},
		{"same live domain", live, nil},
		{"another live domain", another, []string{updated}},
		{"only the order changes", api.Resolution{BaseURLs: []string{live.BaseURLs[0], another.BaseURLs[0]}, Live: true}, []string{updated}},
	} {
		refreshWith(s, step.resolution)
		content := readLog()
		output := content[logged:]
		logged = len(content)
		for _, message := range []string{updated, unverified, unavailable} {
			if strings.Contains(output, message) != slices.Contains(step.want, message) {
				t.Errorf("%s: log = %q, want only %q", step.name, output, step.want)
				break
			}
		}
	}
}

// chdirToSessionDir 切换到存放会话文件的临时目录
// Windows 偶尔会在所有会话写入结束后暂时报告目录非空，t.TempDir 不会重试这种错误
func chdirToSessionDir(t *testing.T) {
	t.Helper()
	dir, err := os.MkdirTemp("", "jm-scheduler-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		const windowsDirectoryNotEmpty = syscall.Errno(145)
		const attempts = 10
		for attempt := range attempts {
			removeErr := os.RemoveAll(dir)
			if removeErr == nil {
				return
			}
			if runtime.GOOS != "windows" || !errors.Is(removeErr, windowsDirectoryNotEmpty) || attempt == attempts-1 {
				t.Errorf("clean up session directory: %v", removeErr)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	t.Chdir(dir)
}

// captureLog 把 level 以上的日志写到临时文件，返回读取全部内容的函数
func captureLog(t *testing.T, level string) func() string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "test.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = logFile
	err = logger.Init(config.LogConfig{Level: level})
	os.Stdout = stdout
	t.Cleanup(func() {
		if initErr := logger.Init(config.LogConfig{Level: "error"}); initErr != nil {
			t.Error(initErr)
		}
		if closeErr := logFile.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return func() string {
		t.Helper()
		content, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
}

func newRefreshTestScheduler(t *testing.T, baseURLs ...string) *Scheduler {
	t.Helper()
	return &Scheduler{
		lifetime:  t.Context(),
		location:  time.UTC,
		now:       time.Now,
		config:    &config.Config{Server: config.ServerConfig{Timeout: 2}},
		clientMap: make(map[string]*client.Client),
		domains:   client.NewDomainPool(baseURLs),
	}
}

func refreshWith(s *Scheduler, resolution api.Resolution) {
	s.resolveBaseURLs = func(context.Context, string) api.Resolution { return resolution }
	s.refreshBaseURLs(s.lifetime)
}

func replaceDomainSources(t *testing.T, mirrors, builtin []string) {
	t.Helper()
	previousMirrors, previousBuiltin := api.HostConfigURLs, api.DomainAPIList
	api.HostConfigURLs, api.DomainAPIList = mirrors, builtin
	t.Cleanup(func() { api.HostConfigURLs, api.DomainAPIList = previousMirrors, previousBuiltin })
}

// newShortConnectionServer 在每次响应后断开连接
// 保持连接时客户端会一直等待网络读取，synctest 不会推进时间
func newShortConnectionServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.SetKeepAlivesEnabled(false)
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// requestLog 记录各个域名收到的请求，格式为“域名 账号 路径”
type requestLog struct {
	mu       sync.Mutex
	requests []string
}

func (l *requestLog) start(t *testing.T, name string, handler http.HandlerFunc) string {
	t.Helper()
	return newShortConnectionServer(t, func(w http.ResponseWriter, r *http.Request) {
		entry := fmt.Sprintf("%s %s %s", name, requestAccount(r), r.URL.Path)
		l.mu.Lock()
		l.requests = append(l.requests, entry)
		l.mu.Unlock()
		handler(w, r)
	}).URL
}

func (l *requestLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = nil
}

// count 返回匹配的请求数，account 和 path 为空表示不限
func (l *requestLog) count(name, account, path string) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	var count int
	for _, request := range l.requests {
		fields := strings.Split(request, " ")
		if fields[0] == name && (account == "" || fields[1] == account) && (path == "" || fields[2] == path) {
			count++
		}
	}
	return count
}

// requestAccount 登录请求看表单，其余请求看 serveAccount 下发的 JWT
func requestAccount(r *http.Request) string {
	if username := r.PostFormValue("username"); username != "" {
		return username
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// serveAccount 正常处理一个账号从登录到签到的请求
func serveAccount(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	switch r.URL.Path {
	case api.PathLogin:
		account := requestAccount(r)
		writeEncryptedDomainFixture(t, w, r, fmt.Sprintf(`{"uid":%q,"username":%q,"s":"avs","jwttoken":%q}`, account, account, account))
	case api.PathFavorite:
		writeEncryptedDomainFixture(t, w, r, `{"list":[]}`)
	case api.PathDailyList:
		writeEncryptedDomainFixture(t, w, r, `{"list":[{"id":"earlier-task"},{"id":"current-task"}]}`)
	case api.PathDailyChk:
		if got := r.PostFormValue("daily_id"); got != "current-task" {
			t.Errorf("daily_id = %q, want current-task", got)
		}
		writeEncryptedDomainFixture(t, w, r, `{"msg":"Jcoin:10 EXP:10"}`)
	default:
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func enabledAccounts(usernames ...string) []config.Account {
	accounts := make([]config.Account, 0, len(usernames))
	for _, username := range usernames {
		accounts = append(accounts, config.Account{Username: username, Password: "password", Enabled: true})
	}
	return accounts
}

func disabledAccount(username string) config.Account {
	return config.Account{Username: username, Password: "password"}
}

func respondWith(status int, body string) func(*testing.T, http.ResponseWriter) {
	return func(t *testing.T, w http.ResponseWriter) {
		t.Helper()
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(status)
		writeDomainFixture(t, w, body)
	}
}

// dropConnection 不返回响应，直接断开连接
func dropConnection(t *testing.T, w http.ResponseWriter) {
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

func acceptAny(*client.Response) error {
	return nil
}

// acceptRoute 只接受 routeFixture 的正常响应
func acceptRoute(resp *client.Response) error {
	if body := string(resp.Body); body != "ok" {
		return fmt.Errorf("unexpected body %q", body)
	}
	return nil
}

// routeFixture 的每个域名只对与自己同名的路径返回正常响应，其余路径返回 HTML
type routeFixture struct {
	servers map[string]string

	mu       sync.Mutex
	requests []string
}

func newRouteFixture(t *testing.T, names ...string) *routeFixture {
	t.Helper()
	f := &routeFixture{servers: make(map[string]string, len(names))}
	for _, name := range names {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.requests = append(f.requests, name)
			f.mu.Unlock()
			if r.URL.Path == "/"+name {
				writeDomainFixture(t, w, "ok")
				return
			}
			writeDomainFixture(t, w, "<html>unavailable</html>")
		}))
		t.Cleanup(server.Close)
		f.servers[name] = server.URL
	}
	return f
}

func (f *routeFixture) urls(names ...string) []string {
	urls := make([]string, 0, len(names))
	for _, name := range names {
		urls = append(urls, f.servers[name])
	}
	return urls
}

// attempts 返回一次请求在所有域名都返回无效响应时依次尝试的域名，这样的请求不改变顺序
func (f *routeFixture) attempts(t *testing.T, c *client.Client) []string {
	t.Helper()
	f.mu.Lock()
	f.requests = nil
	f.mu.Unlock()
	if _, err := c.Get(t.Context(), "/", nil, acceptRoute); err == nil {
		t.Fatal("request succeeded although every domain is unavailable")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func writeSettingFixture(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	ts := r.URL.Query().Get("t")
	data := encryptDomainFixture(t, []byte(`{"img_host":"https://img.example.test"}`), ts+crypto.AppDataSecret)
	if err := json.NewEncoder(w).Encode(api.EncryptedResponse{Code: api.CodeSuccess, Data: data}); err != nil {
		t.Errorf("write setting fixture: %v", err)
	}
}

func writeEncryptedDomainFixture(t *testing.T, w http.ResponseWriter, r *http.Request, plaintext string) {
	t.Helper()
	ts, _, ok := strings.Cut(r.Header.Get("tokenparam"), ",")
	if !ok {
		t.Error("request is missing tokenparam")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	data := encryptDomainFixture(t, []byte(plaintext), ts+crypto.AppDataSecret)
	writeDomainFixture(t, w, fmt.Sprintf(`{"code":200,"data":%q}`, data))
}

func encryptDomainFixture(t *testing.T, body []byte, secret string) string {
	t.Helper()
	block, err := aes.NewCipher([]byte(crypto.MD5Hex(secret)))
	if err != nil {
		t.Fatal(err)
	}
	padding := aes.BlockSize - len(body)%aes.BlockSize
	padded := append(append([]byte(nil), body...), bytes.Repeat([]byte{byte(padding)}, padding)...)
	for offset := 0; offset < len(padded); offset += aes.BlockSize {
		block.Encrypt(padded[offset:offset+aes.BlockSize], padded[offset:offset+aes.BlockSize])
	}
	return base64.StdEncoding.EncodeToString(padded)
}

func writeDomainFixture(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Errorf("write domain fixture: %v", err)
	}
}
