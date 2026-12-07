package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 百度 OAuth 2.0 端点。基址默认 https://openapi.baidu.com，可在配置里覆盖。
const (
	pathAuthorize   = "/oauth/2.0/authorize"
	pathToken       = "/oauth/2.0/token"
	pathDeviceCode  = "/oauth/2.0/device/code"
	grantDeviceCode = "device_token"
	grantAuthCode   = "authorization_code"
	grantRefresh    = "refresh_token"

	// respTypeDeviceCode 是申请设备码时的 response_type 取值。
	respTypeDeviceCode = "device_code"
)

// 设备码轮询期间百度在响应体 `error` 字段里返回的取值。
//
// ⚠️ 百度用的是 authorization_declined 而不是 OAuth 标准草案里的
// access_denied；错误信息在 `error` 字段（伴随 error_description），
// 不是 error_code，也不是 errno。
const (
	oauthErrPending      = "authorization_pending"
	oauthErrSlowDown     = "slow_down"
	oauthErrExpired      = "expired_token"
	oauthErrDeclined     = "authorization_declined"
	oauthErrDenied       = "access_denied"
	oauthErrInvalidGrant = "invalid_grant"
)

// Token 是一次 OAuth 授权的结果。
type Token struct {
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	ExpiresIn     int64  `json:"expires_in"`
	Scope         string `json:"scope"`
	SessionKey    string `json:"session_key,omitempty"`
	SessionSecret string `json:"session_secret,omitempty"`

	// ObtainedAt / ExpiresAt 由本地维护，用于判断何时需要刷新。
	ObtainedAt time.Time `json:"obtained_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	// Account 记录授权账号，便于确认"这台机器登的是哪个网盘"。
	Account string `json:"account,omitempty"`
}

// finalize 在拿到令牌响应后补齐本地字段。
func (t *Token) finalize() {
	now := time.Now()
	t.ObtainedAt = now
	if t.ExpiresIn > 0 {
		// 提前 5 分钟视为过期，避免在请求途中刚好失效。
		t.ExpiresAt = now.Add(time.Duration(t.ExpiresIn)*time.Second - 5*time.Minute)
		if t.ExpiresAt.Before(now) {
			t.ExpiresAt = now.Add(time.Duration(t.ExpiresIn) * time.Second)
		}
	}
}

// Expired 判断令牌是否已过期（含安全余量）。
func (t *Token) Expired() bool {
	if t == nil || t.AccessToken == "" {
		return true
	}
	if t.ExpiresAt.IsZero() {
		return false
	}
	return time.Now().After(t.ExpiresAt)
}

// Remaining 返回剩余有效期，已过期返回 0。
func (t *Token) Remaining() time.Duration {
	if t == nil || t.ExpiresAt.IsZero() {
		return 0
	}
	d := time.Until(t.ExpiresAt)
	if d < 0 {
		return 0
	}
	return d
}

// TokenStore 负责令牌的持久化。
type TokenStore interface {
	Load() (*Token, error)
	Save(*Token) error
	Path() string
}

// FileTokenStore 把令牌存成一个 0600 权限的 JSON 文件。
//
// 单独存放（而不是塞进 config.yaml）的好处：config.yaml 可以交给
// 配置管理工具分发，令牌文件则严格留在机器上。
type FileTokenStore struct {
	path string
	mu   sync.Mutex
}

// NewFileTokenStore 创建文件令牌存储。
func NewFileTokenStore(path string) (*FileTokenStore, error) {
	if path == "" {
		return nil, errors.New("baidu: 令牌文件路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("baidu: 创建令牌目录失败: %w", err)
	}
	return &FileTokenStore{path: path}, nil
}

// Path 返回令牌文件路径。
func (s *FileTokenStore) Path() string { return s.path }

// Load 读取令牌；文件不存在返回 (nil, nil)。
func (s *FileTokenStore) Load() (*Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("baidu: 读取令牌文件失败: %w", err)
	}
	var t Token
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("baidu: 解析令牌文件 %s 失败: %w", s.path, err)
	}
	if t.AccessToken == "" {
		return nil, nil
	}
	return &t, nil
}

// Save 以 0600 权限原子写入令牌。
func (s *FileTokenStore) Save(t *Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return fmt.Errorf("baidu: 序列化令牌失败: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".token-*")
	if err != nil {
		return fmt.Errorf("baidu: 创建临时令牌文件失败: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)

	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("baidu: 写入令牌失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("baidu: 关闭令牌文件失败: %w", err)
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return fmt.Errorf("baidu: 设置令牌权限失败: %w", err)
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("baidu: 保存令牌失败: %w", err)
	}
	return nil
}

// oauthError 是 OAuth 端点返回的错误体。
//
// 注意：Go 字段名不能叫 Error（会与 error 接口的方法冲突），
// 因此用 Code 映射 JSON 的 "error" 字段。
type oauthError struct {
	Code        string `json:"error"`
	Description string `json:"error_description"`
	ErrorCode   string `json:"error_code"`
}

// IsZero 表示响应里没有错误信息。
func (e oauthError) IsZero() bool {
	return e.Code == "" && e.Description == "" && e.ErrorCode == ""
}

func (e oauthError) Error() string {
	parts := make([]string, 0, 3)
	if e.Code != "" {
		parts = append(parts, "error="+e.Code)
	}
	if e.ErrorCode != "" {
		parts = append(parts, "error_code="+e.ErrorCode)
	}
	if e.Description != "" {
		parts = append(parts, e.Description)
	}
	return strings.Join(parts, " ")
}

// minPollInterval 是文档要求的轮询间隔下限（"每两次请求时间间隔应大于 5 秒"）。
// 抽成变量而不是常量，是为了让测试能注入更小的值而不必真的等 5 秒。
var minPollInterval = 5 * time.Second

// pollInterval 计算实际使用的轮询间隔，强制不低于文档要求的下限。
//
// 这里和 RequestDeviceCode 都做钳制是刻意的双重防御：DeviceCode 结构体
// 可能被调用方手工构造，只在一处钳制挡不住。
func pollInterval(dc *DeviceCode) time.Duration {
	d := time.Duration(dc.Interval) * time.Second
	if d < minPollInterval {
		d = minPollInterval
	}
	return d
}

// DeviceCode 是设备码模式的申请结果。
//
// 文档给出的真实响应示例：
//
//	{
//	  "device_code": "984c2459ec41415c9f5b0137a017fc49",
//	  "user_code": "8drp69hk",
//	  "verification_url": "https://openapi.baidu.com/device",
//	  "qrcode_url": "https://openapi.baidu.com/device/qrcode/<id>/<user_code>",
//	  "expires_in": 300,
//	  "interval": 5
//	}
type DeviceCode struct {
	// DeviceCode 用于换取 token，单次有效。
	DeviceCode string `json:"device_code"`
	// UserCode 需要用户在授权页手工输入的短码。
	UserCode string `json:"user_code"`
	// VerificationURL 是用户输入 UserCode 的授权页。
	VerificationURL string `json:"verification_url"`
	// QRCodeURL 是二维码地址，用手机扫码即可授权。
	QRCodeURL string `json:"qrcode_url"`
	// ExpiresIn 是 device_code 的有效期（秒），示例为 300。
	ExpiresIn int `json:"expires_in"`
	// Interval 是轮询间隔（秒），文档要求不低于 5 秒。
	Interval int `json:"interval"`
}

// MobileQRContent 返回二维码应编码的内容。
//
// 文档给出的官方拼接规则是 https://openapi.baidu.com/device?display=mobile&code=<user_code>，
// CLI 场景下可以直接用它在终端渲染二维码，比让用户手输短码方便。
func (d *DeviceCode) MobileQRContent(baseURL string) string {
	if d.UserCode == "" {
		return d.QRCodeURL
	}
	if baseURL == "" {
		baseURL = "https://openapi.baidu.com"
	}
	return strings.TrimRight(baseURL, "/") + "/device?display=mobile&code=" + url.QueryEscape(d.UserCode)
}

// OAuther 负责获取和刷新访问令牌。
type OAuther struct {
	AppKey    string
	SecretKey string
	Scope     string
	BaseURL   string // https://openapi.baidu.com
	Redirect  string

	HTTP *http.Client
	Log  *slog.Logger

	// store 用于自动刷新后持久化新令牌。
	store TokenStore
	mu    sync.Mutex
}

// NewOAuther 构造 OAuth 客户端。
func NewOAuther(appKey, secretKey, scope, baseURL, redirect string, store TokenStore, log *slog.Logger) *OAuther {
	if baseURL == "" {
		baseURL = "https://openapi.baidu.com"
	}
	if scope == "" {
		scope = "basic,netdisk"
	}
	if redirect == "" {
		redirect = "oob"
	}
	if log == nil {
		log = slog.Default()
	}
	return &OAuther{
		AppKey: appKey, SecretKey: secretKey, Scope: scope,
		BaseURL: strings.TrimRight(baseURL, "/"), Redirect: redirect,
		HTTP:  &http.Client{Timeout: 30 * time.Second},
		Log:   log,
		store: store,
	}
}

// AuthorizeURL 生成授权码模式的授权页地址（在有浏览器的机器上打开）。
//
// scope 必须是 basic,netdisk —— 网盘相关接口全都依赖 netdisk 作用域，
// 官方 FAQ 把"scope 是否为 basic,netdisk"列为令牌失效的第一排查项。
// 授权码有效期 10 分钟且只能使用一次。
func (o *OAuther) AuthorizeURL() string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", o.AppKey)
	q.Set("redirect_uri", o.Redirect)
	q.Set("scope", o.Scope)
	q.Set("display", "page")
	q.Set("force_login", "1")
	return o.BaseURL + pathAuthorize + "?" + q.Encode()
}

// OOBRedirectURL 是 redirect_uri=oob 时百度的默认回调地址。
// 授权码会出现在该页面的 URL 上，用户需要把它复制回来。
const OOBRedirectURL = "http://openapi.baidu.com/oauth/2.0/login_success"

// RequestDeviceCode 申请设备码。
//
// 这是无浏览器的 ECS 上最实用的授权方式：程序打印一个 URL，
// 用户在**手机或任意有浏览器的设备**上打开并完成授权，程序这边轮询等待。
func (o *OAuther) RequestDeviceCode(ctx context.Context) (*DeviceCode, error) {
	// 参数以文档为准：response_type=device_code + client_id + scope。
	// 注意这里**没有** qrcode / force_login 参数（那两个属于授权码模式的
	// /oauth/2.0/authorize），响应里直接返回 qrcode_url。
	q := url.Values{}
	q.Set("response_type", respTypeDeviceCode)
	q.Set("client_id", o.AppKey)
	q.Set("scope", o.Scope)

	endpoint := o.BaseURL + pathDeviceCode + "?" + q.Encode()
	body, err := o.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	var oe oauthError
	if json.Unmarshal(body, &oe) == nil && !oe.IsZero() {
		return nil, fmt.Errorf("申请设备码失败: %w", oe)
	}
	var dc DeviceCode
	if err := json.Unmarshal(body, &dc); err != nil {
		return nil, fmt.Errorf("解析设备码响应失败: %w（原始响应: %s）", err, truncate(string(body), 512))
	}
	if dc.DeviceCode == "" {
		return nil, fmt.Errorf("设备码响应缺少 device_code 字段（原始响应: %s）", truncate(string(body), 512))
	}
	// 文档明确要求两次轮询间隔必须大于 5 秒
	dc.Interval = int(pollInterval(&dc) / time.Second)
	if dc.Interval < 1 {
		dc.Interval = 1
	}
	if dc.ExpiresIn <= 0 {
		dc.ExpiresIn = 300
	}
	return &dc, nil
}

// PollDeviceToken 轮询设备码授权结果，直到用户确认、拒绝或超时。
// onWait 在每次等待前回调，便于上层显示进度。
func (o *OAuther) PollDeviceToken(ctx context.Context, dc *DeviceCode,
	onWait func(elapsed, total time.Duration)) (*Token, error) {

	interval := pollInterval(dc)
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	start := time.Now()

	for {
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("设备码已过期（%ds 内未完成授权），请重新执行 auth login", dc.ExpiresIn)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if onWait != nil {
			onWait(time.Since(start).Round(time.Second), time.Until(deadline).Round(time.Second))
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}

		// ⚠️ 参数名是 code=<device_code>，不是 device_code=。
		// 文档的 URL 模板与 curl 示例都是这么写的。
		q := url.Values{}
		q.Set("grant_type", grantDeviceCode)
		q.Set("code", dc.DeviceCode)
		q.Set("client_id", o.AppKey)
		q.Set("client_secret", o.SecretKey)

		body, err := o.doGet(ctx, o.BaseURL+pathToken+"?"+q.Encode())
		if err != nil {
			// 网络抖动不应该中断整个等待过程
			o.Log.Debug("轮询设备码出错，将继续重试", "err", err)
			continue
		}

		var oe oauthError
		if json.Unmarshal(body, &oe) == nil && !oe.IsZero() {
			code := strings.ToLower(strings.TrimSpace(oe.Code))
			switch code {
			case oauthErrPending, "":
				// 用户还没在浏览器里点确认，继续等
				continue
			case oauthErrSlowDown:
				interval += 5 * time.Second
				o.Log.Debug("百度要求降低轮询频率", "new_interval", interval.String())
				continue
			case oauthErrExpired:
				return nil, errors.New("设备码已过期，请重新执行 auth login")
			case oauthErrDeclined, oauthErrDenied:
				return nil, fmt.Errorf("用户拒绝授权: %w", oe)
			case oauthErrInvalidGrant:
				// 文档：一个设备授权码只能使用一次
				return nil, fmt.Errorf("设备码无效或已被使用: %w", oe)
			default:
				return nil, fmt.Errorf("设备码授权失败: %w", oe)
			}
		}

		var raw tokenResponse
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("解析令牌响应失败: %w（原始响应: %s）", err, truncate(string(body), 512))
		}
		if raw.AccessToken == "" {
			return nil, fmt.Errorf("令牌响应缺少 access_token（原始响应: %s）", truncate(string(body), 512))
		}
		t := raw.toToken()
		if err := o.persist(t); err != nil {
			return nil, err
		}
		return t, nil
	}
}

// tokenResponse 是 /oauth/2.0/token 的成功响应。
type tokenResponse struct {
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	ExpiresIn     int64  `json:"expires_in"`
	Scope         string `json:"scope"`
	SessionKey    string `json:"session_key"`
	SessionSecret string `json:"session_secret"`
}

func (r tokenResponse) toToken() *Token {
	t := &Token{
		AccessToken:   r.AccessToken,
		RefreshToken:  r.RefreshToken,
		ExpiresIn:     r.ExpiresIn,
		Scope:         r.Scope,
		SessionKey:    r.SessionKey,
		SessionSecret: r.SessionSecret,
	}
	t.finalize()
	return t
}

// ExchangeCode 用授权码换取令牌（授权码模式）。
func (o *OAuther) ExchangeCode(ctx context.Context, code, redirectURI string) (*Token, error) {
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = o.Redirect
	}
	q := url.Values{}
	q.Set("grant_type", grantAuthCode)
	q.Set("code", strings.TrimSpace(code))
	q.Set("client_id", o.AppKey)
	q.Set("client_secret", o.SecretKey)
	q.Set("redirect_uri", redirectURI)
	return o.requestToken(ctx, q)
}

// Refresh 用 refresh_token 换取新的 access_token。
func (o *OAuther) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("缺少 refresh_token，请重新执行 baidu-oss auth login")
	}
	q := url.Values{}
	q.Set("grant_type", grantRefresh)
	q.Set("refresh_token", strings.TrimSpace(refreshToken))
	q.Set("client_id", o.AppKey)
	q.Set("client_secret", o.SecretKey)
	return o.requestToken(ctx, q)
}

func (o *OAuther) requestToken(ctx context.Context, q url.Values) (*Token, error) {
	body, err := o.doGet(ctx, o.BaseURL+pathToken+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var oe oauthError
	if json.Unmarshal(body, &oe) == nil && !oe.IsZero() {
		return nil, fmt.Errorf("OAuth 请求失败: %w", oe)
	}
	var raw tokenResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析令牌响应失败: %w（原始响应: %s）", err, truncate(string(body), 512))
	}
	if raw.AccessToken == "" {
		return nil, fmt.Errorf("令牌响应缺少 access_token（原始响应: %s）", truncate(string(body), 512))
	}
	t := raw.toToken()
	if err := o.persist(t); err != nil {
		return nil, err
	}
	return t, nil
}

func (o *OAuther) persist(t *Token) error {
	if o.store == nil {
		return nil
	}
	// 保留原有的账号标注
	if old, err := o.store.Load(); err == nil && old != nil && old.Account != "" && t.Account == "" {
		t.Account = old.Account
	}
	return o.store.Save(t)
}

// doGet 发起 GET 并返回响应体。
func (o *OAuther) doGet(ctx context.Context, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "baidu-oss/1.0")

	resp, err := o.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 %s 失败: %w", sanitizeURL(endpoint), err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("百度 OAuth 服务返回 %d: %s", resp.StatusCode, truncate(string(body), 256))
	}
	// 4xx 也返回 body，因为 OAuth 的错误信息就在 body 里（authorization_pending 等）
	return body, nil
}

// sanitizeURL 打日志时抹掉 client_secret 与 code。
func sanitizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	q := u.Query()
	// 用 REDACTED 而不是 ***：url.Values.Encode 会把 * 转义成 %2A，日志里很难读
	for _, k := range []string{"client_secret", "code", "refresh_token", "access_token", "device_code"} {
		if q.Get(k) != "" {
			q.Set(k, "REDACTED")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
