package task

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/INKCR0W/jm-automation/internal/api"
	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/pkg/logger"
	"github.com/INKCR0W/jm-automation/pkg/utils"
)

// LoginMode 决定任务怎么取得登录状态
type LoginMode int

const (
	ReuseSession  LoginMode = iota // 已保存的会话仍有效时直接使用，否则用密码登录
	PasswordLogin                  // 不验证已保存的会话，直接用密码登录
)

type Executor struct {
	client   *client.Client
	location *time.Location
}

func NewExecutor(c *client.Client, location *time.Location) *Executor {
	return &Executor{client: c, location: location}
}

func (e *Executor) Execute(ctx context.Context, account config.Account, mode LoginMode) error {
	logger.Info("开始执行任务", "username", account.Username)

	const maxLoginRetries = 3
	var loginData *api.LoginData
	var err error

	authAPI := api.NewAuthAPI(e.client)
	login := authAPI.Login
	if mode == PasswordLogin {
		login = authAPI.LoginWithPassword
	}
	for retryCount := 1; retryCount <= maxLoginRetries; retryCount++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		loginData, err = login(ctx, account.Username, account.Password)
		if err == nil {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		// 两个域名都明确拒绝，密码错误时继续重试只会增加错误次数
		var rejection *client.RejectionError
		if errors.As(err, &rejection) {
			return fmt.Errorf("登录被上游拒绝: %w", err)
		}

		logger.Error("登录失败", "retry", retryCount, "max_retries", maxLoginRetries, "error", err)
		if retryCount < maxLoginRetries {
			backoff := time.Duration(1<<(retryCount-1)) * time.Second
			logger.Info("等待重试", "backoff", backoff)
			if waitErr := utils.Wait(ctx, backoff); waitErr != nil {
				return waitErr
			}
			continue
		}
		return fmt.Errorf("登录失败（已重试%d次）: %w", maxLoginRetries, err)
	}

	logger.Info("登录成功", "username", account.Username, "uid", loginData.UID, "user_level", loginData.Level)

	if err := utils.RandomDelay(ctx, 1*time.Second, 3*time.Second); err != nil {
		return err
	}

	checkInAPI := api.NewCheckInAPI(e.client, authAPI.GetUserID(), e.location)
	if err := checkInAPI.PerformCheckIn(ctx); err != nil {
		logger.Error("签到失败", "error", err)
		return fmt.Errorf("签到失败: %w", err)
	}

	logger.Info("任务执行完成", "username", account.Username)
	return nil
}
