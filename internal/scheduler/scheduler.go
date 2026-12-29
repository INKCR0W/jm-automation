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
)

type Scheduler struct {
	lifetime        context.Context
	location        *time.Location
	config          *config.Config
	clientMap       map[string]*client.Client
	domains         *client.DomainPool
	now             func() time.Time
	delayGenerator  func(maxMinutes int) time.Duration
	resolveBaseURLs func(ctx context.Context, configuredBaseURL string) api.Resolution
	cancelLoop      context.CancelFunc
	loopStopped     chan struct{} // 触发循环退出后关闭
	mu              sync.Mutex
}

// New 将账号客户端的连接绑定到 ctx，ctx 应覆盖调度器的整个生命周期
// 它不访问网络，域名池由每轮任务开头的刷新填充
func New(ctx context.Context, cfg *config.Config) (*Scheduler, error) {
	// 加载时区
	loc, err := cfg.Scheduler.GetLocation()
	if err != nil {
		return nil, fmt.Errorf("加载时区失败: %w", err)
	}

	return &Scheduler{
		lifetime:        ctx,
		location:        loc,
		config:          cfg,
		clientMap:       make(map[string]*client.Client),
		domains:         client.NewDomainPool(nil),
		now:             time.Now,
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

// RunOnce 执行一轮所有启用的账号，失败的账号不会补跑
func (s *Scheduler) RunOnce(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	failed := s.runRound(ctx, s.enabledAccounts(), task.ReuseSession)
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("部分账号执行失败，错误数: %d", len(failed))
	}
	return nil
}

func (s *Scheduler) enabledAccounts() []config.Account {
	var accounts []config.Account
	for _, account := range s.config.Accounts {
		if !account.Enabled {
			logger.Info("账号已禁用，跳过", "username", account.Username)
			continue
		}
		accounts = append(accounts, account)
	}
	return accounts
}

// runRound 刷新域名后并发执行 accounts，返回失败的账号，ctx 结束时没执行完的也算失败
func (s *Scheduler) runRound(ctx context.Context, accounts []config.Account, mode task.LoginMode) []config.Account {
	s.refreshBaseURLs(ctx)
	if ctx.Err() != nil {
		return accounts
	}

	var wg sync.WaitGroup
	hasFailed := make([]bool, len(accounts))
	for i, account := range accounts {
		wg.Go(func() {
			hasFailed[i] = s.runAccount(ctx, account, mode) != nil
		})
	}
	wg.Wait()

	var failed []config.Account
	for i, account := range accounts {
		if hasFailed[i] {
			failed = append(failed, account)
		}
	}
	return failed
}

func (s *Scheduler) runAccount(ctx context.Context, account config.Account, mode task.LoginMode) error {
	c, err := s.getOrCreateClient(account.Username)
	if err != nil {
		logger.Error("获取客户端失败", "username", account.Username, "error", err)
		return err
	}
	if err := task.NewExecutor(c, s.location).Execute(ctx, account, mode); err != nil {
		logger.Error("账号任务执行失败", "username", account.Username, "error", err)
		return err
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
