package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// CredentialMode 标识鉴权方式。
type CredentialMode string

const (
	// ModeOAuth 是官方开放平台的 access_token 方式。
	// 合规、稳定、可自动续期，但需要申请应用且未过审时限制很多。
	ModeOAuth CredentialMode = "oauth"
	// ModeBDUSS 是复用浏览器登录 Cookie 的方式。
	//
	// ⚠️ 非官方通道：违反百度服务条款，存在风控与封号风险，接口随时可能变动，
	// 且无法由本项目验证（需要真实账号）。凭证会随浏览器登录态失效而失效。
	ModeBDUSS CredentialMode = "bduss"
)

// Credential 抽象"如何向百度证明身份"。
//
// 抽出这个接口是因为两种鉴权方式的差异不止在 token 本身：
//   - OAuth 把凭证放在 **query 参数**（access_token=），下载时还要拼到 dlink 上
//   - BDUSS 把凭证放在 **Cookie 头**，下载时同样要带上
//
// 统一成 Sign 方法后，API 层和下载层都不需要知道自己在用哪种方式，
// 302 跳转时也能用同一个方法把凭证续到新请求上。
type Credential interface {
	// Mode 返回凭证类型。
	Mode() CredentialMode
	// SignAPI 给一次 API 请求加鉴权，可修改 query 与 header。
	SignAPI(ctx context.Context, q url.Values, h http.Header) error
	// SignDownload 给 dlink 下载请求加鉴权。
	// u 可被原地修改（例如追加 access_token 查询参数）。
	SignDownload(ctx context.Context, u *url.URL, h http.Header) error
	// Available 报告凭证是否已就绪（纯本地判断，不发网络请求）。
	Available() bool
	// Describe 返回可安全展示的凭证摘要（不得包含完整密钥）。
	Describe() string
	// UserAgent 返回该模式下下载应当使用的 UA。
	//
	// 两种模式的正确取值不同：开放平台文档要求 pan.baidu.com；
	// Cookie 方式下社区普遍使用网盘客户端 UA 以避开更严的限速档位。
	UserAgent() string
}

// ErrCredentialInvalid 表示凭证已失效且无法自动恢复，必须重新提供。
var ErrCredentialInvalid = errors.New("凭证已失效，需要重新授权/重新获取 Cookie")

// ---------------------------------------------------------------------------
// OAuth 凭证
// ---------------------------------------------------------------------------

// OAuthCredential 是官方开放平台的 access_token 凭证。
type OAuthCredential struct {
	oauth *OAuther
	log   *slog.Logger
	// appendToken 控制是否在 dlink 上拼接 access_token。
	// 百度文档明确要求拼接，正常应保持 true。
	appendToken bool
	userAgent   string

	mu           sync.RWMutex
	token        *Token
	forceRefresh bool
}

// NewOAuthCredential 构造 OAuth 凭证。
func NewOAuthCredential(o *OAuther, initial *Token, appendToken bool, ua string, log *slog.Logger) *OAuthCredential {
	if log == nil {
		log = slog.Default()
	}
	if ua == "" {
		ua = "pan.baidu.com"
	}
	return &OAuthCredential{
		oauth: o, token: initial, appendToken: appendToken,
		userAgent: ua, log: log,
	}
}

// Mode 实现 Credential。
func (c *OAuthCredential) Mode() CredentialMode { return ModeOAuth }

// UserAgent 实现 Credential。
func (c *OAuthCredential) UserAgent() string {
	if c.userAgent == "" {
		return "pan.baidu.com"
	}
	return c.userAgent
}

// Available 实现 Credential。
func (c *OAuthCredential) Available() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token != nil && c.token.AccessToken != ""
}

// Describe 实现 Credential。
func (c *OAuthCredential) Describe() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.token == nil || c.token.AccessToken == "" {
		return "未授权"
	}
	state := "有效"
	if c.token.Expired() {
		state = "已过期（下次调用会自动刷新）"
	}
	return fmt.Sprintf("access_token=%s（%s，剩余 %s，refresh_token: %v）",
		maskToken(c.token.AccessToken), state,
		c.token.Remaining().Round(time.Hour), c.token.RefreshToken != "")
}

// Token 返回当前令牌副本。
func (c *OAuthCredential) Token() *Token {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.token == nil {
		return nil
	}
	cp := *c.token
	return &cp
}

// SetToken 注入令牌。
func (c *OAuthCredential) SetToken(t *Token) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = t
	c.forceRefresh = false
}

// Invalidate 在服务端明确告知令牌失效时调用，强制下次刷新。
func (c *OAuthCredential) Invalidate() {
	c.mu.Lock()
	c.forceRefresh = true
	c.mu.Unlock()
}

// AccessToken 返回可用的 access_token，必要时自动刷新。
//
// 刷新全程加锁串行化，这不只是防并发浪费：百度文档明确
// "refresh_token 只支持使用一次，下次刷新需使用上一次响应中的新值"，
// 且"刷新请求如果 API 返回失败，旧的 refresh_token 会失效"。
// 并发刷新会互相作废，最终只能重新走一遍授权。
func (c *OAuthCredential) AccessToken(ctx context.Context) (string, error) {
	c.mu.RLock()
	t, force := c.token, c.forceRefresh
	c.mu.RUnlock()

	if t != nil && t.AccessToken != "" && !force && !t.Expired() {
		return t.AccessToken, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// 双重检查：可能已有别的 goroutine 完成了刷新
	t = c.token
	if t != nil && t.AccessToken != "" && !c.forceRefresh && !t.Expired() {
		return t.AccessToken, nil
	}

	if c.oauth == nil {
		if t != nil && t.AccessToken != "" {
			return t.AccessToken, nil
		}
		return "", errors.New("baidu: 没有可用的 access_token，且未配置 OAuth 凭证")
	}
	if t == nil || t.RefreshToken == "" {
		return "", fmt.Errorf("%w：access_token 不可用且没有 refresh_token，请执行 baidu-oss auth login",
			ErrCredentialInvalid)
	}

	c.log.Info("access_token 需要刷新",
		"expired_at", t.ExpiresAt.Format(time.RFC3339), "force", c.forceRefresh)

	newToken, err := c.oauth.Refresh(ctx, t.RefreshToken)
	if err != nil {
		return "", fmt.Errorf("baidu: 刷新 access_token 失败（旧 refresh_token 可能已随之失效）: %w；"+
			"请重新执行 baidu-oss auth login", err)
	}
	newToken.Account = t.Account
	c.token = newToken
	c.forceRefresh = false
	c.log.Info("access_token 刷新成功",
		"expires_at", newToken.ExpiresAt.Format(time.RFC3339),
		"remaining", newToken.Remaining().Round(time.Hour).String())
	return newToken.AccessToken, nil
}

// SignAPI 实现 Credential：access_token 放在 query 参数里。
func (c *OAuthCredential) SignAPI(ctx context.Context, q url.Values, _ http.Header) error {
	tok, err := c.AccessToken(ctx)
	if err != nil {
		return err
	}
	q.Set("access_token", tok)
	return nil
}

// SignDownload 实现 Credential：文档要求 dlink 必须拼接 access_token。
func (c *OAuthCredential) SignDownload(ctx context.Context, u *url.URL, _ http.Header) error {
	if !c.appendToken {
		return nil
	}
	if u.Query().Get("access_token") != "" {
		return nil // 已自带，重复拼接会破坏签名（errno=31362）
	}
	tok, err := c.AccessToken(ctx)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("access_token", tok)
	u.RawQuery = q.Encode()
	return nil
}

// ---------------------------------------------------------------------------
// BDUSS（Cookie）凭证
// ---------------------------------------------------------------------------

// BDUSSCredential 是复用浏览器 Cookie 的凭证。
//
// ⚠️ 非官方通道，见 ModeBDUSS 的说明。
type BDUSSCredential struct {
	BDUSS  string
	STOKEN string
	PTOKEN string
	// ExtraCookies 是其它需要原样附加的 cookie（形如 "a=1; b=2"）。
	ExtraCookies string
	// UA 是下载时使用的 User-Agent。
	UA string
}

// NewBDUSSCredential 构造 Cookie 凭证。
//
// ua 留空时使用 defaultBDUSSUA —— Cookie 方式下社区普遍使用网盘客户端 UA，
// 因为 pan.baidu.com 这个 UA 在网页通道上会命中更严的限速/防盗链档位。
func NewBDUSSCredential(bduss, stoken, ptoken, extra, ua string) *BDUSSCredential {
	if strings.TrimSpace(ua) == "" {
		ua = DefaultBDUSSUserAgent
	}
	return &BDUSSCredential{
		BDUSS:        strings.TrimSpace(bduss),
		STOKEN:       strings.TrimSpace(stoken),
		PTOKEN:       strings.TrimSpace(ptoken),
		ExtraCookies: strings.TrimSpace(extra),
		UA:           ua,
	}
}

// DefaultBDUSSUserAgent 是 Cookie 模式下的默认下载 UA。
//
// 社区（alist/OpenList 的 baidu_netdisk 驱动）默认用 "netdisk"。
// 如果下载报错或速度异常，可在配置里换成完整的 PC 客户端 UA，例如：
//
//	netdisk;11.12.3;PC;PC-Windows;10.0.19041;WindowsBaiduYunGuanJia
const DefaultBDUSSUserAgent = "netdisk"

// Mode 实现 Credential。
func (c *BDUSSCredential) Mode() CredentialMode { return ModeBDUSS }

// UserAgent 实现 Credential。
func (c *BDUSSCredential) UserAgent() string {
	if strings.TrimSpace(c.UA) == "" {
		return DefaultBDUSSUserAgent
	}
	return c.UA
}

// Valid 判断是否至少有 BDUSS。
func (c *BDUSSCredential) Valid() bool { return strings.TrimSpace(c.BDUSS) != "" }

// Cookie 拼装 Cookie 请求头的值。
func (c *BDUSSCredential) Cookie() string {
	parts := make([]string, 0, 4)
	if c.BDUSS != "" {
		parts = append(parts, "BDUSS="+c.BDUSS)
	}
	if c.STOKEN != "" {
		parts = append(parts, "STOKEN="+c.STOKEN)
	}
	if c.PTOKEN != "" {
		parts = append(parts, "PTOKEN="+c.PTOKEN)
	}
	if c.ExtraCookies != "" {
		parts = append(parts, strings.TrimSuffix(c.ExtraCookies, ";"))
	}
	return strings.Join(parts, "; ")
}

// Available 实现 Credential。
func (c *BDUSSCredential) Available() bool { return c.Valid() }

// Describe 实现 Credential：只显示打码后的片段。
func (c *BDUSSCredential) Describe() string {
	if !c.Valid() {
		return "未配置 BDUSS"
	}
	parts := []string{"BDUSS=" + maskToken(c.BDUSS)}
	if c.STOKEN != "" {
		parts = append(parts, "STOKEN="+maskToken(c.STOKEN))
	}
	if c.PTOKEN != "" {
		parts = append(parts, "PTOKEN="+maskToken(c.PTOKEN))
	}
	return strings.Join(parts, " ")
}

// SignAPI 实现 Credential：Cookie 放在请求头里。
func (c *BDUSSCredential) SignAPI(_ context.Context, _ url.Values, h http.Header) error {
	if !c.Valid() {
		return fmt.Errorf("%w：未配置 BDUSS，请执行 baidu-oss auth login --mode bduss", ErrCredentialInvalid)
	}
	h.Set("Cookie", c.Cookie())
	return nil
}

// SignDownload 实现 Credential：dlink 同样要带 Cookie。
func (c *BDUSSCredential) SignDownload(_ context.Context, _ *url.URL, h http.Header) error {
	if !c.Valid() {
		return fmt.Errorf("%w：未配置 BDUSS", ErrCredentialInvalid)
	}
	h.Set("Cookie", c.Cookie())
	return nil
}

// maskToken 打码展示凭证，避免日志/工单里泄漏完整密钥。
func maskToken(s string) string {
	s = strings.TrimSpace(s)
	switch {
	case len(s) <= 8:
		return "***"
	case len(s) <= 16:
		return s[:3] + "***" + s[len(s)-3:]
	default:
		return s[:6] + "..." + s[len(s)-4:]
	}
}

// ---------------------------------------------------------------------------
// Cookie 持久化
// ---------------------------------------------------------------------------

// CookieSet 是持久化的 Cookie 凭证。
type CookieSet struct {
	BDUSS        string    `json:"bduss"`
	STOKEN       string    `json:"stoken,omitempty"`
	PTOKEN       string    `json:"ptoken,omitempty"`
	ExtraCookies string    `json:"extra_cookies,omitempty"`
	Bdstoken     string    `json:"bdstoken,omitempty"`
	Account      string    `json:"account,omitempty"`
	SavedAt      time.Time `json:"saved_at"`
}

// FileCookieStore 把 Cookie 存成一个 0600 权限的 JSON 文件。
//
// 与 token.json 分开存放，理由相同：BDUSS 等同于账号密码，
// 绝不能和可分发的配置文件放在一起，更不能进版本库。
type FileCookieStore struct {
	path string
	mu   sync.Mutex
}

// NewFileCookieStore 创建 Cookie 存储。
func NewFileCookieStore(path string) (*FileCookieStore, error) {
	if path == "" {
		return nil, errors.New("baidu: cookie 文件路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("baidu: 创建 cookie 目录失败: %w", err)
	}
	return &FileCookieStore{path: path}, nil
}

// Path 返回 cookie 文件路径。
func (s *FileCookieStore) Path() string { return s.path }

// Load 读取 cookie；文件不存在返回 (nil, nil)。
func (s *FileCookieStore) Load() (*CookieSet, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("baidu: 读取 cookie 文件失败: %w", err)
	}
	var c CookieSet
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("baidu: 解析 cookie 文件 %s 失败: %w", s.path, err)
	}
	if strings.TrimSpace(c.BDUSS) == "" {
		return nil, nil
	}
	return &c, nil
}

// Save 以 0600 权限原子写入 cookie。
func (s *FileCookieStore) Save(c *CookieSet) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if c.SavedAt.IsZero() {
		c.SavedAt = time.Now()
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("baidu: 序列化 cookie 失败: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".cookie-*")
	if err != nil {
		return fmt.Errorf("baidu: 创建临时 cookie 文件失败: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)

	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("baidu: 写入 cookie 失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("baidu: 关闭 cookie 文件失败: %w", err)
	}
	// BDUSS 等同于账号密码，权限必须收紧到 0600
	if err := os.Chmod(name, 0o600); err != nil {
		return fmt.Errorf("baidu: 设置 cookie 权限失败: %w", err)
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("baidu: 保存 cookie 失败: %w", err)
	}
	return nil
}

// Delete 删除 cookie 文件。
func (s *FileCookieStore) Delete() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("baidu: 删除 cookie 文件失败: %w", err)
	}
	return nil
}
