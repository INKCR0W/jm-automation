package scheduler

import (
	"context"
	"time"

	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/internal/task"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

const (
	makeUpInterval = 30 * time.Minute
	maxMakeUps     = 3
)

// makeUp 定时补跑一轮里失败的账号，直到全部成功或次数用完
// 到了 startedAt 的次日或下一次触发时间 next 也会停止，后者由下一轮正常执行接管
func (s *Scheduler) makeUp(ctx context.Context, failed []config.Account, startedAt, next time.Time) {
	for attempt := 1; attempt <= maxMakeUps; attempt++ {
		makeUpAt := s.currentTime().Add(makeUpInterval)
		if !canMakeUpAt(makeUpAt, startedAt, next) {
			break
		}
		logger.Warn("有账号执行失败，等待补跑", "attempt", attempt, "max_attempts", maxMakeUps, "accounts", len(failed), "at", makeUpAt)
		if err := s.waitUntil(ctx, makeUpAt); err != nil {
			return
		}
		// 主机休眠时，醒来的时间可能远晚于 makeUpAt
		if !canMakeUpAt(s.currentTime(), startedAt, next) {
			break
		}

		logger.Info("开始补跑", "attempt", attempt, "max_attempts", maxMakeUps, "accounts", len(failed))
		failed = s.runLimitedRound(ctx, failed, task.PasswordLogin)
		if len(failed) == 0 || ctx.Err() != nil {
			return
		}
	}

	usernames := make([]string, 0, len(failed))
	for _, account := range failed {
		usernames = append(usernames, account.Username)
	}
	logger.Error("定时任务执行失败，不再补跑", "usernames", usernames)
}

func canMakeUpAt(at, startedAt, next time.Time) bool {
	isSameDay := at.Format(time.DateOnly) == startedAt.Format(time.DateOnly)
	return isSameDay && at.Before(next)
}
