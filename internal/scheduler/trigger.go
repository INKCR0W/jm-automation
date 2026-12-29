package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/internal/task"
	"github.com/INKCR0W/jm-automation/pkg/logger"
	"github.com/INKCR0W/jm-automation/pkg/utils"
	"github.com/robfig/cron/v3"
)

const (
	// 主机休眠时定时器跟着停走，醒来后最多再过这么久就会重新看实际时间
	maxWait = time.Minute

	roundTimeout = 10 * time.Minute
)

// 秒 分 时 日 月 周，也接受 @daily、@every 1h 这类写法
var cronParser = cron.NewParser(cron.Second | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

// Start 在后台按 cron 表达式执行任务，直到 ctx 取消或调用 Stop
func (s *Scheduler) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	expression := s.config.Scheduler.Cron
	schedule, err := cronParser.Parse(expression)
	if err != nil {
		return fmt.Errorf("解析 cron 表达式失败: %w", err)
	}
	next := schedule.Next(s.currentTime())
	if next.IsZero() {
		return fmt.Errorf("cron 表达式 %q 永远不会触发", expression)
	}
	logger.Info("下一次触发时间", "next", next)

	loopCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	s.cancelLoop, s.loopStopped = cancel, stopped
	go func() {
		defer close(stopped)
		s.runLoop(loopCtx, schedule, next)
	}()
	return nil
}

// Stop 取消定时任务并等待它退出
// 调用前应取消传给 New 的 context，否则正在进行的 HTTP/2 重拨可能要等到超时
func (s *Scheduler) Stop() {
	if s.cancelLoop == nil {
		return
	}
	s.cancelLoop()
	<-s.loopStopped
}

func (s *Scheduler) runLoop(ctx context.Context, schedule cron.Schedule, next time.Time) {
	for {
		if err := s.waitUntil(ctx, next); err != nil {
			return
		}

		// 下一次触发从这里算起，不受随机延迟影响；是否还在当天则看实际开始执行的时间
		triggeredAt := s.currentTime()
		if err := s.waitRandomDelay(ctx); err != nil {
			return
		}
		startedAt := s.currentTime()
		failed := s.runLimitedRound(ctx, s.enabledAccounts(), task.ReuseSession)
		if ctx.Err() != nil {
			return
		}

		next = nextTrigger(schedule, triggeredAt, s.currentTime())
		if next.IsZero() {
			logger.Error("cron 表达式没有下一次触发时间，定时任务已停止")
			return
		}
		logger.Info("下一次触发时间", "next", next)
		if len(failed) > 0 {
			s.makeUp(ctx, failed, startedAt, next)
		}
	}
}

// nextTrigger 返回晚于 triggeredAt 和 now 的第一次触发时间，任务执行期间到来的触发因此被跳过
// 时钟回拨会让 now 早于 triggeredAt，只从 now 算起会重复执行同一次触发
func nextTrigger(schedule cron.Schedule, triggeredAt, now time.Time) time.Time {
	if next := schedule.Next(triggeredAt); next.After(now) {
		return next
	}
	return schedule.Next(now)
}

func (s *Scheduler) waitRandomDelay(ctx context.Context) error {
	delay := s.getRandomDelay()
	until := s.currentTime().Add(delay)
	if delay > 0 {
		logger.Info("添加随机延迟", "delay", delay, "until", until)
	}
	return s.waitUntil(ctx, until)
}

// runLimitedRound 执行一轮并限制总时长，返回失败的账号，超时没执行完的也算失败
func (s *Scheduler) runLimitedRound(ctx context.Context, accounts []config.Account, mode task.LoginMode) []config.Account {
	roundCtx, cancel := context.WithTimeout(ctx, roundTimeout)
	defer cancel()

	failed := s.runRound(roundCtx, accounts, mode)
	if errors.Is(roundCtx.Err(), context.DeadlineExceeded) {
		logger.Warn("本轮执行超时，没执行完的账号按失败处理", "timeout", roundTimeout)
	}
	return failed
}

// currentTime 返回配置时区的实际时间
// 单调读数在主机休眠时可能停走，去掉后加减和比较都按实际时间计算
func (s *Scheduler) currentTime() time.Time {
	return s.now().Round(0).In(s.location)
}

// waitUntil 等到实际时间不早于 target，context 取消时提前返回
// 定时器只负责唤醒，是否到点以每次醒来时的实际时间为准
func (s *Scheduler) waitUntil(ctx context.Context, target time.Time) error {
	for {
		remaining := target.Sub(s.currentTime())
		if remaining <= 0 {
			return ctx.Err()
		}
		if err := utils.Wait(ctx, min(remaining, maxWait)); err != nil {
			return err
		}
	}
}

// getRandomDelay 获取随机延迟时间
func (s *Scheduler) getRandomDelay() time.Duration {
	if s.config.Scheduler.RandomDelay == nil {
		return 0
	}

	maxMinutes := *s.config.Scheduler.RandomDelay
	if maxMinutes <= 0 {
		return 0
	}

	generateDelay := s.delayGenerator
	if generateDelay == nil {
		generateDelay = randomDelayDuration
	}
	return generateDelay(maxMinutes)
}

func randomDelayDuration(maxMinutes int) time.Duration {
	// 使用 utils.RandomInt 生成真正的随机分钟数（0 到 maxMinutes 之间）
	randomMinutes := utils.RandomInt(0, maxMinutes+1)
	return time.Duration(randomMinutes) * time.Minute
}
