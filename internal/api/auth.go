package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/INKCR0W/jm-automation/internal/client"
	"github.com/INKCR0W/jm-automation/pkg/logger"
)

type AuthAPI struct {
	client *client.Client
	avs    string
	userID string
}

func NewAuthAPI(c *client.Client) *AuthAPI {
	return &AuthAPI{client: c}
}

// Login 登录接口，如果已有有效的 cookies 则跳过登录
func (a *AuthAPI) Login(ctx context.Context, username, password string) (*LoginData, error) {
	if loginData, ok := a.tryUseCachedSession(ctx, username); ok {
		return loginData, nil
	}

	return a.LoginWithPassword(ctx, username, password)
}

func (a *AuthAPI) tryUseCachedSession(ctx context.Context, account string) (*LoginData, bool) {
	if !a.client.HasValidCookies() {
		return nil, false
	}

	cachedUserID := a.client.GetUserID()
	cachedUsername := a.client.GetUsername()
	if cachedUserID == "" || cachedUsername == "" {
		logger.Info("缺少缓存的用户信息，重新登录")
		return nil, false
	}
	logger.Info("检测到有效的登录状态，尝试使用已保存的 cookies")

	// 尝试调用一个需要登录的轻量级接口来验证登录状态。
	ts := time.Now().UnixMilli()
	var rejection *client.RejectionError
	resp, err := a.client.GetWithToken(ctx, "/favorite?page=1&folder_id=0&o=mr", ts, AppVersion, func(resp *client.Response) error {
		_, err := a.client.DecryptResponse(resp, ts)
		if err != nil {
			errors.As(err, &rejection)
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("验证登录状态返回 HTTP 错误 (status=%d)", resp.StatusCode)
		}
		return nil
	})
	// 拒绝和接受都可能是域名误报，误信拒绝时重新登录通常就能恢复，误信接受会让后面的请求都失败
	if err == nil && rejection != nil {
		err = rejection
	}
	if err != nil {
		logger.Info("已保存的登录状态无效，重新登录", "error", err)
		return nil, false
	}

	a.avs = a.client.CookieValue(resp.RequestURL, "AVS")
	a.userID = cachedUserID
	logger.Info("使用已保存的登录状态成功", "account", account, "uid", cachedUserID, "username", cachedUsername)

	return &LoginData{
		UID:      cachedUserID,
		Username: cachedUsername,
	}, true
}

// LoginWithPassword 直接用密码登录，不验证已保存的登录状态
// 旧登录状态在请求前就作废，登录失败也不恢复
func (a *AuthAPI) LoginWithPassword(ctx context.Context, username, password string) (*LoginData, error) {
	ts := time.Now().UnixMilli()

	formData := map[string]string{
		"username":       username,
		"password":       password,
		"login_remember": "on",
		"id_remember":    "on",
		"submit_login":   "1",
	}

	// 旧登录状态可能已经失效，带着它登录有被上游拒绝或返回旧会话的风险
	a.client.ForgetLogin()

	logger.Info("开始登录", "username", username)

	var loginData LoginData
	resp, err := a.client.PostFormWithToken(ctx, PathLogin, formData, ts, AppVersion, func(resp *client.Response) error {
		plaintext, err := a.client.DecryptResponse(resp, ts)
		if err != nil {
			return err
		}
		loginData, err = parseLoginResponse(plaintext, username)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("登录请求失败: %w", err)
	}

	a.applyLoginSession(loginData, resp.RequestURL)
	logger.Info("登录成功", "account", username, "uid", loginData.UID, "username", loginData.Username, "user_level", loginData.Level)
	return &loginData, nil
}

func parseLoginResponse(plaintext, fallbackUsername string) (LoginData, error) {
	var loginData LoginData
	if err := json.Unmarshal([]byte(plaintext), &loginData); err != nil {
		return LoginData{}, fmt.Errorf("解析登录数据失败: %w", err)
	}

	if loginData.UID == "" {
		return LoginData{}, fmt.Errorf("登录响应中缺少用户ID")
	}
	if loginData.Username == "" {
		loginData.Username = loginData.Nickname
	}
	if loginData.Username == "" {
		loginData.Username = fallbackUsername
	}

	return loginData, nil
}

func (a *AuthAPI) applyLoginSession(loginData LoginData, source *url.URL) {
	a.avs = loginData.S
	a.userID = loginData.UID

	a.client.SetLoginAVS(source, a.avs)

	if loginData.JWTToken != "" {
		a.client.SetJWTToken(loginData.JWTToken)
	}

	a.client.SetUserInfo(loginData.UID, loginData.Username)
}

func (a *AuthAPI) GetUserID() string {
	return a.userID
}

func (a *AuthAPI) GetAVS() string {
	return a.avs
}
