package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/pkg/crypto"
	"github.com/INKCR0W/jm-automation/pkg/logger"
	"golang.org/x/net/idna"
)

type hostConfig struct {
	Server []string `json:"Server"`
	// 每项形如 ["www.example.net", "線路1"]，第一个才是域名，一般是 Server 的超集
	JM3Server [][]string `json:"jm3_Server"`
}

func (c hostConfig) domains() []string {
	domains := make([]string, 0, len(c.Server)+len(c.JM3Server))
	domains = append(domains, c.Server...)
	for _, entry := range c.JM3Server {
		if len(entry) > 0 {
			domains = append(domains, entry[0])
		}
	}
	return domains
}

const settingProbeTimeout = 8 * time.Second

var hostConfigNoise = regexp.MustCompile(`[^A-Za-z0-9+/=]`)
var remoteHostDNSLength = idna.New(idna.VerifyDNSLength(true))

// 探活是串行的，候选一多会把整轮任务的时间预算吃光
const maxProbedCandidates = 5

type Resolution struct {
	BaseURLs []string
	Remote   bool // 远程配置是不是真取到了
	Live     bool // 有没有域名探活通过，有的话它排在 BaseURLs 第一位
}

// 配置里的域名也要探活，域名不定期下线，失效的排在第一位会让第一次请求白等一次超时
func Resolve(ctx context.Context, configuredBaseURL string) Resolution {
	dynamic, remote := resolveDynamicBaseURLs(ctx)

	candidates := make([]string, 0, len(dynamic)+1)
	if u := normalizeBaseURL(configuredBaseURL); u != "" {
		candidates = append(candidates, u)
	}
	candidates = append(candidates, dynamic...)
	candidates = uniqueStrings(candidates)

	ordered, live := promoteLiveBaseURL(ctx, candidates)
	return Resolution{BaseURLs: ordered, Remote: remote, Live: live}
}

func ResolveDynamicBaseURLs(ctx context.Context) []string {
	urls, _ := resolveDynamicBaseURLs(ctx)
	return urls
}

// bool 表示远程配置是不是真取到了
func resolveDynamicBaseURLs(ctx context.Context) ([]string, bool) {
	urls, err := fetchHostConfig(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("获取远程域名配置失败，使用内置域名", "error", err)
		}
		return fallbackBaseURLs(), false
	}

	return uniqueStrings(append(urls, fallbackBaseURLs()...)), true
}

func decodeHostConfig(raw string) ([]string, error) {
	compact := hostConfigNoise.ReplaceAllString(raw, "")
	key := crypto.MD5Hex(HostConfigSecret)
	plaintext, err := crypto.DecodeBase64ECBPKCS7(compact, key)
	if err != nil {
		return nil, fmt.Errorf("解密远程域名配置失败: %w", err)
	}

	var cfg hostConfig
	if err := json.Unmarshal([]byte(plaintext), &cfg); err != nil {
		return nil, fmt.Errorf("解析远程域名配置失败: %w", err)
	}

	domains := cfg.domains()
	urls := make([]string, 0, len(domains))
	for _, domain := range domains {
		if baseURL := normalizeRemoteBaseURL(domain); baseURL != "" {
			urls = append(urls, baseURL)
		}
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("远程域名配置缺少有效域名")
	}
	return urls, nil
}

// 域名池为空时会直接采用这里返回的顺序，所以探挂的排到没试过的后面，免得逐个等超时
func promoteLiveBaseURL(ctx context.Context, candidates []string) ([]string, bool) {
	probed := min(len(candidates), maxProbedCandidates)
	for i, baseURL := range candidates {
		if ctx.Err() != nil {
			return candidates, false
		}
		if i >= maxProbedCandidates {
			logger.Warn("达到探活上限，剩余候选不再探活",
				"probed", i, "remaining", len(candidates)-i)
			break
		}

		err := probeSetting(ctx, baseURL)
		if ctx.Err() != nil {
			return candidates, false
		}
		if err != nil {
			logger.Warn("API 域名探活失败", "base_url", baseURL, "error", err)
			continue
		}

		logger.Info("API 域名探活成功", "base_url", baseURL)
		if i == 0 {
			return candidates, true
		}

		promoted := make([]string, 0, len(candidates))
		promoted = append(promoted, baseURL)
		promoted = append(promoted, candidates[i+1:]...)
		promoted = append(promoted, candidates[:i]...)
		return promoted, true
	}

	logger.Warn("探活过的 API 域名都失败", "probed", probed, "count", len(candidates))
	return slices.Concat(candidates[probed:], candidates[:probed]), false
}

// 这个接口签名跟业务接口不一样：时间戳用秒，token 用 AppDataSecret 而不是版本号
func probeSetting(ctx context.Context, baseURL string) error {
	tsSec := time.Now().Unix()
	token, tokenparam := crypto.TokenAndTokenParamWithSeed(tsSec, AppVersion, crypto.AppDataSecret)

	probeCtx, cancel := context.WithTimeout(ctx, settingProbeTimeout)
	defer cancel()

	probeClient, err := client.NewEphemeral(probeCtx, client.NewDomainPool([]string{baseURL}), settingProbeTimeout)
	if err != nil {
		return err
	}

	path := fmt.Sprintf("%s?app_img_shunt=1&t=%d", PathSetting, tsSec)
	_, err = probeClient.Get(probeCtx, path, map[string]string{
		"token":      token,
		"tokenparam": tokenparam,
	}, func(resp *client.Response) error {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("status=%d", resp.StatusCode)
		}
		plaintext, decryptErr := probeClient.DecryptResponse(resp, tsSec)
		if decryptErr != nil {
			return fmt.Errorf("解析探活响应失败: %w", decryptErr)
		}
		warnVersionMismatch(plaintext)
		return nil
	})
	return err
}

// 版本不同暂时不影响请求，但上游随时可能停止支持旧版本，所以只提醒，不算探活失败
func warnVersionMismatch(plaintext string) {
	var setting struct {
		AppVersion string `json:"jm3_version"`
	}
	if err := json.Unmarshal([]byte(plaintext), &setting); err != nil {
		logger.Warn("读取上游 APP 版本失败", "error", err)
		return
	}
	if setting.AppVersion != "" && setting.AppVersion != AppVersion {
		logger.Warn("上游 APP 版本与本程序使用的不同", "upstream_version", setting.AppVersion, "app_version", AppVersion)
	}
}

func fetchHostConfig(ctx context.Context) ([]string, error) {
	httpClient := &http.Client{Timeout: 8 * time.Second}
	var lastErr error

	for _, configURL := range HostConfigURLs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, configURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "jm-automation")

		resp, err := httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}

		body, readErr := io.ReadAll(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil {
			logger.Debug("关闭远程域名配置响应失败", "error", closeErr)
		}
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("status=%d url=%s", resp.StatusCode, configURL)
			continue
		}
		urls, err := decodeHostConfig(string(body))
		if err != nil {
			lastErr = fmt.Errorf("url=%s: %w", configURL, err)
			continue
		}
		return urls, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("远程域名配置不可用")
	}
	return nil, lastErr
}

func fallbackBaseURLs() []string {
	urls := make([]string, 0, len(DomainAPIList))
	for _, domain := range DomainAPIList {
		if u := normalizeBaseURL(domain); u != "" {
			urls = append(urls, u)
		}
	}
	return uniqueStrings(urls)
}

func normalizeBaseURL(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
		value = "https://" + value
	}
	return strings.TrimRight(value, "/")
}

func normalizeRemoteBaseURL(raw string) string {
	u, parseErr := url.Parse(normalizeBaseURL(raw))
	if parseErr != nil || u.Hostname() == "" || u.User != nil || u.Path != "" ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}

	port := u.Port()
	if port != "" {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return ""
		}
	}

	hostname := u.Hostname()
	bracketed := strings.HasPrefix(u.Host, "[")
	if ip, err := netip.ParseAddr(hostname); err == nil {
		if bracketed != ip.Is6() {
			return ""
		}
		return u.String()
	}
	if bracketed {
		return ""
	}

	asciiHost, err := idna.Lookup.ToASCII(hostname)
	if err != nil {
		return ""
	}
	// IDNA 会把 Unicode 分隔符转换为点，再去掉表示绝对域名的单个根点进行校验
	name := strings.TrimSuffix(asciiHost, ".")
	if strings.HasSuffix(name, ".") || strings.Trim(name, "0123456789.") == "" {
		return ""
	}
	if _, lengthErr := remoteHostDNSLength.ToASCII(name); lengthErr != nil {
		return ""
	}
	u.Host = asciiHost
	if port != "" {
		u.Host = net.JoinHostPort(asciiHost, port)
	}
	return u.String()
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
