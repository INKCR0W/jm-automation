package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/INKCR0W/jm-automation/internal/api"
	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/internal/task"
	"github.com/INKCR0W/jm-automation/pkg/logger"
	"github.com/INKCR0W/jm-automation/pkg/utils"
	"github.com/robfig/cron/v3"
)

type Scheduler struct {
	lifetime        context.Context
	cron            *cron.Cron
	location        *time.Location
	config          *config.Config
	clientMap       map[string]*client.Client
	baseURLs        []string
	delayGenerator  func(maxMinutes int) time.Duration
	resolveBaseURLs func(ctx context.Context, configuredBaseURL string) api.Resolution
	mu              sync.Mutex
}

// New 将账号客户端的连接绑定到 ctx，ctx 应覆盖调度器的整个生命周期
func New(ctx context.Context, cfg *config.Config) (*Scheduler, error) {
	// 加载时区
	loc, err := cfg.Scheduler.GetLocation()
	if err != nil {
		return nil, fmt.Errorf("加载时区失败: %w", err)
	}

	// 创建定时任务，设置时区
	cronInstance := cron.New(cron.WithSeconds(), cron.WithLocation(loc))

	baseURLs := uniqueBaseURLs(api.Resolve(ctx, cfg.Server.BaseURL).BaseURLs)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger.Info("API 域名候选加载完成", "count", len(baseURLs), "primary", baseURLs[0])

	return &Scheduler{
		lifetime:        ctx,
		cron:            cronInstance,
		location:        loc,
		config:          cfg,
		clientMap:       make(map[string]*client.Client),
		baseURLs:        baseURLs,
		delayGenerator:  randomDelayDuration,
		resolveBaseURLs: api.Resolve,
	}, nil
}

// 老域名会陆续下线、远程配置里会放新的，只在启动时解析一次的话
// 常驻几个月后候选会慢慢全失效，最后只能靠重启救
func (s *Scheduler) refreshBaseURLs(ctx context.Context) {
	s.mu.Lock()
	resolve := s.resolveBaseURLs
	s.mu.Unlock()

	if resolve == nil {
		return
	}

	resolution := resolve(ctx, s.config.Server.BaseURL)
	if ctx.Err() != nil {
		return
	}
	if resolution.Degraded() {
		logger.Warn("本轮无 API 域名探活成功，沿用现有候选", "remote_config", resolution.Remote)
		return
	}

	baseURLs := uniqueBaseURLs(resolution.BaseURLs)

	s.mu.Lock()
	defer s.mu.Unlock()

	if equalBaseURLs(s.baseURLs, baseURLs) {
		return
	}

	logger.Info("API 域名候选已更新", "count", len(baseURLs), "primary", baseURLs[0])
	s.baseURLs = baseURLs
	for _, c := range s.clientMap {
		c.SetBaseURLs(baseURLs)
	}
}

func equalBaseURLs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *Scheduler) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	job := cron.FuncJob(func() {
		delay := s.getRandomDelay()
		if delay > 0 {
			logger.Info("添加随机延迟", "delay", delay)
		}
		if err := utils.Wait(ctx, delay); err != nil {
			return
		}

		taskCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()

		if err := s.RunOnce(taskCtx); err != nil && ctx.Err() == nil {
			logger.Error("定时任务执行失败", "error", err)
		}
	})
	_, err := s.cron.AddJob(s.config.Scheduler.Cron, cron.SkipIfStillRunning(cron.DefaultLogger)(job))
	if err != nil {
		return fmt.Errorf("添加定时任务失败: %w", err)
	}

	s.cron.Start()
	return nil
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

// Stop 停止接收新的调度并等待当前任务退出，调用前应取消传给 New 和 Start 的 context
func (s *Scheduler) Stop() {
	if s.cron != nil {
		<-s.cron.Stop().Done()
	}
}

func (s *Scheduler) RunOnce(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.refreshBaseURLs(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(s.config.Accounts))

	for _, account := range s.config.Accounts {
		if ctx.Err() != nil {
			break
		}
		if !account.Enabled {
			logger.Info("账号已禁用，跳过", "username", account.Username)
			continue
		}

		wg.Add(1)
		go func(acc config.Account) {
			defer wg.Done()
			if ctx.Err() != nil {
				return
			}

			c, err := s.getOrCreateClient(acc.Username)
			if err != nil {
				logger.Error("获取客户端失败", "username", acc.Username, "error", err)
				errCh <- err
				return
			}

			executor := task.NewExecutor(c, s.location)
			if err := executor.Execute(ctx, acc); err != nil {
				logger.Error("账号任务执行失败", "username", acc.Username, "error", err)
				errCh <- err
			}
		}(account)
	}

	wg.Wait()
	close(errCh)
	if err := ctx.Err(); err != nil {
		return err
	}

	// 收集错误
	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return fmt.Errorf("部分账号执行失败，错误数: %d", len(errs))
	}

	return nil
}

func (s *Scheduler) getOrCreateClient(username string) (*client.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if c, exists := s.clientMap[username]; exists {
		return c, nil
	}

	c, err := client.New(s.lifetime, s.config.Server.BaseURL, s.config.Server.GetTimeout(), username)
	if err != nil {
		return nil, fmt.Errorf("创建客户端失败: %w", err)
	}
	c.SetBaseURLs(s.baseURLs)
	if err := c.LoadCookies(); err != nil {
		logger.Debug("使用完整域名候选重新加载 cookies 失败", "username", username, "error", err)
	}

	s.clientMap[username] = c
	logger.Info("为账号创建新的客户端实例", "username", username)

	return c, nil
}

func uniqueBaseURLs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		// 这里只做兼容性规范化，不拒绝非法 URL；配置校验如需收紧，应单独改造 New 的错误返回契约。
		value = strings.TrimRight(strings.TrimSpace(value), "/")
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	if len(out) == 0 {
		out = []string{api.DefaultBaseURL}
	}
	return out
}
