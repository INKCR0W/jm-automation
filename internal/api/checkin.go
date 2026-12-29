package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/pkg/logger"
	"github.com/INKCR0W/jm-automation/pkg/utils"
)

type CheckInAPI struct {
	client   *client.Client
	userID   string
	location *time.Location
}

// NewCheckInAPI 的 location 决定签到年份，应与定时任务的时区一致
func NewCheckInAPI(c *client.Client, userID string, location *time.Location) *CheckInAPI {
	return &CheckInAPI{
		client:   c,
		userID:   userID,
		location: location,
	}
}

var (
	errEmptyList = errors.New("任务列表响应中没有任务")
	// 上游没有那一年的任务时返回成功但没有 data，没有识别登录状态时也一样，所以分不清两者
	errNoTasks = errors.New("没有取到签到任务")
)

// GetDailyList 返回一年的任务列表，成功时至少有一个任务
// 没有域名给出任务、其中至少一个说没有任务时，返回包含 errNoTasks 的错误
func (a *CheckInAPI) GetDailyList(ctx context.Context, year int) (*DailyListData, error) {
	// 验证 userID 不为空
	if a.userID == "" {
		return nil, fmt.Errorf("用户ID为空，无法执行签到操作")
	}

	ts := time.Now().UnixMilli()

	formData := map[string]string{
		"data": fmt.Sprintf("%d", year),
	}

	logger.Info("获取每日任务列表", "year", year)

	var dailyList *DailyListData
	hasNoTasks := false
	_, err := a.client.PostFormWithToken(ctx, PathDailyList, formData, ts, AppVersion, func(resp *client.Response) error {
		plaintext, err := a.client.DecryptResponse(resp, ts)
		if err == nil {
			dailyList, err = parseDailyList(plaintext)
		}
		// 失效的域名也会这样返回，先问完其他域名
		if errors.Is(err, client.ErrNoData) || errors.Is(err, errEmptyList) {
			hasNoTasks = true
		}
		return err
	})
	if err != nil && hasNoTasks && ctx.Err() == nil {
		return nil, fmt.Errorf("%d 年%w: %w", year, errNoTasks, err)
	}
	if err != nil {
		return nil, fmt.Errorf("获取任务列表失败: %w", err)
	}

	logger.Info("获取任务列表成功", "count", len(dailyList.List))

	return dailyList, nil
}

func parseDailyList(plaintext string) (*DailyListData, error) {
	var dailyList DailyListData
	if err := json.Unmarshal([]byte(plaintext), &dailyList); err != nil {
		return nil, fmt.Errorf("解析任务列表失败: %w", err)
	}
	// 上游没有任务时不返回 data，空列表和缺少 list 一样不可信，要继续问其他域名
	if len(dailyList.List) == 0 {
		return nil, errEmptyList
	}
	if dailyList.List[len(dailyList.List)-1].ID == "" {
		return nil, fmt.Errorf("最后一个任务没有 ID，无法用来签到")
	}
	return &dailyList, nil
}

// DailyCheckIn 只在签到成功时返回结果，其中没见过的 msg 按成功处理，除非 success 写明 false
func (a *CheckInAPI) DailyCheckIn(ctx context.Context, dailyID string) (*DailyChkData, error) {
	ts := time.Now().UnixMilli()

	formData := map[string]string{
		"user_id":  a.userID,
		"daily_id": dailyID,
	}

	logger.Info("执行签到", "user_id", a.userID, "daily_id", dailyID)

	var result *DailyChkData
	_, err := a.client.PostFormWithToken(ctx, PathDailyChk, formData, ts, AppVersion, func(resp *client.Response) error {
		plaintext, err := a.client.DecryptResponse(resp, ts)
		if err != nil {
			return err
		}
		result, err = parseDailyCheckInResponse(plaintext)
		if err == nil && !result.Success {
			return fmt.Errorf("签到未成功: %w", &client.RejectionError{StatusCode: resp.StatusCode, Code: client.CodeSuccess, Message: result.Message})
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("签到请求失败: %w", err)
	}
	return result, nil
}

func parseDailyCheckInResponse(plaintext string) (*DailyChkData, error) {
	var result struct {
		Success *bool  `json:"success"` // 不一定有，要区分没有写和写了 false
		Message string `json:"message"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal([]byte(plaintext), &result); err != nil {
		return nil, fmt.Errorf("解析签到结果失败: %w (原始数据: %s)", err, plaintext)
	}
	isSuccess := result.Success != nil && *result.Success

	// 没有签上时上游也可能返回空结果而不是报错，不能当成签到成功
	if !isSuccess && result.Message == "" && result.Msg == "" {
		return nil, fmt.Errorf("签到结果没有内容 (原始数据: %s)", plaintext)
	}

	if result.Msg != "" {
		switch {
		case isAlreadyCheckedIn(result.Msg):
			logger.Info("今天已经签到过了")
		case isCheckInReward(result.Msg):
			logger.Info("签到成功", "result", result.Msg)
		case result.Success != nil && !isSuccess:
			logger.Warn("签到失败", "message", result.Msg)
			return &DailyChkData{Message: result.Msg, Msg: result.Msg}, nil
		default:
			// 上游没有写明失败，仍按成功处理，留下警告便于发现新的失败提示
			logger.Warn("签到返回了未知提示，按成功处理", "result", result.Msg)
		}
		return &DailyChkData{Success: true, Message: result.Msg, Msg: result.Msg}, nil
	}

	// 兼容其他可能的响应格式
	if isSuccess {
		logger.Info("签到成功", "message", result.Message)
	} else {
		logger.Warn("签到失败", "message", result.Message)
	}

	return &DailyChkData{Success: isSuccess, Message: result.Message}, nil
}

// 上游的提示有简体和繁体两种
func isAlreadyCheckedIn(msg string) bool {
	return strings.Contains(msg, "已经签到过了") || strings.Contains(msg, "已經簽到過了")
}

// 签到成功的提示是奖励内容，例如 Jcoin:10 EXP:10
func isCheckInReward(msg string) bool {
	return strings.Contains(msg, "Jcoin") || strings.Contains(msg, "EXP")
}

// getDailyListWithRetry 在返回错误前最多请求三次
func (a *CheckInAPI) getDailyListWithRetry(ctx context.Context, year int) (*DailyListData, error) {
	const maxRetries = 3
	for retryCount := 1; ; retryCount++ {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		dailyList, err := a.GetDailyList(ctx, year)
		if err == nil {
			return dailyList, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		logger.Error("获取任务列表失败", "retry", retryCount, "max_retries", maxRetries, "error", err)
		if retryCount == maxRetries {
			return nil, fmt.Errorf("获取任务列表失败（已重试%d次）: %w", maxRetries, err)
		}
		backoff := time.Duration(5<<(retryCount-1)) * time.Second
		logger.Info("等待重试", "backoff", backoff)
		if waitErr := utils.Wait(ctx, backoff); waitErr != nil {
			return nil, waitErr
		}
	}
}

// getCurrentTasks 取当年的任务，重试后上游仍说没有任务时改取上一年的，只是请求出错时直接返回错误
// 上游加入新月份的时间不固定，年初可能只有上一年的任务，平时用上个月的任务通常也能签到当天
func (a *CheckInAPI) getCurrentTasks(ctx context.Context) (*DailyListData, error) {
	year := time.Now().In(a.location).Year()
	dailyList, err := a.getDailyListWithRetry(ctx, year)
	if !errors.Is(err, errNoTasks) {
		return dailyList, err
	}

	logger.Warn("没有取到当年的签到任务，改取上一年的", "year", year-1)
	dailyList, err = a.getDailyListWithRetry(ctx, year-1)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("%d 年没有取到签到任务，可能是没有任务或登录状态没有被识别，%d 年的也没有取到: %w", year, year-1, err)
	}
	return dailyList, nil
}

func (a *CheckInAPI) PerformCheckIn(ctx context.Context) error {
	const maxRetries = 3
	dailyList, err := a.getCurrentTasks(ctx)
	if err != nil {
		return err
	}

	lastTask := dailyList.List[len(dailyList.List)-1]

	logger.Info("准备签到", "task_id", lastTask.ID, "year", lastTask.Year, "month", lastTask.Month)

	if err := utils.RandomDelay(ctx, 500*time.Millisecond, 3*time.Second); err != nil {
		return err
	}

	for retryCount := 1; retryCount <= maxRetries; retryCount++ {
		_, err := a.DailyCheckIn(ctx, lastTask.ID)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		logger.Error("签到失败", "retry", retryCount, "max_retries", maxRetries, "error", err)
		if retryCount < maxRetries {
			backoff := time.Duration(1<<(retryCount-1)) * time.Second
			logger.Info("等待重试", "backoff", backoff)
			if waitErr := utils.Wait(ctx, backoff); waitErr != nil {
				return waitErr
			}
			continue
		}
		return fmt.Errorf("签到失败（已重试%d次）: %w", maxRetries, err)
	}

	return nil
}
