package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Accounts  []Account       `yaml:"accounts"`
	Scheduler SchedulerConfig `yaml:"scheduler"`
	Log       LogConfig       `yaml:"log"`
}

type ServerConfig struct {
	BaseURL string `yaml:"base_url"`
	Timeout int    `yaml:"timeout"` // 超时时间（秒）
}

type Account struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	Enabled  bool   `yaml:"enabled"`
}

type SchedulerConfig struct {
	Cron        string `yaml:"cron"`
	Timezone    string `yaml:"timezone"`
	RandomDelay *int   `yaml:"random_delay"`
}

type LogConfig struct {
	Level      string `yaml:"level"`
	File       string `yaml:"file"`
	MaxSize    int    `yaml:"max_size"`
	MaxBackups int    `yaml:"max_backups"`
}

// Load 读取配置并补上默认值，第二个返回值是不影响启动、但很可能写错了的地方
func Load(path string) (*Config, []string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("读取配置文件失败: %w", err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	if cfg.Server.Timeout < 0 {
		return nil, nil, fmt.Errorf("server.timeout 不能是负数: %d", cfg.Server.Timeout)
	}

	// 设置默认值
	if cfg.Server.Timeout == 0 {
		cfg.Server.Timeout = 30
	}
	if cfg.Scheduler.Timezone == "" {
		cfg.Scheduler.Timezone = "Asia/Shanghai"
	}
	if cfg.Scheduler.RandomDelay == nil {
		defaultDelay := 30 // 默认 30 分钟随机延迟
		cfg.Scheduler.RandomDelay = &defaultDelay
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}

	// 注意：YAML 解析时，如果 enabled 字段不存在，bool 默认为 false
	// 无法区分"未设置"和"设置为 false"，建议在配置文件中明确设置 enabled 字段

	warnings := unknownFields(data)
	if !cfg.hasEnabledAccount() {
		warnings = append(warnings, "没有启用的账号，不会执行签到")
	}
	return &cfg, warnings, nil
}

// 配置可能来自其他版本，多出的字段只列出来，不影响启动
func unknownFields(data []byte) []string {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)

	var typeErr *yaml.TypeError
	if err := decoder.Decode(&Config{}); !errors.As(err, &typeErr) {
		return nil
	}
	warnings := make([]string, 0, len(typeErr.Errors))
	for _, message := range typeErr.Errors {
		// 格式是 line 3: field name not found in type config.Config
		line, detail, _ := strings.Cut(strings.TrimPrefix(message, "line "), ": ")
		// 账号写在一行里时，漏了空格或引号会把密码当成字段名，不能输出
		if strings.HasSuffix(detail, "config.Account") {
			warnings = append(warnings, fmt.Sprintf("第 %s 行的账号里有无法识别的字段，检查字段名、冒号后的空格和密码的引号", line))
			continue
		}
		name, _, _ := strings.Cut(strings.TrimPrefix(detail, "field "), " not found in type ")
		warnings = append(warnings, fmt.Sprintf("第 %s 行的字段 %s 无法识别", line, name))
	}
	return warnings
}

func (c *Config) hasEnabledAccount() bool {
	return slices.ContainsFunc(c.Accounts, func(account Account) bool { return account.Enabled })
}

// GetTimeout 获取超时时间
func (s *ServerConfig) GetTimeout() time.Duration {
	return time.Duration(s.Timeout) * time.Second
}

// GetLocation 获取时区
func (s *SchedulerConfig) GetLocation() (*time.Location, error) {
	return time.LoadLocation(s.Timezone)
}
