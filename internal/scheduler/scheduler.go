package scheduler

import (
	"context"
	"fmt"
	"slices"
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
	domains         *client.DomainPool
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

	domains := client.NewDomainPool(api.Resolve(ctx, cfg.Server.BaseURL).BaseURLs)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logger.Info("API 域名候选加载完成", "base_urls", domains.Snapshot())

	return &Scheduler{
		lifetime:        ctx,
		cron:            cronInstance,
		location:        loc,
		config:          cfg,
		clientMap:       make(map[string]*client.Client),
		domains:         domains,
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

	switch {
	case resolution.Live:
		// 探活时已经记过日志
	case resolution.Remote:
		// 没探通不代表业务接口不可用，旧域名全部失效时还得靠新域名恢复
		logger.Warn("本轮无 API 域名探活成功，按远程配置增减候选")
	case len(s.domains.Snapshot()) == 0:
		logger.Warn("远程域名配置未取到且无 API 域名探活成功，暂时采用未经验证的候选")
	default:
		logger.Warn("远程域名配置未取到且无 API 域名探活成功，沿用现有候选")
		return
	}

	before := s.domains.Snapshot()
	candidates := resolution.BaseURLs
	if !resolution.Remote {
		// 没取到远程配置时，不在解析结果里不代表域名已撤下
		candidates = slices.Concat(candidates, before)
	}
	s.domains.Merge(candidates)
	if resolution.Live {
		s.domains.Promote(resolution.BaseURLs[0])
	}
	if after := s.domains.Snapshot(); !slices.Equal(before, after) {
		logger.Info("API 域名候选已更新", "base_urls", after)
	}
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

	c, err := client.New(s.lifetime, s.domains, s.config.Server.GetTimeout(), username)
	if err != nil {
		return nil, fmt.Errorf("创建客户端失败: %w", err)
	}

	s.clientMap[username] = c
	logger.Info("为账号创建新的客户端实例", "username", username)

	return c, nil
}
