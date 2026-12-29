package client

import (
	"net/url"
	"slices"
	"strings"
	"sync"
)

// DomainPool 是 API 域名候选和请求顺序的唯一来源，可以由多个 Client 并发共用
// 它只在内部加锁，不调用外部代码
type DomainPool struct {
	mu        sync.Mutex
	baseURLs  []string // 已规范化、去重，排在前面的先请求
	confirmed string   // 最后一个业务请求成功的域名，还没有时为空，否则一定在 baseURLs 里
}

func NewDomainPool(baseURLs []string) *DomainPool {
	return &DomainPool{baseURLs: normalizeBaseURLs(baseURLs)}
}

// Snapshot 返回当前顺序的副本
func (p *DomainPool) Snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return slices.Clone(p.baseURLs)
}

// Merge 保持现有顺序，去掉不在 baseURLs 里的域名并把新域名追加到后面
// 最后一个 Confirm 过的域名可能是唯一能用的，不在 baseURLs 里也保留，所以结果最多比 baseURLs 多一个
func (p *DomainPool) Merge(baseURLs []string) {
	resolved := normalizeBaseURLs(baseURLs)

	p.mu.Lock()
	defer p.mu.Unlock()

	merged := make([]string, 0, len(resolved)+1)
	for _, baseURL := range p.baseURLs {
		if baseURL == p.confirmed || slices.Contains(resolved, baseURL) {
			merged = append(merged, baseURL)
		}
	}
	for _, baseURL := range resolved {
		if !slices.Contains(merged, baseURL) {
			merged = append(merged, baseURL)
		}
	}
	p.baseURLs = merged
}

// Promote 把 baseURL 移到最前，忽略不在池里的域名
func (p *DomainPool) Promote(baseURL string) {
	baseURL = normalizeBaseURL(baseURL)

	p.mu.Lock()
	defer p.mu.Unlock()

	p.moveToFrontLocked(baseURL)
}

// Confirm 在业务请求成功后调用，把 baseURL 移到最前，并在后续 Merge 中保留它，忽略不在池里的域名
func (p *DomainPool) Confirm(baseURL string) {
	baseURL = normalizeBaseURL(baseURL)

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.moveToFrontLocked(baseURL) {
		p.confirmed = baseURL
	}
}

// moveToFrontLocked 返回 baseURL 是否在池里，调用方必须持有锁
func (p *DomainPool) moveToFrontLocked(baseURL string) bool {
	i := slices.Index(p.baseURLs, baseURL)
	if i < 0 {
		return false
	}
	p.baseURLs = slices.Insert(slices.Delete(p.baseURLs, i, i+1), 0, baseURL)
	return true
}

// Demote 把 baseURL 移到最后，忽略不在池里的域名
func (p *DomainPool) Demote(baseURL string) {
	baseURL = normalizeBaseURL(baseURL)

	p.mu.Lock()
	defer p.mu.Unlock()

	if i := slices.Index(p.baseURLs, baseURL); i >= 0 {
		p.baseURLs = append(slices.Delete(p.baseURLs, i, i+1), baseURL)
	}
}

func normalizeBaseURLs(values []string) []string {
	baseURLs := make([]string, 0, len(values))
	for _, value := range values {
		if baseURL := normalizeBaseURL(value); baseURL != "" && !slices.Contains(baseURLs, baseURL) {
			baseURLs = append(baseURLs, baseURL)
		}
	}
	return baseURLs
}

// 只统一写法，不校验 URL 是否合法，非法域名会在请求时失败并后移
// 同一个主机的大小写和默认端口写法不同时算一个域名，否则它自己就能凑满两次拒绝
func normalizeBaseURL(value string) string {
	value = strings.TrimRight(strings.TrimSpace(value), "/")
	u, err := url.Parse(value)
	if err != nil || u.Host == "" {
		return value
	}

	u.Host = strings.ToLower(u.Host)
	switch u.Scheme {
	case "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	case "http":
		u.Host = strings.TrimSuffix(u.Host, ":80")
	}
	return u.String()
}
