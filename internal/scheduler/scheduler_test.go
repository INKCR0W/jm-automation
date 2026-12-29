package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/jm-automation/internal/api"
	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

func TestGetOrCreateClientLoadsCookiesOfEveryCandidate(t *testing.T) {
	if err := logger.Init(config.LogConfig{Level: "error"}); err != nil {
		t.Fatalf("init logger failed: %v", err)
	}
	t.Cleanup(logger.Sync)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd failed: %v", err)
	}
	tmpDir := t.TempDir()
	if chdirErr := os.Chdir(tmpDir); chdirErr != nil {
		t.Fatalf("chdir temp dir failed: %v", chdirErr)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })

	cookieDir := filepath.Join(tmpDir, "data", "cookies")
	if mkdirErr := os.MkdirAll(cookieDir, 0755); mkdirErr != nil {
		t.Fatalf("create cookie dir failed: %v", mkdirErr)
	}
	session := client.SessionData{
		Cookies: []client.CookieData{
			{
				Name:    "remember",
				Value:   "fallback-token",
				Domain:  "fallback.example.test",
				Expires: time.Now().Add(time.Hour),
			},
		},
	}
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatalf("marshal session failed: %v", err)
	}
	if writeErr := os.WriteFile(filepath.Join(cookieDir, "tester_session.json"), data, 0600); writeErr != nil {
		t.Fatalf("write session file failed: %v", writeErr)
	}

	s := &Scheduler{
		lifetime: t.Context(),
		config: &config.Config{
			Server: config.ServerConfig{
				BaseURL: "https://primary.example.test",
				Timeout: 1,
			},
		},
		clientMap: make(map[string]*client.Client),
		domains: client.NewDomainPool([]string{
			"https://primary.example.test",
			"https://fallback.example.test",
		}),
	}

	c, err := s.getOrCreateClient("tester")
	if err != nil {
		t.Fatalf("get client failed: %v", err)
	}

	cookies := c.GetCookies()
	if len(cookies) != 1 {
		t.Fatalf("cookie count = %d, want 1", len(cookies))
	}
	if cookies[0].Name != "remember" || cookies[0].Value != "fallback-token" {
		t.Fatalf("cookie = %s=%s, want remember=fallback-token", cookies[0].Name, cookies[0].Value)
	}
}

func TestNewUsesConfiguredTimezoneAndFailsOnlyForInvalidConfig(t *testing.T) {
	// 已取消的 ctx 会让任何网络访问失败
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	replaceDomainSources(t, nil, nil)

	s, err := New(ctx, &config.Config{
		Server:    config.ServerConfig{BaseURL: "https://configured.example.test"},
		Scheduler: config.SchedulerConfig{Timezone: "Asia/Shanghai"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.domains.Snapshot(); len(got) != 0 {
		t.Fatalf("domains before the first run = %q, want none", got)
	}
	if got := s.currentTime(); got.Location().String() != "Asia/Shanghai" || time.Since(got).Abs() > time.Minute {
		t.Fatalf("current time = %v, want the actual time in Asia/Shanghai", got)
	}

	if _, err := New(t.Context(), &config.Config{Scheduler: config.SchedulerConfig{Timezone: "Nowhere/Unknown"}}); err == nil {
		t.Fatal("New accepted an unknown timezone")
	}
}

func TestFirstRunResolvesDomainsOnce(t *testing.T) {
	var requests requestLog
	domain := requests.start(t, "domain", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PathSetting {
			writeSettingFixture(t, w, r)
			return
		}
		serveAccount(t, w, r)
	})
	configJSON, err := json.Marshal(map[string][]string{"Server": {domain}})
	if err != nil {
		t.Fatal(err)
	}
	mirror := requests.start(t, "mirror", func(w http.ResponseWriter, _ *http.Request) {
		writeDomainFixture(t, w, encryptDomainFixture(t, configJSON, api.HostConfigSecret))
	})
	replaceDomainSources(t, []string{mirror}, nil)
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
		if mirrors, domains := requests.count("mirror", "", ""), requests.count("domain", "", ""); mirrors != 0 || domains != 0 {
			t.Fatalf("New sent (%d, %d) requests to (mirror, domain), want none", mirrors, domains)
		}
		if err := s.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	if mirrors, probes := requests.count("mirror", "", ""), requests.count("domain", "", api.PathSetting); mirrors != 1 || probes != 1 {
		t.Fatalf("first run sent (%d, %d) requests to (mirror, probe), want one each", mirrors, probes)
	}
}

func TestRunOnceFailsWhenNoDomainIsKnown(t *testing.T) {
	replaceDomainSources(t, nil, nil)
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
		if err := s.RunOnce(t.Context()); err == nil {
			t.Fatal("run succeeded without any API domain")
		}
	})
}

func TestGetRandomDelayUsesInjectedGenerator(t *testing.T) {
	randomDelay := 30
	var gotMaxMinutes int
	s := &Scheduler{
		config: &config.Config{
			Scheduler: config.SchedulerConfig{
				RandomDelay: &randomDelay,
			},
		},
		delayGenerator: func(maxMinutes int) time.Duration {
			gotMaxMinutes = maxMinutes
			return 7 * time.Minute
		},
	}

	got := s.getRandomDelay()
	if got != 7*time.Minute {
		t.Fatalf("delay = %v, want 7m", got)
	}
	if gotMaxMinutes != 30 {
		t.Fatalf("max minutes passed to generator = %d, want 30", gotMaxMinutes)
	}
}

func TestGetRandomDelayReturnsZeroWhenDisabled(t *testing.T) {
	tests := []struct {
		name        string
		randomDelay *int
	}{
		{name: "nil random delay"},
		{name: "zero random delay", randomDelay: intPtr(0)},
		{name: "negative random delay", randomDelay: intPtr(-1)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Scheduler{
				config: &config.Config{
					Scheduler: config.SchedulerConfig{
						RandomDelay: tt.randomDelay,
					},
				},
				delayGenerator: func(maxMinutes int) time.Duration {
					t.Fatalf("delay generator should not be called, got maxMinutes=%d", maxMinutes)
					return time.Minute
				},
			}

			if got := s.getRandomDelay(); got != 0 {
				t.Fatalf("delay = %v, want 0", got)
			}
		})
	}
}

func intPtr(value int) *int {
	return &value
}

func TestRefreshBaseURLsUpdatesExistingClients(t *testing.T) {
	s := &Scheduler{
		lifetime: t.Context(),
		config: &config.Config{
			Server: config.ServerConfig{BaseURL: "https://configured.example.net", Timeout: 5},
		},
		clientMap: make(map[string]*client.Client),
		domains:   client.NewDomainPool([]string{"https://stale.example.net"}),
		resolveBaseURLs: func(_ context.Context, configuredBaseURL string) api.Resolution {
			if configuredBaseURL != "https://configured.example.net" {
				t.Errorf("configuredBaseURL = %q, want the value from config", configuredBaseURL)
			}
			return api.Resolution{
				BaseURLs: []string{"https://fresh.example.net/", "https://backup.example.net"},
				Remote:   true,
				Live:     true,
			}
		},
	}

	t.Chdir(t.TempDir())
	c, err := s.getOrCreateClient("user")
	if err != nil {
		t.Fatalf("getOrCreateClient returned error: %v", err)
	}
	if got := c.BaseURL(); got != "https://stale.example.net" {
		t.Fatalf("client base URL = %q, want the stale one before refresh", got)
	}

	s.refreshBaseURLs(context.Background())

	if got := c.BaseURL(); got != "https://fresh.example.net" {
		t.Fatalf("client base URL = %q, want https://fresh.example.net", got)
	}
}

func TestRefreshBaseURLsKeepsPreviousWhenUnchanged(t *testing.T) {
	calls := 0
	s := &Scheduler{
		config:    &config.Config{Server: config.ServerConfig{Timeout: 5}},
		clientMap: make(map[string]*client.Client),
		domains:   client.NewDomainPool([]string{"https://a.example.net", "https://b.example.net"}),
		resolveBaseURLs: func(_ context.Context, _ string) api.Resolution {
			calls++
			return api.Resolution{
				BaseURLs: []string{"https://a.example.net", "https://b.example.net"},
				Remote:   true,
			}
		},
	}

	s.refreshBaseURLs(context.Background())

	if calls != 1 {
		t.Fatalf("resolve calls = %d, want 1", calls)
	}
	if got, want := s.domains.Snapshot(), []string{"https://a.example.net", "https://b.example.net"}; !slices.Equal(got, want) {
		t.Fatalf("domains = %v, want %v unchanged", got, want)
	}
}

func TestRefreshBaseURLsKeepsPreviousOnDegradedResolution(t *testing.T) {
	previous := []string{"https://resolved-a.example.net", "https://resolved-b.example.net"}
	s := &Scheduler{
		lifetime:  t.Context(),
		config:    &config.Config{Server: config.ServerConfig{Timeout: 5}},
		clientMap: make(map[string]*client.Client),
		domains:   client.NewDomainPool(previous),
		resolveBaseURLs: func(_ context.Context, _ string) api.Resolution {
			return api.Resolution{BaseURLs: []string{"https://builtin.example.net"}}
		},
	}

	t.Chdir(t.TempDir())
	c, err := s.getOrCreateClient("user")
	if err != nil {
		t.Fatalf("getOrCreateClient returned error: %v", err)
	}

	s.refreshBaseURLs(context.Background())

	if got := s.domains.Snapshot(); !slices.Equal(got, previous) {
		t.Fatalf("domains = %v, want %v unchanged", got, previous)
	}
	if got := c.BaseURL(); got != previous[0] {
		t.Fatalf("client base URL = %q, want %q", got, previous[0])
	}
}

func TestRefreshBaseURLsIgnoresCanceledResolution(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previous := []string{"https://a.example.net", "https://b.example.net"}
	s := &Scheduler{
		config:    &config.Config{},
		clientMap: make(map[string]*client.Client),
		domains:   client.NewDomainPool(previous),
		resolveBaseURLs: func(context.Context, string) api.Resolution {
			cancel()
			return api.Resolution{BaseURLs: []string{previous[1]}, Remote: true}
		},
	}

	s.refreshBaseURLs(ctx)

	if got := s.domains.Snapshot(); !slices.Equal(got, previous) {
		t.Fatalf("domains = %v, want %v unchanged", got, previous)
	}
}

func TestRefreshBaseURLsIsNoOpWithoutResolver(t *testing.T) {
	s := &Scheduler{
		config:    &config.Config{Server: config.ServerConfig{Timeout: 5}},
		clientMap: make(map[string]*client.Client),
		domains:   client.NewDomainPool([]string{"https://a.example.net"}),
	}

	s.refreshBaseURLs(context.Background())

	if got := s.domains.Snapshot(); len(got) != 1 || got[0] != "https://a.example.net" {
		t.Fatalf("domains = %v, want unchanged", got)
	}
}

func TestStopCancelsScheduledDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		delayStarted := make(chan struct{}, 1)
		s := &Scheduler{
			now:      time.Now,
			location: time.UTC,
			config: &config.Config{Scheduler: config.SchedulerConfig{
				Cron:        "@every 1s",
				RandomDelay: intPtr(1),
			}},
			delayGenerator: func(int) time.Duration {
				delayStarted <- struct{}{}
				return time.Minute
			},
			resolveBaseURLs: func(context.Context, string) api.Resolution {
				t.Error("resolver ran after the scheduler context was canceled")
				return api.Resolution{}
			},
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		<-delayStarted
		synctest.Wait()

		start := time.Now()
		cancel()
		s.Stop()
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("stop waited %v for a canceled job", elapsed)
		}
	})
}

func TestStopWaitsForActiveJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		jobStarted := make(chan struct{})
		jobCanceled := make(chan error, 1)
		jobCanFinish := make(chan struct{})
		s := &Scheduler{
			now:      time.Now,
			location: time.UTC,
			config:   &config.Config{Scheduler: config.SchedulerConfig{Cron: "@every 1s"}},
			resolveBaseURLs: func(ctx context.Context, _ string) api.Resolution {
				close(jobStarted)
				<-ctx.Done()
				jobCanceled <- ctx.Err()
				<-jobCanFinish
				return api.Resolution{}
			},
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		<-jobStarted

		cancel()
		stopped := make(chan struct{})
		go func() {
			s.Stop()
			close(stopped)
		}()
		if err := <-jobCanceled; !errors.Is(err, context.Canceled) {
			t.Errorf("job cancellation = %v, want context.Canceled", err)
		}
		synctest.Wait()
		select {
		case <-stopped:
			t.Error("stop returned before the active job finished")
		default:
		}

		close(jobCanFinish)
		<-stopped
	})
}

func TestScheduledJobsDoNotOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		jobStarted := make(chan struct{}, 2)
		jobCanFinish := make(chan struct{})
		s := &Scheduler{
			now:      time.Now,
			location: time.UTC,
			config:   &config.Config{Scheduler: config.SchedulerConfig{Cron: "@every 1s"}},
			domains:  client.NewDomainPool(nil),
			resolveBaseURLs: func(context.Context, string) api.Resolution {
				jobStarted <- struct{}{}
				<-jobCanFinish
				return api.Resolution{}
			},
		}
		if err := s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		<-jobStarted
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-jobStarted:
			t.Error("second job started while the first was running")
		default:
		}

		close(jobCanFinish)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-jobStarted:
		default:
			t.Error("no job started after the first job finished")
		}

		cancel()
		s.Stop()
	})
}
