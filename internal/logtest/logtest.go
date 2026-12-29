// Package logtest 供测试检查日志内容
package logtest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/INKCR0W/jm-automation/internal/config"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

// Capture 把 level 及以上的全局日志写到临时文件，返回的函数每次读取上次之后新增的内容
// 它修改全局状态，不能用在并行测试里；测试结束后日志级别设为 error
func Capture(t *testing.T, level string) func() string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "test.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = logFile
	err = logger.Init(config.LogConfig{Level: level})
	os.Stdout = stdout
	t.Cleanup(func() {
		if initErr := logger.Init(config.LogConfig{Level: "error"}); initErr != nil {
			t.Error(initErr)
		}
		if closeErr := logFile.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	var consumed int
	return func() string {
		t.Helper()
		content, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		added := string(content[consumed:])
		consumed = len(content)
		return added
	}
}
