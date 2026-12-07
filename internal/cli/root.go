// Package cli 实现 baidu-oss 的命令行界面。
package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/config"
	"github.com/hdmlgzs/baidu-oss/internal/ossx"
	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"github.com/hdmlgzs/baidu-oss/internal/state"
	"github.com/hdmlgzs/baidu-oss/internal/transfer"
)

// Version 在构建时通过 -ldflags 注入。
var Version = "dev"

// app 持有全局标志与惰性构造的依赖。
type app struct {
	cfg *config.Config
	log *slog.Logger

	configPath string
	logLevel   string
	logFormat  string

	// 全局覆盖标志
	baiduMode       string
	endpoint        string
	bucket          string
	internalFlag    string // "", "true", "false"
	concurrency     int
	partConcurrency int
	partSizeMB      int
	maxRetry        int
	noProgress      bool
}

var rootApp = &app{}

// Execute 是 CLI 入口。
func Execute() error {
	cmd := newRootCmd()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return cmd.ExecuteContext(ctx)
}

func newRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "baidu-oss",
		Short: "把百度网盘文件经 ECS 内网直传阿里云 OSS",
		Long: `baidu-oss —— 百度网盘 → 阿里云 OSS 流式转存工具

数据路径：
  百度网盘 ──公网下行──▶ ECS 内存分片 ──OSS 内网上行──▶ OSS Bucket

特点：
  • 全程不落盘，不需要为大文件预留 ECS 磁盘
  • 上传侧自动使用 OSS 内网 endpoint（同 region ECS 免流量费、延迟更低）
  • 分片级断点续传，中断后重跑只补未完成的分片
  • CRC64 端到端校验，传输完整性可验证

首次使用：
  1. 在 https://pan.baidu.com/union/console/applist 创建应用，拿到 AppKey/SecretKey
  2. 写配置文件（见 config.example.yaml）
  3. baidu-oss auth login          # 授权网盘
  4. baidu-oss doctor              # 体检：凭证、网络、内网连通性
  5. baidu-oss cp -r /apps/我的应用/data oss://my-bucket/backup/

重要限制（务必阅读 README）：
  • 未通过上线审核的应用只能访问 /apps/<应用名>/ 目录，且接口频率限 10 次/小时
  • 下载速度与授权账号的会员等级绑定：普通账号常被限在几十~几百 KB/s，
    超级会员(SVIP)可达数十 MB/s。多线程无法突破按账号的限速。`,
		SilenceUsage:  true,
		SilenceErrors: false,
		Version:       Version,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return rootApp.init(cmd)
		},
	}

	pf := cmd.PersistentFlags()
	pf.StringVarP(&rootApp.configPath, "config", "c", "", "配置文件路径（默认 ./config.yaml 或 ~/.baidu-oss/config.yaml）")
	pf.StringVar(&rootApp.logLevel, "log-level", "", "日志级别: debug|info|warn|error")
	pf.StringVar(&rootApp.logFormat, "log-format", "", "日志格式: text|json")

	pf.StringVar(&rootApp.baiduMode, "baidu-mode", "",
		"覆盖百度鉴权方式: oauth(官方开放平台) | bduss(浏览器 Cookie，非官方)")
	pf.StringVar(&rootApp.endpoint, "endpoint", "", "覆盖 OSS endpoint")
	pf.StringVar(&rootApp.bucket, "bucket", "", "覆盖 OSS bucket")
	pf.StringVar(&rootApp.internalFlag, "network", "", "网络类型: internal(强制内网)|public(强制公网)|auto(默认，ECS 上自动内网)")
	pf.IntVarP(&rootApp.concurrency, "jobs", "j", 0, "并发传输的文件数")
	pf.IntVar(&rootApp.partConcurrency, "part-concurrency", 0, "单文件内并发分片数（需数据源支持 Range）")
	pf.IntVar(&rootApp.partSizeMB, "part-size", 0, "分片大小(MB)")
	pf.IntVar(&rootApp.maxRetry, "retry", 0, "单个分片的最大重试次数")
	pf.BoolVar(&rootApp.noProgress, "no-progress", false, "关闭进度输出")

	cmd.AddCommand(
		newAuthCmd(),
		newLsCmd(),
		newCpCmd(),
		newSyncCmd(),
		newQuotaCmd(),
		newDuCmd(),
		newDoctorCmd(),
		newResumeCmd(),
		newVersionCmd(),
	)
	return cmd
}

// init 加载配置、应用命令行覆盖、初始化日志。
func (a *app) init(cmd *cobra.Command) error {
	cfg, err := config.Load(a.configPath)
	if err != nil {
		return err
	}

	// 命令行标志覆盖配置文件
	if a.baiduMode != "" {
		a.cfg.Baidu.Mode = strings.ToLower(a.baiduMode)
	}
	if a.endpoint != "" {
		cfg.OSS.Endpoint = a.endpoint
	}
	if a.bucket != "" {
		cfg.OSS.Bucket = a.bucket
	}
	switch strings.ToLower(a.internalFlag) {
	case "internal", "intranet":
		cfg.OSS.UseInternalEndpoint = "true"
	case "public", "internet":
		cfg.OSS.UseInternalEndpoint = "false"
	case "auto", "":
		// 保持配置值
	default:
		return fmt.Errorf("--network 取值只能是 internal/public/auto，收到 %q", a.internalFlag)
	}
	if a.concurrency > 0 {
		cfg.Transfer.Concurrency = a.concurrency
	}
	if a.partConcurrency > 0 {
		cfg.Transfer.PartConcurrency = a.partConcurrency
	}
	if a.partSizeMB > 0 {
		cfg.Transfer.PartSizeMB = a.partSizeMB
	}
	if a.maxRetry > 0 {
		cfg.Transfer.MaxRetry = a.maxRetry
	}
	if a.logLevel != "" {
		cfg.Log.Level = a.logLevel
	}
	if a.logFormat != "" {
		cfg.Log.Format = a.logFormat
	}
	if a.noProgress {
		cfg.Log.Progress = false
	}
	// 重新校验（覆盖后可能不合法）
	if err := cfg.Validate(); err != nil {
		return err
	}

	a.cfg = cfg
	a.log = newLogger(cfg)
	slog.SetDefault(a.log)
	return nil
}

func newLogger(cfg *config.Config) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(cfg.Log.Level) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}

	// 日志走 stderr，stdout 留给 ls / dry-run 等命令的结构化输出
	w := os.Stderr
	if strings.ToLower(cfg.Log.Format) == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

// ---------------------------------------------------------------------------
// 依赖装配
// ---------------------------------------------------------------------------

// newOAuther 构造 OAuth 客户端。
func (a *app) newOAuther() (*baidu.OAuther, error) {
	if err := a.cfg.RequireBaidu(); err != nil {
		return nil, err
	}
	store, err := a.tokenStore()
	if err != nil {
		return nil, err
	}
	return baidu.NewOAuther(
		a.cfg.Baidu.AppKey, a.cfg.Baidu.SecretKey, a.cfg.Baidu.Scope,
		a.cfg.Baidu.OAuthURL, a.cfg.Baidu.RedirectURI, store, a.log,
	), nil
}

// tokenStore 返回令牌存储。
func (a *app) tokenStore() (*baidu.FileTokenStore, error) {
	return baidu.NewFileTokenStore(a.cfg.TokenPath())
}

// cookieStore 返回 BDUSS Cookie 存储。
func (a *app) cookieStore() (*baidu.FileCookieStore, error) {
	return baidu.NewFileCookieStore(a.cfg.CookiePath())
}

// loadCookie 读取 Cookie：优先配置文件里直接写的，其次 cookie.json。
func (a *app) loadCookie() (*baidu.CookieSet, error) {
	if strings.TrimSpace(a.cfg.Baidu.BDUSS) != "" {
		return &baidu.CookieSet{
			BDUSS:        a.cfg.Baidu.BDUSS,
			STOKEN:       a.cfg.Baidu.STOKEN,
			PTOKEN:       a.cfg.Baidu.PTOKEN,
			ExtraCookies: a.cfg.Baidu.ExtraCookies,
			Bdstoken:     a.cfg.Baidu.Bdstoken,
		}, nil
	}
	store, err := a.cookieStore()
	if err != nil {
		return nil, err
	}
	return store.Load()
}

// newCredential 按配置的 mode 构造凭证。
//
// 把两种鉴权方式收敛到同一个 Credential 接口后面，是 API 层与下载层
// 能够对模式无感的前提。
func (a *app) newCredential() (baidu.Credential, error) {
	if a.cfg.IsBDUSS() {
		ck, err := a.loadCookie()
		if err != nil {
			return nil, err
		}
		if ck == nil || strings.TrimSpace(ck.BDUSS) == "" {
			return nil, errors.New("尚未配置 BDUSS，请执行: baidu-oss auth login --mode bduss")
		}
		return baidu.NewBDUSSCredential(
			ck.BDUSS, ck.STOKEN, ck.PTOKEN, ck.ExtraCookies, a.cfg.Baidu.UserAgent), nil
	}

	oauther, err := a.newOAuther()
	if err != nil {
		return nil, err
	}
	token, err := a.loadToken()
	if err != nil {
		return nil, err
	}
	return baidu.NewOAuthCredential(oauther, token,
		a.cfg.Baidu.AppendTokenToDLink, a.cfg.Baidu.UserAgent, a.log), nil
}

// loadToken 读取令牌：优先配置文件里硬编码的，其次 token.json。
func (a *app) loadToken() (*baidu.Token, error) {
	if strings.TrimSpace(a.cfg.Baidu.AccessToken) != "" {
		t := &baidu.Token{
			AccessToken:  a.cfg.Baidu.AccessToken,
			RefreshToken: a.cfg.Baidu.RefreshToken,
		}
		if s := strings.TrimSpace(a.cfg.Baidu.TokenExpiresAt); s != "" {
			if ts, err := time.Parse(time.RFC3339, s); err == nil {
				t.ExpiresAt = ts
				t.ExpiresIn = int64(time.Until(ts).Seconds())
			}
		}
		return t, nil
	}
	store, err := a.tokenStore()
	if err != nil {
		return nil, err
	}
	return store.Load()
}

// newBaiduClient 构造百度网盘 API 客户端。
//
// 会按 baidu.mode 自动选择鉴权方式与 API 方言：
//   - oauth → xpan 接口（/rest/2.0/xpan/...）
//   - bduss → 网页版接口（/api/...）
func (a *app) newBaiduClient(ctx context.Context, requireCred bool) (*baidu.Client, error) {
	// 注意：这里不能调 a.cfg.RequireBaidu()。
	//
	// RequireBaidu 只看配置文件里的字段，而凭证的**真实来源**可能是
	// cookie.json（`auth login --mode bduss` 写入的）。以配置字段为准会把
	// "用交互式登录录好了 Cookie" 误判成 "缺少 baidu.bduss"，
	// 让推荐路径完全走不通。凭证是否就绪由 newCredential + Available 判断。
	cred, err := a.newCredential()
	if err != nil {
		return nil, err
	}
	if requireCred && !cred.Available() {
		if a.cfg.IsBDUSS() {
			return nil, errors.New("尚未配置 BDUSS，请执行: baidu-oss auth login --mode bduss")
		}
		return nil, errors.New("尚未授权，请先执行: baidu-oss auth login")
	}

	profile := baidu.OpenAPIProfile()
	if a.cfg.IsBDUSS() {
		profile = baidu.WebAPIProfile()
	}

	return baidu.NewClientWithCredential(cred, profile, baidu.Options{
		BaseURL:    a.cfg.Baidu.BaseURL,
		QPS:        a.cfg.Baidu.QPS,
		Retry:      a.retryConfig(),
		DownloadTO: a.cfg.Baidu.DownloadTimeout,
		Bdstoken:   a.cfg.Baidu.Bdstoken,
		Log:        a.log,
	}), nil
}

// newDownloader 构造下载器。
func (a *app) newDownloader(bd *baidu.Client) *baidu.Downloader {
	return baidu.NewDownloader(bd, baidu.DownloaderOptions{
		SpeedLimitKB: a.cfg.Transfer.SpeedLimitKBps,
		// dlink 会过期（xpan 8 小时，网页版更短），失效时按 fs_id + 路径重取。
		// 路径在 BDUSS 模式下是必需的，因为网页版接口只认路径。
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*baidu.FileEntry, error) {
			return bd.DLink(ctx, fsid, filePath)
		},
		Log: a.log,
	})
}

// newOSSClient 构造 OSS 客户端（会自动决定内网/公网 endpoint）。
func (a *app) newOSSClient(ctx context.Context) (*ossx.Client, error) {
	return ossx.New(ctx, a.cfg, a.log)
}

// newUploader 构造分片上传器。
func (a *app) newUploader(oc *ossx.Client, store *state.Store) *ossx.Uploader {
	return ossx.NewUploader(
		oc,
		a.cfg.PartSize(),
		a.cfg.Transfer.PartConcurrency,
		a.retryConfig(),
		store,
		a.cfg.Transfer.VerifyCRC64,
		a.log,
	)
}

// newState 打开续传状态与会话存储。
func (a *app) newState() (*state.Store, *state.Ledger, error) {
	dir := a.cfg.Transfer.StateDir
	store, err := state.NewStore(dir)
	if err != nil {
		return nil, nil, err
	}
	ledger, err := state.OpenLedger(dir)
	if err != nil {
		return nil, nil, err
	}
	return store, ledger, nil
}

// newManager 装配完整的传输管理器。
func (a *app) newManager(ctx context.Context) (*transfer.Manager, error) {
	bd, err := a.newBaiduClient(ctx, true)
	if err != nil {
		return nil, err
	}
	oc, err := a.newOSSClient(ctx)
	if err != nil {
		return nil, err
	}
	store, ledger, err := a.newState()
	if err != nil {
		return nil, err
	}
	up := a.newUploader(oc, store)
	dl := a.newDownloader(bd)
	return transfer.NewManager(a.cfg, bd, dl, oc, up, store, ledger, a.log), nil
}

func (a *app) retryConfig() retry.Config {
	return retry.Default(a.cfg.Transfer.MaxRetry+1, a.cfg.Transfer.RetryBaseDelay)
}

// ---------------------------------------------------------------------------
// 通用小工具
// ---------------------------------------------------------------------------

// describeErr 把内部错误转成对用户友好的最终提示。
func describeErr(err error) error {
	if err == nil {
		return nil
	}
	// 已经在各层加过处置建议，这里只做兜底包装
	if errors.Is(err, context.Canceled) {
		return errors.New("任务已取消（Ctrl-C）；分片上传进度已保存，重跑同一命令即可续传")
	}
	return err
}

// configSummary 打印生效配置，便于排查。
func (a *app) configSummary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "配置文件: %s\n", a.cfg.Source)
	fmt.Fprintf(&b, "配置目录: %s\n", a.cfg.Dir)
	fmt.Fprintf(&b, "状态目录: %s\n", a.cfg.Transfer.StateDir)
	fmt.Fprintf(&b, "OSS endpoint: %s\n", valueOrUnset(a.cfg.OSS.Endpoint))
	fmt.Fprintf(&b, "OSS bucket: %s\n", valueOrUnset(a.cfg.OSS.Bucket))
	fmt.Fprintf(&b, "内网策略: %s\n", a.cfg.OSS.UseInternalEndpoint)
	mode := "oauth（官方开放平台 access_token）"
	if a.cfg.IsBDUSS() {
		mode = "bduss（浏览器 Cookie，非官方通道）"
	}
	fmt.Fprintf(&b, "百度鉴权: %s\n", mode)
	fmt.Fprintf(&b, "并发: 文件 %d × 分片 %d，分片大小 %dMB\n",
		a.cfg.Transfer.Concurrency, a.cfg.Transfer.PartConcurrency, a.cfg.Transfer.PartSizeMB)
	fmt.Fprintf(&b, "预估峰值内存: %s\n", transfer.HumanBytes(a.cfg.MemBudget()))
	return b.String()
}

func valueOrUnset(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(未设置)"
	}
	return s
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "打印版本信息",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Printf("baidu-oss %s\n", Version)
			fmt.Print(rootApp.configSummary())
			return nil
		},
	}
}
