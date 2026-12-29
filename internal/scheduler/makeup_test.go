package scheduler

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/jm-automation/internal/api"
	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/logtest"
)

const givenUp = "不再补跑"

func TestMakeUpSchedule(t *testing.T) {
	const daily = "0 0 9 * * *"
	type clockJump struct{ at, to string }
	for _, tc := range []struct {
		name         string
		expression   string
		timezone     string         // 默认 UTC
		failedRounds map[string]int // 账号在前几轮失败
		slowRound    int            // 这一轮刷新域名花 5 分钟
		randomDelay  time.Duration  // 每次触发后的随机延迟
		jump         clockJump
		until        string
		want         []string // 每轮的开始时间（UTC）和执行的账号
		wantLogged   []string
		wantGivenUp  int
	}{
		{
			name:         "only failed accounts until all succeed",
			expression:   daily,
			failedRounds: map[string]int{"b": 1, "c": 2},
			until:        "01-02 12:00",
			want:         []string{"01-01 09:00 a b c", "01-01 09:30 b c", "01-01 10:00 c", "01-02 09:00 a b c"},
		},
		{
			name:       "nothing failed",
			expression: daily,
			until:      "01-01 23:00",
			want:       []string{"01-01 09:00 a b c"},
		},
		{
			name:         "stops after three attempts",
			expression:   daily,
			failedRounds: map[string]int{"b": 2, "c": 4},
			until:        "01-02 12:00",
			want:         []string{"01-01 09:00 a b c", "01-01 09:30 b c", "01-01 10:00 b c", "01-01 10:30 c", "01-02 09:00 a b c"},
			wantLogged: []string{
				`开始补跑	{"attempt": 1, "max_attempts": 3, "accounts": 2}`,
				`开始补跑	{"attempt": 2, "max_attempts": 3, "accounts": 2}`,
				`开始补跑	{"attempt": 3, "max_attempts": 3, "accounts": 1}`,
				`不再补跑	{"usernames": ["c"]}`,
			},
			wantGivenUp: 1,
		},
		{
			name:         "stops on the next day",
			expression:   "0 0 23 * * *",
			failedRounds: map[string]int{"c": 2},
			until:        "01-02 23:10",
			want:         []string{"01-01 23:00 a b c", "01-01 23:30 c", "01-02 23:00 a b c"},
			wantGivenUp:  1,
		},
		{
			name:         "next day in the configured timezone",
			expression:   "0 45 23 * * *",
			timezone:     "Asia/Shanghai",
			failedRounds: map[string]int{"c": 1},
			until:        "01-02 12:00",
			want:         []string{"01-01 15:45 a b c"},
			wantGivenUp:  1,
		},
		{
			name:         "same day in the configured timezone",
			expression:   "0 45 7 * * *",
			timezone:     "Asia/Shanghai",
			failedRounds: map[string]int{"c": 1},
			until:        "01-02 12:00",
			want:         []string{"01-01 23:45 a b c", "01-02 00:15 c"},
		},
		{
			name:         "random delay moves the run to the next day",
			expression:   "0 50 23 * * *",
			randomDelay:  20 * time.Minute,
			failedRounds: map[string]int{"c": 1},
			until:        "01-02 12:00",
			want:         []string{"01-02 00:10 a b c", "01-02 00:40 c"},
		},
		{
			name:         "yields to an earlier trigger",
			expression:   "0 0,45 9 * * *",
			failedRounds: map[string]int{"c": 3},
			until:        "01-02 08:00",
			want:         []string{"01-01 09:00 a b c", "01-01 09:30 c", "01-01 09:45 a b c", "01-01 10:15 c"},
			wantGivenUp:  1,
		},
		{
			name:         "yields to a trigger at the same time",
			expression:   "0 0,30 9 * * *",
			failedRounds: map[string]int{"a": 1, "b": 1, "c": 1},
			until:        "01-02 08:00",
			want:         []string{"01-01 09:00 a b c", "01-01 09:30 a b c"},
			wantGivenUp:  1,
		},
		{
			name:         "run ends on the next day",
			expression:   "0 58 23 * * *",
			failedRounds: map[string]int{"c": 1},
			slowRound:    1,
			until:        "01-02 12:00",
			want:         []string{"01-01 23:58 a b c"},
			wantGivenUp:  1,
		},
		{
			name:         "trigger during a make-up run is not lost",
			expression:   "0 0,33 9 * * *",
			failedRounds: map[string]int{"c": 1},
			slowRound:    2,
			until:        "01-02 08:00",
			want:         []string{"01-01 09:00 a b c", "01-01 09:30 c", "01-01 09:35 a b c"},
		},
		{
			name:         "host wakes up late on the same day",
			expression:   daily,
			failedRounds: map[string]int{"c": 2},
			jump:         clockJump{"01-01 09:10", "01-01 14:00"},
			until:        "01-02 08:00",
			want:         []string{"01-01 09:00 a b c", "01-01 14:00 c", "01-01 14:30 c"},
		},
		{
			name:         "host wakes up on the next day",
			expression:   daily,
			failedRounds: map[string]int{"c": 1},
			jump:         clockJump{"01-01 09:10", "01-02 07:00"},
			until:        "01-02 12:00",
			want:         []string{"01-01 09:00 a b c", "01-02 09:00 a b c"},
			wantGivenUp:  1,
		},
		{
			name:         "host wakes up after the next trigger",
			expression:   "0 0 9,15 * * *",
			failedRounds: map[string]int{"c": 1},
			jump:         clockJump{"01-01 09:10", "01-01 16:00"},
			until:        "01-02 08:00",
			want:         []string{"01-01 09:00 a b c", "01-01 16:00 a b c"},
			wantGivenUp:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readLog := logtest.Capture(t, "info")
			location := time.UTC
			if tc.timezone != "" {
				var err error
				if location, err = time.LoadLocation(tc.timezone); err != nil {
					t.Fatal(err)
				}
			}
			var rounds roundLog
			handler := func(w http.ResponseWriter, r *http.Request) {
				account := requestAccount(r)
				if rounds.add(account) <= tc.failedRounds[account] {
					rejectLogin(t, w)
					return
				}
				serveAccount(t, w, r)
			}
			// 两个域名都拒绝时登录不重试
			domains := []string{newShortConnectionServer(t, handler).URL, newShortConnectionServer(t, handler).URL}
			chdirToSessionDir(t)

			synctest.Test(t, func(t *testing.T) {
				f := startTriggerTest(t, tc.expression, func(f *triggerFixture) {
					f.s.location = location
					f.s.domains = client.NewDomainPool(domains)
					f.s.config.Accounts = append(enabledAccounts("a", "b", "c"), disabledAccount("off"))
					f.s.config.Scheduler.RandomDelay = intPtr(30)
					f.s.delayGenerator = func(int) time.Duration { return tc.randomDelay }
					f.duringRun = func() {
						if rounds.begin(f.s.currentTime()) == tc.slowRound {
							time.Sleep(5 * time.Minute)
						}
					}
				})
				if tc.jump != (clockJump{}) {
					f.sleepUntil(tc.jump.at)
					f.jumpTo(tc.jump.to)
				}
				f.sleepUntil(tc.until)
				synctest.Wait()
			})

			if got := rounds.summary(); !slices.Equal(got, tc.want) {
				t.Errorf("rounds = %q, want %q", got, tc.want)
			}
			log := readLog()
			if got := strings.Count(log, givenUp); got != tc.wantGivenUp {
				t.Errorf("final failure was logged %d times, want %d", got, tc.wantGivenUp)
			}
			for _, want := range tc.wantLogged {
				if !strings.Contains(log, want) {
					t.Errorf("log does not contain %q", want)
				}
			}
			for line := range strings.Lines(log) {
				if strings.Contains(line, givenUp) && !strings.Contains(line, "\tERROR\t") ||
					strings.Contains(line, "等待补跑") && !strings.Contains(line, "\tWARN\t") {
					t.Errorf("unexpected log level: %s", line)
				}
			}
		})
	}
}

func TestTimedOutAccountsAreMadeUp(t *testing.T) {
	for _, tc := range []struct {
		name         string
		refreshTimes []time.Duration // 前几轮刷新域名花的时间
		want         []string
	}{
		// slow 要重试多次，7 秒内执行不完，fast 最多 6 秒
		{"some accounts finish in time", []time.Duration{10*time.Minute - 7*time.Second}, []string{"01-01 09:00 fast slow", "01-01 09:40 slow"}},
		{"no account starts in time", []time.Duration{11 * time.Minute}, []string{"01-01 09:00", "01-01 09:41 fast slow"}},
		{"make-up runs have the same limit", []time.Duration{11 * time.Minute, 11 * time.Minute}, []string{"01-01 09:00", "01-01 09:41", "01-01 10:22 fast slow"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests requestLog
			var rounds roundLog
			domain := requests.start(t, "domain", func(w http.ResponseWriter, r *http.Request) {
				account := requestAccount(r)
				isFirstRound := rounds.add(account) == 1
				if isFirstRound && account == "slow" &&
					(r.URL.Path != api.PathLogin || requests.count("domain", "slow", api.PathLogin) < 3) {
					respondWith(http.StatusInternalServerError, `{"code":500}`)(t, w)
					return
				}
				serveAccount(t, w, r)
			})
			chdirToSessionDir(t)

			synctest.Test(t, func(t *testing.T) {
				f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
					f.s.domains = client.NewDomainPool([]string{domain})
					f.s.config.Accounts = enabledAccounts("fast", "slow")
					f.duringRun = func() {
						if round := rounds.begin(f.s.currentTime()); round <= len(tc.refreshTimes) {
							time.Sleep(tc.refreshTimes[round-1])
						}
					}
				})
				f.sleepUntil("01-01 23:00")
				synctest.Wait()
			})

			if got := rounds.summary(); !slices.Equal(got, tc.want) {
				t.Errorf("rounds = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMakeUpLogsInWithPasswordOnly(t *testing.T) {
	var requests requestLog
	var rounds roundLog
	domain := requests.start(t, "domain", func(w http.ResponseWriter, r *http.Request) {
		if rounds.add("tester") == 1 && r.URL.Path == api.PathDailyList {
			respondWith(http.StatusOK, `{"code":200,"data":""}`)(t, w)
			return
		}
		serveAccount(t, w, r)
	})
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
			f.s.domains = client.NewDomainPool([]string{domain})
			f.s.config.Accounts = enabledAccounts("tester")
			f.duringRun = func() { rounds.begin(f.s.currentTime()) }

			c, err := f.s.getOrCreateClient("tester")
			if err != nil {
				t.Fatal(err)
			}
			c.SetJWTToken("tester")
			c.SetUserInfo("tester", "tester")
		})
		f.sleepUntil("01-01 09:20")
		synctest.Wait()
		if checks, logins := requests.count("domain", "", api.PathFavorite), requests.count("domain", "", api.PathLogin); checks != 1 || logins != 0 {
			t.Fatalf("regular run sent (%d, %d) requests to (session check, login), want (1, 0)", checks, logins)
		}

		requests.reset()
		f.sleepUntil("01-01 23:00")
		synctest.Wait()
		for path, want := range map[string]int{api.PathFavorite: 0, api.PathLogin: 1, api.PathDailyChk: 1} {
			if got := requests.count("domain", "", path); got != want {
				t.Errorf("make-up run sent %d requests to %s, want %d", got, path, want)
			}
		}
	})
}

func TestAccountWithoutTasksIsMadeUp(t *testing.T) {
	var requests requestLog
	var rounds roundLog
	domain := requests.start(t, "domain", func(w http.ResponseWriter, r *http.Request) {
		// 第二次补跑前上游才加入任务
		if rounds.add(requestAccount(r)) <= 2 && r.URL.Path == api.PathDailyList {
			writeDomainFixture(t, w, `{"code":200,"data":null}`)
			return
		}
		serveAccount(t, w, r)
	})
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
			f.s.domains = client.NewDomainPool([]string{domain})
			f.s.config.Accounts = enabledAccounts("tester")
			f.duringRun = func() { rounds.begin(f.s.currentTime()) }
		})
		f.sleepUntil("01-01 09:50")
		synctest.Wait()
		if got := requests.count("domain", "tester", api.PathDailyChk); got != 0 {
			t.Errorf("check-ins without a task = %d, want 0", got)
		}
		f.sleepUntil("01-01 23:00")
		synctest.Wait()
	})

	if got, want := rounds.summary(), []string{"01-01 09:00 tester", "01-01 09:30 tester", "01-01 10:01 tester"}; !slices.Equal(got, want) {
		t.Errorf("rounds = %q, want %q", got, want)
	}
	if got := requests.count("domain", "tester", api.PathDailyChk); got != 1 {
		t.Errorf("check-ins = %d, want 1", got)
	}
}

func TestFailedCheckInIsMadeUp(t *testing.T) {
	var requests requestLog
	var rounds roundLog
	domain := requests.start(t, "domain", func(w http.ResponseWriter, r *http.Request) {
		if rounds.add(requestAccount(r)) == 1 && r.URL.Path == api.PathDailyChk {
			writeDomainFixture(t, w, `{"code":200,"data":""}`)
			return
		}
		serveAccount(t, w, r)
	})
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
			f.s.domains = client.NewDomainPool([]string{domain})
			f.s.config.Accounts = enabledAccounts("tester")
			f.duringRun = func() { rounds.begin(f.s.currentTime()) }
		})
		f.sleepUntil("01-01 23:00")
		synctest.Wait()
	})

	if got, want := rounds.summary(), []string{"01-01 09:00 tester", "01-01 09:30 tester"}; !slices.Equal(got, want) {
		t.Errorf("rounds = %q, want %q", got, want)
	}
	// 第一轮签到三次都没有成功，补跑一次签上
	if got := requests.count("domain", "tester", api.PathDailyChk); got != 4 {
		t.Errorf("check-ins = %d, want 4", got)
	}
}

func TestCheckInYearFollowsConfiguredTimezone(t *testing.T) {
	var year atomic.Value
	domain := newShortConnectionServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == api.PathDailyList {
			year.Store(r.PostFormValue("data"))
		}
		serveAccount(t, w, r)
	}).URL
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		s := newRefreshTestScheduler(t, domain)
		s.location = time.FixedZone("UTC+9", 9*60*60)
		s.config.Accounts = enabledAccounts("tester")
		// 只有东九区到了 2001 年，UTC 和东八区还是 2000 年，误用本机时区也能发现
		time.Sleep(time.Until(time.Date(2000, 12, 31, 15, 30, 0, 0, time.UTC)))
		if err := s.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	if got := year.Load(); got != "2001" {
		t.Errorf("requested year = %v, want 2001", got)
	}
}

func TestLoginAttemptsPerRound(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*testing.T, http.ResponseWriter)
		want int // 每个域名收到的登录请求数
	}{
		{"rejected", rejectLogin, 1},
		{"invalid response", respondWith(http.StatusOK, `{"code":200,"data":""}`), 3},
		{"server error with a business code", respondWith(http.StatusInternalServerError, `{"code":500}`), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests requestLog
			fail := func(w http.ResponseWriter, _ *http.Request) { tc.fail(t, w) }
			domains := []string{requests.start(t, "domain", fail), requests.start(t, "other", fail)}
			chdirToSessionDir(t)

			synctest.Test(t, func(t *testing.T) {
				f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
					f.s.domains = client.NewDomainPool(domains)
					f.s.config.Accounts = enabledAccounts("tester")
				})
				// 一次正常执行和三次补跑
				for _, until := range []string{"01-01 09:20", "01-01 09:50", "01-01 10:20", "01-01 10:50"} {
					f.sleepUntil(until)
					synctest.Wait()
					if got := requests.count("domain", "tester", api.PathLogin); got != tc.want {
						t.Errorf("logins before %s = %d, want %d", until, got, tc.want)
					}
					requests.reset()
				}
			})
		})
	}
}

func TestLoginRetriesWhenOnlyOneDomainRejects(t *testing.T) {
	var requests requestLog
	rejecting := requests.start(t, "rejecting", func(w http.ResponseWriter, _ *http.Request) { rejectLogin(t, w) })
	var hasFailed atomic.Bool
	working := requests.start(t, "working", func(w http.ResponseWriter, r *http.Request) {
		if hasFailed.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		serveAccount(t, w, r)
	})

	for _, domains := range [][]string{{rejecting, working}, {working, rejecting}} {
		requests.reset()
		hasFailed.Store(false)
		chdirToSessionDir(t)
		synctest.Test(t, func(t *testing.T) {
			s := newRefreshTestScheduler(t, domains...)
			s.config.Accounts = enabledAccounts("tester")
			if err := s.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
		if got := requests.count("working", "tester", api.PathLogin); got != 2 {
			t.Errorf("order %q: logins at the working domain = %d, want 2", domains, got)
		}
	}
}

func TestStopEndsMakeUp(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stopAt   string
		duration time.Duration // 每轮刷新域名花的时间
		want     []string
	}{
		{"during the regular run", "01-01 09:02", 5 * time.Minute, []string{"01-01 09:00"}},
		{"while waiting", "01-01 09:10", 0, []string{"01-01 09:00 tester"}},
		{"during a make-up run", "01-01 09:37", 5 * time.Minute, []string{"01-01 09:00 tester", "01-01 09:35"}},
		{"during the last make-up run", "01-01 10:47", 5 * time.Minute, []string{"01-01 09:00 tester", "01-01 09:35 tester", "01-01 10:10 tester", "01-01 10:45"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readLog := logtest.Capture(t, "error")
			var rounds roundLog
			domain := newShortConnectionServer(t, func(w http.ResponseWriter, r *http.Request) {
				rounds.add(requestAccount(r))
				rejectLogin(t, w)
			}).URL
			chdirToSessionDir(t)

			synctest.Test(t, func(t *testing.T) {
				f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
					f.s.domains = client.NewDomainPool([]string{domain})
					f.s.config.Accounts = enabledAccounts("tester")
					f.s.resolveBaseURLs = func(ctx context.Context, _ string) api.Resolution {
						rounds.begin(f.s.currentTime())
						select {
						case <-ctx.Done():
						case <-time.After(tc.duration):
						}
						return api.Resolution{}
					}
				})
				f.sleepUntil(tc.stopAt)
				synctest.Wait()

				start := time.Now()
				f.s.Stop()
				if elapsed := time.Since(start); elapsed != 0 {
					t.Errorf("stop waited %v", elapsed)
				}
				f.sleepUntil("01-02 12:00")
			})

			if got := rounds.summary(); !slices.Equal(got, tc.want) {
				t.Errorf("rounds = %q, want %q", got, tc.want)
			}
			if strings.Contains(readLog(), givenUp) {
				t.Error("stopping was logged as a final failure")
			}
		})
	}
}

func TestRunOnceIsNotMadeUp(t *testing.T) {
	var rounds roundLog
	domain := newShortConnectionServer(t, func(w http.ResponseWriter, r *http.Request) {
		account := requestAccount(r)
		rounds.add(account)
		if account == "broken" {
			rejectLogin(t, w)
			return
		}
		serveAccount(t, w, r)
	}).URL
	chdirToSessionDir(t)

	synctest.Test(t, func(t *testing.T) {
		f := newTriggerFixture(newRefreshTestScheduler(t, domain))
		f.s.config.Accounts = enabledAccounts("tester", "broken")
		f.duringRun = func() { rounds.begin(f.s.currentTime()) }
		start := time.Now()
		if err := f.s.RunOnce(t.Context()); err == nil {
			t.Error("RunOnce reported success although an account failed")
		}
		if elapsed := time.Since(start); elapsed > time.Minute {
			t.Errorf("RunOnce returned after %v, want no waiting for a make-up run", elapsed)
		}
		time.Sleep(3 * time.Hour)
	})
	if got, want := rounds.summary(), []string{"01-01 00:00 broken tester"}; !slices.Equal(got, want) {
		t.Fatalf("rounds = %q, want %q", got, want)
	}
}

func rejectLogin(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	respondWith(http.StatusOK, `{"code":403,"errorMsg":"rejected"}`)(t, w)
}

// roundLog 记录每轮任务的开始时间和发出过请求的账号
type roundLog struct {
	mu     sync.Mutex
	rounds []roundRecord
}

type roundRecord struct {
	startedAt time.Time
	accounts  []string
}

// begin 开始新的一轮，返回这是第几轮
func (l *roundLog) begin(at time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rounds = append(l.rounds, roundRecord{startedAt: at})
	return len(l.rounds)
}

// add 把账号计入当前这轮，返回这是第几轮
func (l *roundLog) add(account string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	current := &l.rounds[len(l.rounds)-1]
	if !slices.Contains(current.accounts, account) {
		current.accounts = append(current.accounts, account)
	}
	return len(l.rounds)
}

// summary 每轮一项，例如“01-01 09:00 a b”，时区为 UTC，账号按名称排序
func (l *roundLog) summary() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var summary []string
	for _, round := range l.rounds {
		accounts := slices.Sorted(slices.Values(round.accounts))
		summary = append(summary, strings.Join(append([]string{round.startedAt.UTC().Format(fixtureTimeLayout)}, accounts...), " "))
	}
	return summary
}
