// Package config 负责加载 baidu-oss 的运行配置。
//
// 设计要点：
//   - 配置文件只放"非敏感的部署参数" + 应用凭证；OAuth 令牌单独存放在
//     token.json 中（见 internal/baidu.TokenStore），便于把 config.yaml
//     纳入配置管理而令牌不进版本库。
//   - 所有字段都可以被环境变量覆盖，方便在 ECS 上用 systemd / 容器注入。
//   - Endpoint 支持"自动内网化"：只要探测到自己跑在 ECS 上，就把公网
//     endpoint 改写为 -internal endpoint，从而走内网、不计流量费。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config 是完整的运行配置。
type Config struct {
	Baidu    BaiduConfig    `yaml:"baidu"`
	OSS      OSSConfig      `yaml:"oss"`
	Transfer TransferConfig `yaml:"transfer"`
	Log      LogConfig      `yaml:"log"`

	// Dir 是本次配置实际生效的目录（token.json / state 的默认存放位置）。
	// 它不参与序列化。
	Dir string `yaml:"-"`
	// Source 记录配置文件是从哪里加载的，便于排查。
	Source string `yaml:"-"`
}

// BaiduConfig 是百度网盘相关配置。
type BaiduConfig struct {
	// Mode 选择鉴权方式：
	//   oauth —— 官方开放平台 access_token（合规、稳定，但需申请应用，
	//            未过审时只能访问 /apps/<应用名>/ 且限 10 次/小时）
	//   bduss —— 浏览器 Cookie（非官方，违反百度服务条款，有风控/封号风险，
	//            但没有上述目录与频率限制）
	Mode string `yaml:"mode"`

	// AppKey / SecretKey 来自 https://pan.baidu.com/union/console/applist
	// 仅 oauth 模式需要。
	AppKey    string `yaml:"app_key"`
	SecretKey string `yaml:"secret_key"`

	// 以下字段仅 bduss 模式需要，从浏览器开发者工具复制。
	//
	// 获取方式：登录 https://pan.baidu.com → F12 → Application/存储 →
	// Cookies → https://pan.baidu.com → 复制 BDUSS / STOKEN 的值。
	// ⚠️ BDUSS 等同于账号密码，泄漏即等于账号被盗，务必保管好配置文件。
	BDUSS  string `yaml:"bduss"`
	STOKEN string `yaml:"stoken"`
	PTOKEN string `yaml:"ptoken"`
	// ExtraCookies 是其它需要原样附加的 cookie，形如 "a=1; b=2"。
	ExtraCookies string `yaml:"extra_cookies"`
	// Bdstoken 部分网页版写操作接口需要；本项目只读，通常留空即可。
	Bdstoken string `yaml:"bdstoken"`
	// RedirectURI 用于授权码模式；设备码模式忽略该字段。
	// 未上线应用通常填 oob。
	RedirectURI string `yaml:"redirect_uri"`
	// Scope 授权作用域，网盘下载至少需要 basic,netdisk。
	Scope string `yaml:"scope"`
	// AccessToken / RefreshToken 允许直接在此处硬编码（例如从别处导出），
	// 留空则从 token.json 读取。
	AccessToken  string `yaml:"access_token"`
	RefreshToken string `yaml:"refresh_token"`
	// TokenExpiresAt 是 AccessToken 的过期时间（RFC3339）。
	TokenExpiresAt string `yaml:"token_expires_at"`

	// BaseURL API 根地址，一般无需修改。
	BaseURL string `yaml:"base_url"`
	// OAuthURL OAuth 服务地址，一般无需修改。
	OAuthURL string `yaml:"oauth_url"`
	// UserAgent 是下载 dlink 时使用的 UA，百度侧强校验（错误码 31326）。
	//
	// 留空则按 mode 取默认值：oauth → "pan.baidu.com"（文档要求），
	// bduss → "netdisk"（社区实践，网页通道用客户端 UA 限速档位更宽松）。
	UserAgent string `yaml:"user_agent"`
	// AppendTokenToDLink 控制是否在 dlink 上追加 access_token 参数。
	//
	// 百度文档明确要求："使用 dlink 时，必须拼接 &access_token=<ACCESS_TOKEN>
	// 参数"，同时请求头 User-Agent 必须为 pan.baidu.com。因此默认 true。
	// 只有确认拿到的 dlink 已自带 token 时才需要关闭。
	AppendTokenToDLink bool `yaml:"append_token_to_dlink"`
	// DownloadTimeout 单次下载响应头超时。
	DownloadTimeout time.Duration `yaml:"download_timeout"`
	// QPS 对百度 API 的每秒请求上限，0 表示不限制。
	QPS float64 `yaml:"qps"`
}

// OSSConfig 是阿里云 OSS 相关配置。
type OSSConfig struct {
	Endpoint        string `yaml:"endpoint"`
	Bucket          string `yaml:"bucket"`
	AccessKeyID     string `yaml:"access_key_id"`
	AccessKeySecret string `yaml:"access_key_secret"`
	// SecurityToken 仅在使用 STS 临时凭证时需要。
	SecurityToken string `yaml:"security_token"`

	// UseInternalEndpoint 强制使用内网 endpoint。
	//   true  —— 若 endpoint 是公网地址则自动改写为 -internal
	//   false —— 保持原样
	//   auto  —— 探测 ECS 元数据服务，在 ECS 上自动改写（默认）
	UseInternalEndpoint string `yaml:"use_internal_endpoint"`
	// Prefix 所有对象键的公共前缀，可为空。
	Prefix string `yaml:"prefix"`
	// StorageClass 存储类型：Standard / IA / Archive / ColdArchive。
	StorageClass string `yaml:"storage_class"`
	// ServerSideEncryption 服务端加密算法，如 AES256 / KMS。
	ServerSideEncryption string `yaml:"server_side_encryption"`
	// ConnectTimeout / ReadWriteTimeout 覆盖 SDK 默认超时。
	ConnectTimeout      time.Duration `yaml:"connect_timeout"`
	ReadWriteTimeout    time.Duration `yaml:"read_write_timeout"`
	MaxIdleConnsPerHost int           `yaml:"max_idle_conns_per_host"`
}

// TransferConfig 是传输行为配置。
type TransferConfig struct {
	// Concurrency 同时传输的文件数。
	Concurrency int `yaml:"concurrency"`
	// PartConcurrency 单个文件内并发下载/上传的分片数。
	PartConcurrency int `yaml:"part_concurrency"`
	// PartSizeMB 分片大小。太小会产生大量 OSS 请求，太大会放大失败重传成本。
	PartSizeMB int `yaml:"part_size_mb"`
	// MaxRetry 单个分片的最大重试次数。
	MaxRetry int `yaml:"max_retry"`
	// RetryBaseDelay 指数退避基准间隔。
	RetryBaseDelay time.Duration `yaml:"retry_base_delay"`
	// SpeedLimitKBps 全局限速（KB/s），0 表示不限。
	SpeedLimitKBps int `yaml:"speed_limit_kbps"`
	// StateDir 断点续传状态目录。
	StateDir string `yaml:"state_dir"`
	// SkipExisting sync 模式下，若 OSS 已存在同名同大小对象则跳过。
	SkipExisting bool `yaml:"skip_existing"`
	// VerifyCRC64 传输后校验 CRC64（需要 OSS 返回 x-oss-hash-crc64ecma）。
	VerifyCRC64 bool `yaml:"verify_crc64"`
	// Include / Exclude 为 glob 过滤规则，作用于相对路径。
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	// MinSizeBytes / MaxSizeBytes 按大小过滤，0 表示不限。
	MinSizeBytes int64 `yaml:"min_size_bytes"`
	MaxSizeBytes int64 `yaml:"max_size_bytes"`
	// AbortOnError 任一文件失败即终止整个任务（默认继续跑完其余文件）。
	AbortOnError bool `yaml:"abort_on_error"`
}

// LogConfig 是日志配置。
type LogConfig struct {
	// Level: debug / info / warn / error
	Level string `yaml:"level"`
	// Format: text / json
	Format string `yaml:"format"`
	// Progress 是否渲染进度条（非 TTY 时自动关闭）。
	Progress bool `yaml:"progress"`
}

// DefaultConfig 返回带合理默认值的配置。
func DefaultConfig() *Config {
	return &Config{
		Baidu: BaiduConfig{
			// Mode 留空表示"自动判定"，由 applyDefaults 决定（见那里的注释）
			Mode:               "",
			RedirectURI:        "oob",
			Scope:              "basic,netdisk",
			BaseURL:            "https://pan.baidu.com",
			OAuthURL:           "https://openapi.baidu.com",
			UserAgent:          "", // 留空 → 按 mode 自动选择
			AppendTokenToDLink: true,
			DownloadTimeout:    60 * time.Second,
			QPS:                5,
		},
		OSS: OSSConfig{
			UseInternalEndpoint: "auto",
			StorageClass:        "Standard",
			ConnectTimeout:      15 * time.Second,
			ReadWriteTimeout:    120 * time.Second,
			MaxIdleConnsPerHost: 32,
		},
		Transfer: TransferConfig{
			Concurrency:     3,
			PartConcurrency: 4,
			PartSizeMB:      16,
			MaxRetry:        5,
			RetryBaseDelay:  2 * time.Second,
			SkipExisting:    true,
			VerifyCRC64:     false,
			AbortOnError:    false,
		},
		Log: LogConfig{
			Level:    "info",
			Format:   "text",
			Progress: true,
		},
	}
}

// HomeDir 返回配置目录：$BAIDU_OSS_HOME > ~/.baidu-oss
func HomeDir() (string, error) {
	if v := strings.TrimSpace(os.Getenv("BAIDU_OSS_HOME")); v != "" {
		return expandUser(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("无法确定用户主目录: %w", err)
	}
	return filepath.Join(home, ".baidu-oss"), nil
}

// ResolvePath 按优先级定位配置文件：
// 显式 --config > $BAIDU_OSS_CONFIG > ./config.yaml > $HOME/.baidu-oss/config.yaml
// 允许文件不存在（此时仅用默认值 + 环境变量），返回的 path 为空串。
func ResolvePath(explicit string) (path string, err error) {
	candidates := make([]string, 0, 4)
	if explicit != "" {
		p, e := expandUser(explicit)
		if e != nil {
			return "", e
		}
		return p, nil
	}
	if v := strings.TrimSpace(os.Getenv("BAIDU_OSS_CONFIG")); v != "" {
		p, e := expandUser(v)
		if e != nil {
			return "", e
		}
		candidates = append(candidates, p)
	}
	if wd, e := os.Getwd(); e == nil {
		candidates = append(candidates, filepath.Join(wd, "config.yaml"))
	}
	if home, e := HomeDir(); e == nil {
		candidates = append(candidates, filepath.Join(home, "config.yaml"))
	}
	for _, c := range candidates {
		if st, e := os.Stat(c); e == nil && !st.IsDir() {
			return c, nil
		}
	}
	return "", nil
}

func expandUser(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[1:]), nil
	}
	if !filepath.IsAbs(p) {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	return p, nil
}
