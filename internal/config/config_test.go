package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeConfig 在临时目录写一个配置文件并返回路径。
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDefaultConfig_Values(t *testing.T) {
	c := DefaultConfig()

	// UA 默认留空，由 applyDefaults 按 mode 解析：
	// oauth → pan.baidu.com（文档要求），bduss → netdisk（社区实践）
	if c.Baidu.UserAgent != "" {
		t.Errorf("DefaultConfig 里 UA 应留空交由按模式解析，实际 %q", c.Baidu.UserAgent)
	}
	// Mode 在 DefaultConfig 里刻意留空，表示"待自动判定"：
	// 有 BDUSS 就走 bduss，否则走 oauth（合规优先）。判定发生在 applyDefaults。
	if c.Baidu.Mode != "" {
		t.Errorf("DefaultConfig 的 mode 应留空交由自动判定，实际 %q", c.Baidu.Mode)
	}
	// 未解析状态下 RequireBaidu 不应抛出令人困惑的"未知 mode"错误
	if err := c.RequireBaidu(); err != nil && strings.Contains(err.Error(), "未知的 baidu.mode") {
		t.Errorf("空 mode 应按 oauth 处理而不是报未知模式: %v", err)
	}
	// 文档明确要求 dlink 必须拼接 access_token，默认值不能是 false
	if !c.Baidu.AppendTokenToDLink {
		t.Error("append_token_to_dlink 默认应为 true（百度文档明确要求拼接）")
	}
	if c.Baidu.Scope != "basic,netdisk" {
		t.Errorf("默认 scope 应为 basic,netdisk，实际 %q", c.Baidu.Scope)
	}
	if c.OSS.UseInternalEndpoint != "auto" {
		t.Errorf("内网策略默认应为 auto，实际 %q", c.OSS.UseInternalEndpoint)
	}
	if c.Transfer.PartSizeMB <= 0 || c.Transfer.Concurrency <= 0 || c.Transfer.PartConcurrency <= 0 {
		t.Errorf("传输默认值不合法: %+v", c.Transfer)
	}
}

// 没有配置文件时不应报错 —— 这样 `auth login` 只靠环境变量也能跑。
func TestLoad_NoConfigFileIsOK(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BAIDU_OSS_HOME", dir)
	t.Setenv("BAIDU_OSS_CONFIG", filepath.Join(dir, "does-not-exist.yaml"))
	// 清掉可能干扰的环境变量
	for _, k := range []string{"OSS_ENDPOINT", "OSS_BUCKET", "OSS_ACCESS_KEY_ID", "OSS_ACCESS_KEY_SECRET"} {
		t.Setenv(k, "")
	}

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("缺少配置文件不应报错: %v", err)
	}
	if cfg.Source == "" {
		t.Error("应记录配置来源说明")
	}
	if cfg.Dir != dir {
		t.Errorf("配置目录应为 BAIDU_OSS_HOME，实际 %q", cfg.Dir)
	}
}

func TestLoad_YAMLValues(t *testing.T) {
	path := writeConfig(t, `
baidu:
  app_key: AK123
  secret_key: SK456
  append_token_to_dlink: false
oss:
  endpoint: oss-cn-hangzhou.aliyuncs.com
  bucket: my-bucket
  access_key_id: LTAI-test
  access_key_secret: secret-test
  use_internal_endpoint: "true"
  storage_class: IA
transfer:
  concurrency: 8
  part_concurrency: 2
  part_size_mb: 32
  max_retry: 3
  exclude:
    - "*.tmp"
    - "cache/*"
log:
  level: debug
  format: json
`)
	t.Setenv("BAIDU_OSS_CONFIG", path)
	// 确保没有环境变量覆盖
	for _, k := range []string{"OSS_ENDPOINT", "OSS_BUCKET", "TRANSFER_CONCURRENCY", "LOG_LEVEL",
		"BAIDU_APP_KEY", "OSS_STORAGE_CLASS", "BAIDU_APPEND_TOKEN_TO_DLINK"} {
		t.Setenv(k, "")
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.Baidu.AppKey != "AK123" || cfg.Baidu.SecretKey != "SK456" {
		t.Errorf("百度凭证未正确加载: %+v", cfg.Baidu)
	}
	if cfg.Baidu.AppendTokenToDLink {
		t.Error("配置文件里显式设为 false，应被尊重")
	}
	if cfg.OSS.Bucket != "my-bucket" {
		t.Errorf("bucket = %q", cfg.OSS.Bucket)
	}
	if cfg.OSS.UseInternalEndpoint != "true" {
		t.Errorf("use_internal_endpoint = %q", cfg.OSS.UseInternalEndpoint)
	}
	if cfg.OSS.StorageClass != "IA" {
		t.Errorf("storage_class = %q", cfg.OSS.StorageClass)
	}
	if cfg.Transfer.Concurrency != 8 || cfg.Transfer.PartConcurrency != 2 || cfg.Transfer.PartSizeMB != 32 {
		t.Errorf("传输参数未正确加载: %+v", cfg.Transfer)
	}
	if len(cfg.Transfer.Exclude) != 2 || cfg.Transfer.Exclude[1] != "cache/*" {
		t.Errorf("exclude 列表未正确加载: %v", cfg.Transfer.Exclude)
	}
	if cfg.Log.Level != "debug" || cfg.Log.Format != "json" {
		t.Errorf("日志配置未正确加载: %+v", cfg.Log)
	}
	if cfg.PartSize() != 32*1024*1024 {
		t.Errorf("PartSize() = %d", cfg.PartSize())
	}
	// 状态目录默认应落在配置文件同级
	if !strings.Contains(cfg.Transfer.StateDir, filepath.Dir(path)) {
		t.Errorf("默认状态目录应在配置目录下，实际 %q", cfg.Transfer.StateDir)
	}
}

// 环境变量优先级高于配置文件。
func TestLoad_EnvOverridesFile(t *testing.T) {
	path := writeConfig(t, `
oss:
  endpoint: oss-cn-beijing.aliyuncs.com
  bucket: from-file
transfer:
  concurrency: 2
`)
	t.Setenv("BAIDU_OSS_CONFIG", path)
	t.Setenv("OSS_BUCKET", "from-env")
	t.Setenv("OSS_ENDPOINT", "oss-cn-hangzhou.aliyuncs.com")
	t.Setenv("TRANSFER_CONCURRENCY", "16")
	t.Setenv("BAIDU_APP_KEY", "env-ak")
	t.Setenv("OSS_STORAGE_CLASS", "Archive")

	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OSS.Bucket != "from-env" {
		t.Errorf("环境变量应覆盖配置文件: bucket=%q", cfg.OSS.Bucket)
	}
	if cfg.OSS.Endpoint != "oss-cn-hangzhou.aliyuncs.com" {
		t.Errorf("endpoint=%q", cfg.OSS.Endpoint)
	}
	if cfg.Transfer.Concurrency != 16 {
		t.Errorf("concurrency=%d", cfg.Transfer.Concurrency)
	}
	if cfg.Baidu.AppKey != "env-ak" {
		t.Errorf("app_key=%q", cfg.Baidu.AppKey)
	}
	if cfg.OSS.StorageClass != "Archive" {
		t.Errorf("storage_class=%q", cfg.OSS.StorageClass)
	}
}

// 兼容阿里云官方 SDK 的惯用环境变量名。
func TestLoad_AlibabaCloudEnvAliases(t *testing.T) {
	t.Setenv("BAIDU_OSS_CONFIG", filepath.Join(t.TempDir(), "nope.yaml"))
	t.Setenv("OSS_ACCESS_KEY_ID", "")
	t.Setenv("OSS_ACCESS_KEY_SECRET", "")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_ID", "alias-ak")
	t.Setenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET", "alias-sk")
	t.Setenv("ALIBABA_CLOUD_SECURITY_TOKEN", "alias-token")
	t.Setenv("OSS_ENDPOINT", "oss-cn-hangzhou.aliyuncs.com")
	t.Setenv("OSS_BUCKET", "b")

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OSS.AccessKeyID != "alias-ak" || cfg.OSS.AccessKeySecret != "alias-sk" {
		t.Errorf("应识别 ALIBABA_CLOUD_* 别名: %+v", cfg.OSS)
	}
	if cfg.OSS.SecurityToken != "alias-token" {
		t.Errorf("STS token 未识别: %q", cfg.OSS.SecurityToken)
	}
}

func TestLoad_InvalidValuesRejected(t *testing.T) {
	path := writeConfig(t, `
transfer:
  concurrency: 64
  part_concurrency: 64
`)
	t.Setenv("BAIDU_OSS_CONFIG", path)
	if _, err := Load(path); err == nil {
		t.Error("64×64=4096 并发会耗尽内存，应当被拒绝")
	}

	path2 := writeConfig(t, `
transfer:
  part_size_mb: 0
`)
	t.Setenv("BAIDU_OSS_CONFIG", path2)
	cfg, err := Load(path2)
	if err != nil {
		t.Fatalf("part_size_mb=0 应被修正为默认值而不是报错: %v", err)
	}
	if cfg.Transfer.PartSizeMB <= 0 {
		t.Error("非法值应被修正为正的默认值")
	}
}

// 时长既接受 "30s" 也接受裸秒数，写配置时更宽松。
func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"30s":   30 * time.Second,
		"30":    30 * time.Second,
		"5m":    5 * time.Minute,
		"1h30m": 90 * time.Minute,
		"":      0,
	}
	for in, want := range cases {
		got, err := parseDuration(in)
		if err != nil {
			t.Errorf("parseDuration(%q) 报错: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseDuration(%q) = %v, 期望 %v", in, got, want)
		}
	}
	if _, err := parseDuration("abc"); err == nil {
		t.Error("非法时长应报错")
	}
}

func TestRequireChecks(t *testing.T) {
	c := DefaultConfig()

	if err := c.RequireBaidu(); err == nil {
		t.Error("缺少 app_key 时 RequireBaidu 应报错")
	}
	c.Baidu.AppKey = "ak"
	if err := c.RequireBaidu(); err == nil {
		t.Error("缺少 secret_key 时应报错")
	}
	c.Baidu.SecretKey = "sk"
	if err := c.RequireBaidu(); err != nil {
		t.Errorf("凭证齐备时不应报错: %v", err)
	}

	if err := c.RequireBaiduToken(); err == nil {
		t.Error("没有 access_token 时应提示先登录")
	} else if !strings.Contains(err.Error(), "auth login") {
		t.Errorf("错误信息应引导用户去登录: %v", err)
	}

	if err := c.RequireOSS(); err == nil {
		t.Error("缺少 OSS 配置时应报错")
	}
	c.OSS.Endpoint = "oss-cn-hangzhou.aliyuncs.com"
	c.OSS.Bucket = "b"
	c.OSS.AccessKeyID = "ak"
	if err := c.RequireOSS(); err == nil {
		t.Error("缺少 AccessKeySecret 时应报错")
	}
	c.OSS.AccessKeySecret = "sk"
	if err := c.RequireOSS(); err != nil {
		t.Errorf("齐备时不应报错: %v", err)
	}
}

// 凭证缺失时的报错必须指明去哪里配、怎么配。
func TestRequireChecks_MessagesAreActionable(t *testing.T) {
	c := DefaultConfig()
	err := c.RequireOSS()
	if err == nil {
		t.Fatal("应报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "OSS_ENDPOINT") {
		t.Errorf("应提示对应的环境变量名: %s", msg)
	}

	err = c.RequireBaidu()
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "union/console") {
		t.Errorf("应给出申请 AppKey 的地址: %s", err.Error())
	}
}

func TestHomeDir_EnvOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BAIDU_OSS_HOME", dir)
	got, err := HomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if got != dir {
		t.Errorf("HomeDir() = %q, 期望 %q", got, dir)
	}
}

func TestExpandUser(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("无法确定 home 目录")
	}
	got, err := expandUser("~/x/y")
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(home, "x/y") {
		t.Errorf("expandUser(\"~/x/y\") = %q", got)
	}
	// 相对路径应被转成绝对路径，否则状态目录会随 cwd 漂移
	rel, err := expandUser("state")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(rel) {
		t.Errorf("相对路径应转为绝对路径，实际 %q", rel)
	}
	if got, _ := expandUser(""); got != "" {
		t.Errorf("空串应原样返回，实际 %q", got)
	}
}

func TestTokenPath(t *testing.T) {
	c := DefaultConfig()
	c.Dir = "/tmp/x"
	if got := c.TokenPath(); got != filepath.Join("/tmp/x", "token.json") {
		t.Errorf("TokenPath() = %q", got)
	}
}

func TestMemBudget(t *testing.T) {
	c := DefaultConfig()
	c.Transfer.PartSizeMB = 16
	c.Transfer.Concurrency = 3
	c.Transfer.PartConcurrency = 4
	want := int64(16) * 1024 * 1024 * 12
	if got := c.MemBudget(); got != want {
		t.Errorf("MemBudget() = %d, 期望 %d", got, want)
	}
}

// UA 必须按鉴权模式自动选择：两种模式的正确取值不同，用错会命中防盗链。
func TestUserAgentResolvedByMode(t *testing.T) {
	cases := []struct {
		mode    string
		wantUA  string
		wantErr bool
	}{
		{"oauth", "pan.baidu.com", false},
		{"", "pan.baidu.com", false},      // 留空默认 oauth
		{"OAUTH", "pan.baidu.com", false}, // 大小写不敏感
		{"token", "pan.baidu.com", false}, // 别名
		{"bduss", DefaultBDUSSUserAgent, false},
		{"cookie", DefaultBDUSSUserAgent, false}, // 别名
		{"BDUSS", DefaultBDUSSUserAgent, false},
	}
	for _, c := range cases {
		p := writeConfig(t, "baidu:\n  mode: \""+c.mode+"\"\n")
		t.Setenv("BAIDU_OSS_CONFIG", p)
		t.Setenv("BAIDU_MODE", "")
		t.Setenv("BAIDU_USER_AGENT", "")
		cfg, err := Load(p)
		if err != nil {
			t.Fatalf("mode=%q 加载失败: %v", c.mode, err)
		}
		if cfg.Baidu.UserAgent != c.wantUA {
			t.Errorf("mode=%q 时 UA 应为 %q，实际 %q", c.mode, c.wantUA, cfg.Baidu.UserAgent)
		}
	}
}

// 用户显式指定 UA 时必须尊重，不能被模式默认值覆盖。
func TestUserAgentExplicitWins(t *testing.T) {
	p := writeConfig(t, `
baidu:
  mode: "bduss"
  user_agent: "netdisk;11.12.3;PC;PC-Windows;10.0.19041"
`)
	t.Setenv("BAIDU_OSS_CONFIG", p)
	t.Setenv("BAIDU_USER_AGENT", "")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "netdisk;11.12.3;PC;PC-Windows;10.0.19041"
	if cfg.Baidu.UserAgent != want {
		t.Errorf("显式 UA 被覆盖了: %q", cfg.Baidu.UserAgent)
	}
}

// 环境变量 BAIDU_MODE 要能切换模式（容器/systemd 场景常用）。
func TestModeFromEnv(t *testing.T) {
	p := writeConfig(t, "baidu:\n  app_key: ak\n  secret_key: sk\n")
	t.Setenv("BAIDU_OSS_CONFIG", p)
	t.Setenv("BAIDU_MODE", "bduss")
	t.Setenv("BAIDU_BDUSS", "env-bduss-value")
	t.Setenv("BAIDU_STOKEN", "env-stoken")
	t.Setenv("BAIDU_USER_AGENT", "")

	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsBDUSS() {
		t.Error("BAIDU_MODE=bduss 应切换到 Cookie 模式")
	}
	if cfg.Baidu.BDUSS != "env-bduss-value" || cfg.Baidu.STOKEN != "env-stoken" {
		t.Errorf("Cookie 环境变量未生效: %+v", cfg.Baidu)
	}
	if cfg.Baidu.UserAgent != DefaultBDUSSUserAgent {
		t.Errorf("UA 应随模式变化，实际 %q", cfg.Baidu.UserAgent)
	}
}

// 两种模式的必填凭证不同，报错必须指对地方。
func TestRequireBaidu_PerMode(t *testing.T) {
	// OAuth 模式缺 AppKey
	c := DefaultConfig()
	c.Baidu.Mode = ModeOAuth
	c.applyDefaults()
	if err := c.RequireBaidu(); err == nil || !strings.Contains(err.Error(), "app_key") {
		t.Errorf("oauth 模式应提示缺 app_key: %v", err)
	}

	// BDUSS 模式缺 Cookie —— 不该去要 AppKey
	c2 := DefaultConfig()
	c2.Baidu.Mode = ModeBDUSS
	c2.applyDefaults()
	err := c2.RequireBaidu()
	if err == nil {
		t.Fatal("bduss 模式缺 BDUSS 应报错")
	}
	if strings.Contains(err.Error(), "app_key") {
		t.Errorf("bduss 模式不应提示 app_key: %v", err)
	}
	if !strings.Contains(err.Error(), "bduss") {
		t.Errorf("应提示如何获取 BDUSS: %v", err)
	}

	// BDUSS 模式不需要 access_token
	c2.Baidu.BDUSS = "x"
	if err := c2.RequireBaiduToken(); err != nil {
		t.Errorf("bduss 模式配好 Cookie 后不该再要求 token: %v", err)
	}

	// 未知模式必须明确报错，不能静默按 oauth 处理
	c3 := DefaultConfig()
	c3.Baidu.Mode = "whatever"
	c3.applyDefaults()
	if err := c3.RequireBaidu(); err == nil || !strings.Contains(err.Error(), "whatever") {
		t.Errorf("未知模式应报错并回显取值: %v", err)
	}
}

func TestCookiePath(t *testing.T) {
	c := DefaultConfig()
	c.Dir = "/tmp/x"
	if got := c.CookiePath(); got != filepath.Join("/tmp/x", "cookie.json") {
		t.Errorf("CookiePath() = %q", got)
	}
	// 两个凭证文件必须分开，避免 Cookie 混进可分发的配置里
	if c.CookiePath() == c.TokenPath() {
		t.Error("cookie.json 与 token.json 不应是同一路径")
	}
}
