package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/INKCR0W/jm-automation/internal/api"
	"github.com/INKCR0W/jm-automation/internal/config"
)

func TestTriggerRunsOnceAfterHostSuspension(t *testing.T) {
	for _, tc := range []struct {
		name      string
		suspended time.Duration
		want      []string
	}{
		{"misses several triggers", 76 * time.Hour, []string{"01-04 12:01", "01-05 09:00"}},
		{"wakes up before the trigger", 30 * time.Minute, []string{"01-01 09:00", "01-02 09:00", "01-03 09:00", "01-04 09:00", "01-05 09:00"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := startTriggerTest(t, "0 0 9 * * *", nil)
				time.Sleep(8*time.Hour + 30*time.Second)
				f.clock.jump(tc.suspended)
				f.sleepUntil("01-05 09:30")

				if got := f.runs(); !slices.Equal(got, tc.want) {
					t.Fatalf("runs = %v, want %v", got, tc.want)
				}
			})
		})
	}
}

func TestRandomDelayKeepsCountingDuringHostSuspension(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
			f.s.config.Scheduler.RandomDelay = intPtr(30)
			f.s.delayGenerator = func(int) time.Duration { return 25 * time.Minute }
		})
		f.sleepUntil("01-01 09:05")
		time.Sleep(30 * time.Second)
		f.clock.jump(15 * time.Minute)
		f.sleepUntil("01-02 09:30")

		// 01-01 休眠 15 分钟不推迟执行，01-02 没有休眠
		if got, want := f.runs(), []string{"01-01 09:25", "01-02 09:25"}; !slices.Equal(got, want) {
			t.Fatalf("runs = %v, want %v", got, want)
		}
	})
}

func TestClockRollbackDoesNotRepeatATrigger(t *testing.T) {
	for _, tc := range []struct {
		name       string
		suspended  time.Duration // 01-01 08:00 开始休眠
		rollbackAt string        // 为空表示在任务执行期间回拨
		want       []string
	}{
		{"during the run", 0, "", []string{"01-01 09:00", "01-02 09:00", "01-03 09:00"}},
		{"after the run", 0, "01-01 09:10", []string{"01-01 09:00", "01-02 09:00", "01-03 09:00"}},
		{"before the trigger", 0, "01-01 08:50", []string{"01-01 09:00", "01-02 09:00", "01-03 09:00"}},
		{"during the run after a suspension", 25*time.Hour + 30*time.Minute, "", []string{"01-02 09:31", "01-03 09:00"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hasRolledBack := tc.rollbackAt != ""
				f := startTriggerTest(t, "0 0 9 * * *", func(f *triggerFixture) {
					f.duringRun = func() {
						if !hasRolledBack {
							hasRolledBack = true
							f.clock.jump(-time.Hour)
						}
					}
				})
				time.Sleep(8*time.Hour + 30*time.Second)
				f.clock.jump(tc.suspended)
				if tc.rollbackAt != "" {
					f.sleepUntil(tc.rollbackAt)
					f.clock.jump(-time.Hour)
				}
				f.sleepUntil("01-03 09:30")

				if got := f.runs(); !slices.Equal(got, tc.want) {
					t.Fatalf("runs = %v, want %v", got, tc.want)
				}
			})
		})
	}
}

func TestTriggersDuringARunAreSkipped(t *testing.T) {
	for _, tc := range []struct {
		name       string
		expression string
		runTime    time.Duration
		want       []string
	}{
		{"calendar expression", "0 */10 * * * *", 25 * time.Minute, []string{"01-01 00:10", "01-01 00:40", "01-01 01:10"}},
		{"interval shorter than the run", "@every 10m", 25 * time.Minute, []string{"01-01 00:10", "01-01 00:45", "01-01 01:20"}},
		{"interval longer than the run", "@every 10m", 4 * time.Minute, []string{"01-01 00:10", "01-01 00:20", "01-01 00:30"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := startTriggerTest(t, tc.expression, func(f *triggerFixture) {
					f.duringRun = func() { time.Sleep(tc.runTime) }
				})
				f.sleepUntil(tc.want[len(tc.want)-1])
				time.Sleep(time.Second)

				if got := f.runs(); !slices.Equal(got, tc.want) {
					t.Fatalf("runs = %v, want %v", got, tc.want)
				}
			})
		})
	}
}

func TestIntervalIsNotStretchedByRandomDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delays := []time.Duration{25 * time.Minute, 5 * time.Minute, 25 * time.Minute}
		f := startTriggerTest(t, "@every 1h", func(f *triggerFixture) {
			f.s.config.Scheduler.RandomDelay = intPtr(30)
			f.s.delayGenerator = func(int) time.Duration {
				delay := delays[0]
				delays = delays[1:]
				return delay
			}
		})
		f.sleepUntil("01-01 03:30")

		if got, want := f.runs(), []string{"01-01 01:25", "01-01 02:05", "01-01 03:25"}; !slices.Equal(got, want) {
			t.Fatalf("runs = %v, want %v", got, want)
		}
	})
}

func TestStartUsesConfiguredTimezone(t *testing.T) {
	replaceDomainSources(t, nil, nil)
	for expression, want := range map[string]string{
		"0 0 9 * * *":             "01-01 01:00",
		"CRON_TZ=UTC 0 0 9 * * *": "01-01 09:00",
	} {
		t.Run(expression, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := New(t.Context(), &config.Config{Scheduler: config.SchedulerConfig{Cron: expression, Timezone: "Asia/Shanghai"}})
				if err != nil {
					t.Fatal(err)
				}
				f := newTriggerFixture(s)
				f.start(t)
				f.sleepUntil(want)
				time.Sleep(time.Second)

				if got := f.runs(); !slices.Equal(got, []string{want}) {
					t.Fatalf("runs = %v UTC, want %v", got, want)
				}
			})
		})
	}
}

func TestStartRejectsUnusableExpressions(t *testing.T) {
	for _, expression := range []string{
		"",
		"0 9 * * *",      // 缺少秒
		"0 0 25 * * *",   // 小时超出范围
		"0 0 0 30 2 *",   // 2 月 30 日
		"0 0 0 31 4,6 *", // 4 月和 6 月没有 31 日
	} {
		t.Run(expression, func(t *testing.T) {
			s := newRefreshTestScheduler(t)
			s.config.Scheduler.Cron = expression
			if err := s.Start(t.Context()); err == nil {
				s.Stop()
				t.Fatal("Start accepted an unusable expression")
			}
			s.Stop()
		})
	}
}

func TestLoopStopsWhenScheduleHasNoNextTrigger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTriggerFixture(newRefreshTestScheduler(t))
		f.s.runLoop(t.Context(), exhaustedSchedule{}, f.s.currentTime().Add(time.Hour))

		if got, want := f.runs(), []string{"01-01 01:00"}; !slices.Equal(got, want) {
			t.Fatalf("runs = %v, want %v", got, want)
		}
	})
}

func TestStopInterruptsWaitingForTheNextTrigger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startTriggerTest(t, "0 0 9 * * *", nil)
		f.sleepUntil("01-01 05:00")
		time.Sleep(30 * time.Second)

		start := time.Now()
		f.s.Stop()
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("stop waited %v for an idle scheduler", elapsed)
		}
		time.Sleep(24 * time.Hour)
		if got := f.runs(); len(got) != 0 {
			t.Errorf("runs after stop = %v, want none", got)
		}
	})
}

// 带单调读数的时间相减时忽略实际时间，主机休眠后会算错
func TestCurrentTimeHasNoMonotonicReading(t *testing.T) {
	if now := newRefreshTestScheduler(t).currentTime().String(); strings.Contains(now, "m=") {
		t.Fatalf("current time = %s, want no monotonic reading", now)
	}
}

// exhaustedSchedule 不再有下一次触发
type exhaustedSchedule struct{}

func (exhaustedSchedule) Next(time.Time) time.Time { return time.Time{} }

// wallClock 的时间可以相对定时器单独跳变，向前跳模拟主机休眠后醒来，向后跳模拟时钟回拨
type wallClock struct {
	offset atomic.Int64
}

func (c *wallClock) now() time.Time {
	return time.Now().Add(time.Duration(c.offset.Load()))
}

func (c *wallClock) jump(d time.Duration) {
	c.offset.Add(int64(d))
}

// triggerFixture 记录每轮任务开始时的实际时间，只能在 synctest 里使用
type triggerFixture struct {
	s         *Scheduler
	clock     *wallClock
	started   chan time.Time
	duringRun func() // 可选，在每轮任务里执行
}

// newTriggerFixture 让 s 使用可以跳变的时钟，并把域名刷新换成只记录时间
func newTriggerFixture(s *Scheduler) *triggerFixture {
	f := &triggerFixture{s: s, clock: &wallClock{}, started: make(chan time.Time, 100)}
	s.now = f.clock.now
	s.resolveBaseURLs = func(context.Context, string) api.Resolution {
		f.started <- s.currentTime()
		if f.duringRun != nil {
			f.duringRun()
		}
		return api.Resolution{}
	}
	return f
}

func startTriggerTest(t *testing.T, expression string, configure func(*triggerFixture)) *triggerFixture {
	t.Helper()
	f := newTriggerFixture(newRefreshTestScheduler(t))
	f.s.config.Scheduler.Cron = expression
	if configure != nil {
		configure(f)
	}
	f.start(t)
	return f
}

func (f *triggerFixture) start(t *testing.T) {
	t.Helper()
	if err := f.s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.s.Stop)
}

// 实际时间在用例里的写法，都用 UTC，synctest 从 2000-01-01 00:00 开始
const fixtureTimeLayout = "01-02 15:04"

func (f *triggerFixture) untilTime(target string) time.Duration {
	at, err := time.Parse("2006-"+fixtureTimeLayout, "2000-"+target)
	if err != nil {
		panic(err)
	}
	return at.Sub(f.clock.now())
}

func (f *triggerFixture) sleepUntil(target string) {
	// 等待期间时钟可能跳变
	for remaining := f.untilTime(target); remaining > 0; remaining = f.untilTime(target) {
		time.Sleep(remaining)
	}
}

// jumpTo 让实际时间直接变成 target，定时器不受影响
func (f *triggerFixture) jumpTo(target string) {
	f.clock.jump(f.untilTime(target))
}

// runs 返回到目前为止每轮任务的开始时间
func (f *triggerFixture) runs() []string {
	synctest.Wait()
	var runs []string
	for {
		select {
		case at := <-f.started:
			runs = append(runs, at.UTC().Format(fixtureTimeLayout))
		default:
			return runs
		}
	}
}
