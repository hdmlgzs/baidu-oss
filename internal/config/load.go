package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Load 加载配置：默认值 → 配置文件 → 环境变量，后者覆盖前者。
// explicitPath 为空时按 ResolvePath 的规则查找；找不到文件不报错。
func Load(explicitPath string) (*Config, error) {
	cfg := DefaultConfig()

	path, err := ResolvePath(explicitPath)
	if err != nil {
		return nil, err
	}

	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		dec.KnownFields(false)
		if err := dec.Decode(cfg); err != nil {
			return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
		}
		cfg.Source = path
	} else {
		cfg.Source = "(未找到配置文件，使用默认值 + 环境变量)"
	}

	// 配置目录：显式配置文件所在目录优先，否则用 HomeDir。
	if path != "" {
		cfg.Dir = filepath.Dir(path)
	} else {
		d, err := HomeDir()
		if err != nil {
			return nil, err
		}
		cfg.Dir = d
	}

	applyEnv(cfg)
	cfg.applyDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// applyEnv 用环境变量覆盖配置。命名规则见 README。
func applyEnv(c *Config) {
	str := func(key string, dst *string) {
		if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
			*dst = v
		}
	}
	intv := func(key string, dst *int) {
		if v, ok := os.LookupEnv(key); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				*dst = n
			}
		}
	}
	i64 := func(key string, dst *int64) {
		if v, ok := os.LookupEnv(key); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				*dst = n
			}
		}
	}
	f64 := func(key string, dst *float64) {
		if v, ok := os.LookupEnv(key); ok {
			if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				*dst = n
			}
		}
	}
	boolv := func(key string, dst *bool) {
		if v, ok := os.LookupEnv(key); ok {
			if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
				*dst = b
			}
		}
	}
	dur := func(key string, dst *time.Duration) {
		if v, ok := os.LookupEnv(key); ok {
			if d, err := parseDuration(strings.TrimSpace(v)); err == nil {
				*dst = d
			}
		}
	}

	// 百度
	str("BAIDU_MODE", &c.Baidu.Mode)
	str("BAIDU_APP_KEY", &c.Baidu.AppKey)
	str("BAIDU_SECRET_KEY", &c.Baidu.SecretKey)
	str("BAIDU_BDUSS", &c.Baidu.BDUSS)
	str("BAIDU_STOKEN", &c.Baidu.STOKEN)
	str("BAIDU_PTOKEN", &c.Baidu.PTOKEN)
	str("BAIDU_EXTRA_COOKIES", &c.Baidu.ExtraCookies)
	str("BAIDU_BDSTOKEN", &c.Baidu.Bdstoken)
	str("BAIDU_REDIRECT_URI", &c.Baidu.RedirectURI)
	str("BAIDU_SCOPE", &c.Baidu.Scope)
	str("BAIDU_ACCESS_TOKEN", &c.Baidu.AccessToken)
	str("BAIDU_REFRESH_TOKEN", &c.Baidu.RefreshToken)
	str("BAIDU_USER_AGENT", &c.Baidu.UserAgent)
	boolv("BAIDU_APPEND_TOKEN_TO_DLINK", &c.Baidu.AppendTokenToDLink)
	f64("BAIDU_QPS", &c.Baidu.QPS)

	// OSS —— 同时兼容阿里云官方 SDK 的惯用变量名
	str("OSS_ENDPOINT", &c.OSS.Endpoint)
	str("OSS_BUCKET", &c.OSS.Bucket)
	str("OSS_ACCESS_KEY_ID", &c.OSS.AccessKeyID)
	str("ALIBABA_CLOUD_ACCESS_KEY_ID", &c.OSS.AccessKeyID)
	str("OSS_ACCESS_KEY_SECRET", &c.OSS.AccessKeySecret)
	str("ALIBABA_CLOUD_ACCESS_KEY_SECRET", &c.OSS.AccessKeySecret)
	str("OSS_SECURITY_TOKEN", &c.OSS.SecurityToken)
	str("ALIBABA_CLOUD_SECURITY_TOKEN", &c.OSS.SecurityToken)
	str("OSS_PREFIX", &c.OSS.Prefix)
	str("OSS_STORAGE_CLASS", &c.OSS.StorageClass)
	str("OSS_USE_INTERNAL_ENDPOINT", &c.OSS.UseInternalEndpoint)

	// 传输
	intv("TRANSFER_CONCURRENCY", &c.Transfer.Concurrency)
	intv("TRANSFER_PART_CONCURRENCY", &c.Transfer.PartConcurrency)
	intv("TRANSFER_PART_SIZE_MB", &c.Transfer.PartSizeMB)
	intv("TRANSFER_MAX_RETRY", &c.Transfer.MaxRetry)
	intv("TRANSFER_SPEED_LIMIT_KBPS", &c.Transfer.SpeedLimitKBps)
	i64("TRANSFER_MIN_SIZE_BYTES", &c.Transfer.MinSizeBytes)
	i64("TRANSFER_MAX_SIZE_BYTES", &c.Transfer.MaxSizeBytes)
	str("TRANSFER_STATE_DIR", &c.Transfer.StateDir)
	boolv("TRANSFER_SKIP_EXISTING", &c.Transfer.SkipExisting)
	boolv("TRANSFER_VERIFY_CRC64", &c.Transfer.VerifyCRC64)
	boolv("TRANSFER_ABORT_ON_ERROR", &c.Transfer.AbortOnError)

	// 日志
	str("LOG_LEVEL", &c.Log.Level)
	str("LOG_FORMAT", &c.Log.Format)
	boolv("LOG_PROGRESS", &c.Log.Progress)

	dur("BAIDU_DOWNLOAD_TIMEOUT", &c.Baidu.DownloadTimeout)
	dur("OSS_CONNECT_TIMEOUT", &c.OSS.ConnectTimeout)
	dur("OSS_READ_WRITE_TIMEOUT", &c.OSS.ReadWriteTimeout)
	dur("TRANSFER_RETRY_BASE_DELAY", &c.Transfer.RetryBaseDelay)
}

// parseDuration 同时接受 "30s" 和裸数字（按秒解释），便于配置书写。
func parseDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	return 0, fmt.Errorf("无法解析时长 %q", s)
}

// applyDefaults 修正用户留空或非法的字段。
func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.Baidu.BaseURL) == "" {
		c.Baidu.BaseURL = "https://pan.baidu.com"
	}
	if strings.TrimSpace(c.Baidu.OAuthURL) == "" {
		c.Baidu.OAuthURL = "https://openapi.baidu.com"
	}
	// 规范化鉴权模式。
	//
	// 留空时的自动判定顺序（目的是让 `auth login --mode bduss` 之后
	// 不必再手工改配置就能用）：
	//   1. 配置或环境变量里直接写了 BDUSS → bduss
	//   2. cookie.json 里已存有 BDUSS      → bduss
	//   3. 否则                            → oauth（合规优先）
	// 显式写了 mode 则以显式值为准。
	switch strings.ToLower(strings.TrimSpace(c.Baidu.Mode)) {
	case "":
		c.Baidu.Mode = c.detectMode()
	case "oauth", "openapi", "token":
		c.Baidu.Mode = ModeOAuth
	case "bduss", "cookie", "cookies", "web":
		c.Baidu.Mode = ModeBDUSS
	default:
		// 未知值原样保留，由 RequireBaidu 给出明确报错
		c.Baidu.Mode = strings.ToLower(strings.TrimSpace(c.Baidu.Mode))
	}

	// UA 留空时按模式取默认值。
	//
	// 两种模式的正确取值不同：开放平台文档要求 pan.baidu.com；
	// Cookie 方式下社区普遍用网盘客户端 UA（网页通道上 pan.baidu.com
	// 会命中更严的防盗链/限速档位）。
	if strings.TrimSpace(c.Baidu.UserAgent) == "" {
		if c.Baidu.Mode == ModeBDUSS {
			c.Baidu.UserAgent = DefaultBDUSSUserAgent
		} else {
			c.Baidu.UserAgent = "pan.baidu.com"
		}
	}
	if strings.TrimSpace(c.Baidu.Scope) == "" {
		c.Baidu.Scope = "basic,netdisk"
	}
	if strings.TrimSpace(c.Baidu.RedirectURI) == "" {
		c.Baidu.RedirectURI = "oob"
	}
	c.Baidu.BaseURL = strings.TrimRight(c.Baidu.BaseURL, "/")
	c.Baidu.OAuthURL = strings.TrimRight(c.Baidu.OAuthURL, "/")

	switch strings.ToLower(strings.TrimSpace(c.OSS.UseInternalEndpoint)) {
	case "", "auto":
		c.OSS.UseInternalEndpoint = "auto"
	case "true", "1", "yes":
		c.OSS.UseInternalEndpoint = "true"
	default:
		c.OSS.UseInternalEndpoint = "false"
	}
	if strings.TrimSpace(c.OSS.StorageClass) == "" {
		c.OSS.StorageClass = "Standard"
	}
	if c.OSS.ConnectTimeout <= 0 {
		c.OSS.ConnectTimeout = 15 * time.Second
	}
	if c.OSS.ReadWriteTimeout <= 0 {
		c.OSS.ReadWriteTimeout = 120 * time.Second
	}
	if c.OSS.MaxIdleConnsPerHost <= 0 {
		c.OSS.MaxIdleConnsPerHost = 32
	}

	if c.Transfer.Concurrency <= 0 {
		c.Transfer.Concurrency = 3
	}
	if c.Transfer.PartConcurrency <= 0 {
		c.Transfer.PartConcurrency = 4
	}
	if c.Transfer.PartSizeMB <= 0 {
		c.Transfer.PartSizeMB = 16
	}
	if c.Transfer.MaxRetry < 0 {
		c.Transfer.MaxRetry = 0
	}
	if c.Transfer.RetryBaseDelay <= 0 {
		c.Transfer.RetryBaseDelay = 2 * time.Second
	}
	if strings.TrimSpace(c.Transfer.StateDir) == "" {
		c.Transfer.StateDir = filepath.Join(c.Dir, "state")
	} else {
		d, err := expandUser(c.Transfer.StateDir)
		if err == nil {
			c.Transfer.StateDir = d
		}
	}

	switch strings.ToLower(strings.TrimSpace(c.Log.Level)) {
	case "debug", "info", "warn", "error":
		c.Log.Level = strings.ToLower(strings.TrimSpace(c.Log.Level))
	default:
		c.Log.Level = "info"
	}
	if strings.ToLower(strings.TrimSpace(c.Log.Format)) != "json" {
		c.Log.Format = "text"
	}
}

// Validate 校验运行必需的字段。Transfer 命令才需要 OSS 完整凭证，
// 因此这里只做"结构合法性"校验，凭证齐备性由各命令自行检查，
// 以便 `auth login` 在还没配 OSS 时也能用。
func (c *Config) Validate() error {
	if c.Transfer.PartSizeMB < 1 {
		return fmt.Errorf("transfer.part_size_mb 必须 >= 1")
	}
	// OSS 分片最小 100KB（最后一片除外），这里给出更保守的下限。
	if c.Transfer.PartSizeMB*1024*1024 < 100*1024 {
		return fmt.Errorf("transfer.part_size_mb 过小，OSS 分片至少需要 100KB")
	}
	if c.Transfer.Concurrency*c.Transfer.PartConcurrency > 256 {
		return fmt.Errorf("concurrency(%d) × part_concurrency(%d) 过大，会耗尽内存/连接，请调低",
			c.Transfer.Concurrency, c.Transfer.PartConcurrency)
	}
	return nil
}

// 鉴权模式常量，与 internal/baidu 保持一致（此处复制以避免 config 依赖 baidu）。
const (
	ModeOAuth = "oauth"
	ModeBDUSS = "bduss"
	// DefaultBDUSSUserAgent 是 Cookie 模式的默认下载 UA。
	DefaultBDUSSUserAgent = "netdisk"
)

// IsBDUSS 报告是否使用 Cookie 鉴权。
func (c *Config) IsBDUSS() bool { return c.Baidu.Mode == ModeBDUSS }

// detectMode 在未显式指定 mode 时推断鉴权方式。
func (c *Config) detectMode() string {
	if strings.TrimSpace(c.Baidu.BDUSS) != "" {
		return ModeBDUSS
	}
	// 配置里没写，但之前用 `auth login --mode bduss` 存过 cookie.json
	if raw, err := os.ReadFile(c.CookiePath()); err == nil {
		if strings.Contains(string(raw), `"bduss"`) &&
			!strings.Contains(string(raw), `"bduss": ""`) {
			return ModeBDUSS
		}
	}
	return ModeOAuth
}

// RequireBaidu 校验百度侧凭证是否齐备（按模式区分）。
func (c *Config) RequireBaidu() error {
	// 防御：Mode 为空说明还没过 applyDefaults（例如直接用 DefaultConfig()
	// 构造的配置）。此时按 oauth 处理，而不是抛一个让人摸不着头脑的
	// "未知的 baidu.mode """。
	mode := strings.TrimSpace(c.Baidu.Mode)
	if mode == "" {
		mode = ModeOAuth
	}
	switch mode {
	case ModeBDUSS:
		if strings.TrimSpace(c.Baidu.BDUSS) == "" {
			return fmt.Errorf("缺少 baidu.bduss（或环境变量 BAIDU_BDUSS）：\n" +
				"  登录 https://pan.baidu.com → F12 → Application → Cookies → 复制 BDUSS 的值\n" +
				"  或执行: baidu-oss auth login --mode bduss")
		}
		return nil
	case ModeOAuth:
		if strings.TrimSpace(c.Baidu.AppKey) == "" {
			return fmt.Errorf("缺少 baidu.app_key（或环境变量 BAIDU_APP_KEY）：" +
				"请到 https://pan.baidu.com/union/console/applist 创建应用获取")
		}
		if strings.TrimSpace(c.Baidu.SecretKey) == "" {
			return fmt.Errorf("缺少 baidu.secret_key（或环境变量 BAIDU_SECRET_KEY）")
		}
		return nil
	default:
		return fmt.Errorf("未知的 baidu.mode %q，可选 oauth 或 bduss", c.Baidu.Mode)
	}
}

// RequireBaiduToken 校验是否已经具备可用的访问凭证。
func (c *Config) RequireBaiduToken() error {
	if err := c.RequireBaidu(); err != nil {
		return err
	}
	if c.IsBDUSS() {
		return nil // BDUSS 本身就是凭证，不需要额外的 token
	}
	if strings.TrimSpace(c.Baidu.AccessToken) == "" {
		return fmt.Errorf("尚未授权，请先执行: baidu-oss auth login")
	}
	return nil
}

// RequireOSS 校验 OSS 侧配置是否齐备。
func (c *Config) RequireOSS() error {
	if strings.TrimSpace(c.OSS.Endpoint) == "" {
		return fmt.Errorf("缺少 oss.endpoint（或环境变量 OSS_ENDPOINT），例如 oss-cn-hangzhou.aliyuncs.com")
	}
	if strings.TrimSpace(c.OSS.Bucket) == "" {
		return fmt.Errorf("缺少 oss.bucket（或环境变量 OSS_BUCKET）")
	}
	if strings.TrimSpace(c.OSS.AccessKeyID) == "" {
		return fmt.Errorf("缺少 oss.access_key_id（或环境变量 OSS_ACCESS_KEY_ID）")
	}
	if strings.TrimSpace(c.OSS.AccessKeySecret) == "" {
		return fmt.Errorf("缺少 oss.access_key_secret（或环境变量 OSS_ACCESS_KEY_SECRET）")
	}
	return nil
}

// TokenPath 返回 OAuth 令牌的存放路径。
func (c *Config) TokenPath() string {
	return filepath.Join(c.Dir, "token.json")
}

// CookiePath 返回 BDUSS Cookie 的存放路径。
//
// 与 token.json 分开：BDUSS 等同于账号密码，单独一个 0600 文件便于
// 审计和清理，也避免和可分发的配置文件混在一起。
func (c *Config) CookiePath() string {
	return filepath.Join(c.Dir, "cookie.json")
}

// PartSize 返回分片字节数。
func (c *Config) PartSize() int64 {
	return int64(c.Transfer.PartSizeMB) * 1024 * 1024
}

// MemBudget 估算峰值内存占用，用于向用户提示。
func (c *Config) MemBudget() int64 {
	return c.PartSize() * int64(c.Transfer.Concurrency*c.Transfer.PartConcurrency)
}
