package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // 没有系统时区数据的机器也能识别配置里的时区

	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/internal/scheduler"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	os.Exit(run())
}

func run() int {
	var (
		configPath  = flag.String("config", "config.yaml", "配置文件路径")
		showVersion = flag.Bool("version", false, "显示版本信息")
		runOnce     = flag.Bool("once", false, "立即执行一次任务")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("jm-automation %s (built at %s)\n", version, buildTime)
		return 0
	}

	// 加载配置
	cfg, configWarnings, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
		return 1
	}

	// 初始化日志
	if logErr := logger.Init(cfg.Log); logErr != nil {
		fmt.Fprintf(os.Stderr, "初始化日志失败: %v\n", logErr)
		return 1
	}
	defer logger.Sync()

	logger.Info("程序启动", "version", version, "config", *configPath)
	for _, warning := range configWarnings {
		logger.Warn("配置可能有误", "config", *configPath, "detail", warning)
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopSignals()

	// 创建调度器
	sched, err := scheduler.New(ctx, cfg)
	if err != nil {
		logger.Error("创建调度器失败", "error", err)
		return 1
	}

	if *runOnce {
		// 立即执行一次
		logger.Info("执行一次性任务")
		if err := sched.RunOnce(ctx); err != nil {
			logger.Error("任务执行失败", "error", err)
			return 1
		}
		logger.Info("任务执行完成")
		return 0
	}

	// 启动定时任务
	if err := sched.Start(ctx); err != nil {
		logger.Error("启动调度器失败", "error", err)
		return 1
	}

	readyFile := os.Getenv("JM_SCHEDULER_READY_FILE")
	exitCode := 0
	if readyFile != "" && ctx.Err() == nil {
		if err := os.WriteFile(readyFile, nil, 0600); err != nil {
			logger.Error("写入调度器就绪标记失败", "error", err)
			exitCode = 1
			stopSignals()
		}
	}
	if ctx.Err() == nil {
		logger.Info("调度器已启动，等待执行...")
	}
	<-ctx.Done()
	stopSignals()

	if readyFile != "" {
		if err := os.Remove(readyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Error("清理调度器就绪标记失败", "error", err)
			exitCode = 1
		}
	}
	logger.Info("正在关闭调度器...")
	sched.Stop()
	logger.Info("程序已退出")
	return exitCode
}
