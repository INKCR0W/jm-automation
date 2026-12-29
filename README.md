# jm-automation

[![CI](https://github.com/INKCR0W/jm-automation/actions/workflows/ci.yml/badge.svg)](https://github.com/INKCR0W/jm-automation/actions/workflows/ci.yml)
[![Release](https://github.com/INKCR0W/jm-automation/actions/workflows/release.yml/badge.svg)](https://github.com/INKCR0W/jm-automation/actions/workflows/release.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/INKCR0W/jm-automation)](https://goreportcard.com/report/github.com/INKCR0W/jm-automation)
[![License](https://img.shields.io/github/license/INKCR0W/jm-automation)](LICENSE)
[![GitHub release](https://img.shields.io/github/v/release/INKCR0W/jm-automation)](https://github.com/INKCR0W/jm-automation/releases)

禁漫天堂自动签到工具，支持多账号管理和定时任务。

## 功能

- 自动登录和每日签到
- 多账号支持
- 定时任务调度
- 随机延迟
- 失败账号当天自动补跑
- Docker 部署

## 致谢

- 签到相关逻辑参考了 [Breeze](https://github.com/breeze-project-org/Breeze) 及其[禁漫插件](https://github.com/deretame/Breeze-plugin-JmComic)的实现思路，特此致谢。
- 接口签名与域名探活逻辑参考了 [JMComic-qt](https://github.com/tonquer/JMComic-qt) 项目，特此致谢。

## 快速开始

### 下载

#### 稳定版本（推荐）
下载[最新稳定版本](https://github.com/INKCR0W/jm-automation/releases/latest)。

#### 开发版本
从[开发版本下载页](https://github.com/INKCR0W/jm-automation/releases/tag/pre-release)下载最近一次成功发布的 main 构建。

### 本地运行

从源码编译需要 Go 1.27 或以上版本。使用 Go 1.27 构建的 macOS 二进制需要 macOS 13 或以上版本。

1. 克隆项目

```bash
git clone https://github.com/INKCR0W/jm-automation.git
cd jm-automation
```

2. 配置文件

复制配置模板并修改：

```bash
cp config.example.yaml config.yaml
```

编辑 `config.yaml`，填入你的账号信息：

```yaml
accounts:
  - username: "your_username"
    password: "your_password"
    enabled: true
```

3. 运行

```bash
# 编译
go build -o jm-automation cmd/jm-automation/main.go

# 立即执行一次
./jm-automation -once

# 启动定时任务
./jm-automation
```

### Docker Compose（推荐）

1. 准备配置文件

```bash
cp config.example.yaml config.yaml
# 编辑 config.yaml，填入账号信息
```

2. 启动服务

```bash
docker-compose up -d
```

3. 查看日志

```bash
docker-compose logs -f
```

4. 停止服务

```bash
docker-compose down
```

5. 升级

镜像在本地构建，更新代码后要加 `--build`，否则仍会运行旧镜像：

```bash
git pull
docker-compose up -d --build
```

### Docker 手动部署

1. 构建镜像

```bash
docker build -t jm-automation .
```

2. 运行容器

```bash
docker run -d \
  --name jm-automation \
  --restart unless-stopped \
  -e TZ=Asia/Shanghai \
  -v $(pwd)/config.yaml:/app/config.yaml:ro \
  -v $(pwd)/logs:/app/logs \
  -v $(pwd)/data:/app/data \
  jm-automation
```

升级时重新构建镜像，用 `docker rm -f jm-automation` 删除旧容器，再执行上面的命令。

### 登录状态

登录状态保存在工作目录的 `data/cookies` 下，重启后可以继续使用。Docker 部署没有挂载 `data` 时，重建容器后会重新登录。这些文件相当于登录凭证，不要分享或提交到仓库。

## 配置说明

```yaml
server:
  base_url: "https://www.cdnutc.cc"    # 优先使用的 API 地址，失效时会自动切换
  timeout: 30                          # 请求超时（秒）

accounts:
  - username: "user1"
    password: "pass1"
    enabled: true                      # 必须设置为 true
  - username: "user2"
    password: "pass2"
    enabled: false                     # 禁用此账号

scheduler:
  cron: "0 0 9 * * *"                  # 每天 9:00 执行
  timezone: "Asia/Shanghai"            # 时区
  random_delay: 30                     # 随机延迟（分钟），0 表示不延迟

log:
  level: "info"                        # 日志级别
  file: "logs/app.log"
  max_size: 100                        # 单个日志文件大小（MB）
  max_backups: 7                       # 保留日志文件数量
```

### Cron 表达式

格式：`秒 分 时 日 月 周`

常用示例：
- `0 0 9 * * *` - 每天 9:00
- `0 30 8 * * *` - 每天 8:30
- `0 0 */6 * * *` - 每 6 小时
- `0 0 0 * * 1` - 每周一 0:00

### 随机延迟

`random_delay` 配置项用于在定时任务触发后添加随机延迟，模拟人工操作：
- 设置为 `30` 表示在触发时间后 0-30 分钟内随机执行
- 设置为 `0` 表示立即执行，不添加延迟
- 例如 cron 设置为 9:00，random_delay 为 30，则实际执行时间在 9:00-9:30 之间

上一轮仍在随机等待或执行时，新的 cron 触发会被跳过。主机休眠错过触发时间时，醒来后一分钟内触发一次，错过几次都只触发一次。

收到退出信号后，调度器取消当前任务，关闭账号客户端连接并等待定时任务退出。独立请求取消或超时后，正在进行的 HTTP/2 重拨仍可能等到传输层的重拨超时。

### 失败补跑

定时任务执行完后，每隔 30 分钟补跑一次仍失败的账号，最多 3 次。补跑没有随机延迟，直接用密码重新登录，不检查已保存的登录状态。

出现以下情况时不再补跑，仍失败的账号会记录在一条 ERROR 日志里：
- 3 次补跑都已用完
- 到补跑时间时，按 `timezone` 时区已经不是本轮开始执行的那一天
- 到补跑时间时，已经到了下一次 cron 触发时间，由下一轮正常执行处理

补跑正在执行时到来的 cron 触发不会被跳过，补跑结束后会马上触发。`-once` 不补跑，程序重启后也不会接着补跑。

## 命令行参数

```bash
./jm-automation -h

  -config string
        配置文件路径 (default "config.yaml")
  -once
        立即执行一次任务
  -version
        显示版本信息
```

## 项目结构

```
.
├── cmd/jm-automation/     # 主程序入口
├── internal/
│   ├── api/              # API 接口
│   ├── client/           # HTTP 客户端
│   ├── config/           # 配置管理
│   ├── logtest/          # 供测试检查日志
│   ├── scheduler/        # 任务调度
│   └── task/             # 任务执行
├── pkg/
│   ├── crypto/           # 加密工具
│   ├── logger/           # 日志
│   └── utils/            # 工具函数
└── config.example.yaml   # 配置模板
```

## 开发

```bash
# 安装依赖
go mod download

# 运行
go run cmd/jm-automation/main.go -once

# 编译
go build -o jm-automation cmd/jm-automation/main.go
```

## License

GPL-3.0

本项目采用 GNU General Public License v3.0 开源协议。

这意味着：
- 你可以自由使用、修改和分发本项目
- 如果你修改或基于本项目创建衍生作品，必须同样使用 GPL-3.0 协议开源
- 必须保留原作者的版权声明和许可证声明
- 不提供任何担保

详见 [LICENSE](LICENSE) 文件。
