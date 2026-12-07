package baidu

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/retry"
)

// fakeOAuth 是伪造的百度 OAuth 服务。
//
// 它记录收到的所有查询参数，这样测试就能断言"我们发出的请求确实符合
// 百度文档"—— 设备码模式的参数名很容易搞错（code vs device_code、
// response_type=device_code、authorization_declined vs access_denied），
// 一旦写错整个登录流程就废了，而且要到真机上才暴露。
type fakeOAuth struct {
	mu             sync.Mutex
	queries        []url.Values
	paths          []string
	pendCount      int // 前 N 次轮询返回 authorization_pending
	nextError      string
	deviceCodeResp string
	tokenResp      string
}

func newFakeOAuth() *fakeOAuth {
	return &fakeOAuth{
		deviceCodeResp: `{
			"device_code":"dev-code-123",
			"user_code":"8drp69hk",
			"verification_url":"https://openapi.baidu.com/device",
			"qrcode_url":"https://openapi.baidu.com/device/qrcode/abc/8drp69hk",
			"expires_in":300,
			"interval":5
		}`,
		tokenResp: `{
			"access_token":"at-new","refresh_token":"rt-new",
			"expires_in":2592000,"scope":"basic netdisk",
			"session_key":"","session_secret":""
		}`,
	}
}

func (f *fakeOAuth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.queries = append(f.queries, r.URL.Query())
	f.paths = append(f.paths, r.URL.Path)
	pend := f.pendCount
	if pend > 0 {
		f.pendCount = pend - 1
	}
	nextErr := f.nextError
	deviceResp := f.deviceCodeResp
	tokenResp := f.tokenResp
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/oauth/2.0/device/code":
		io.WriteString(w, deviceResp)
	case "/oauth/2.0/token":
		if nextErr != "" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintf(w, `{"error":%q,"error_description":"injected"}`, nextErr)
			return
		}
		if pend > 0 {
			// 百度在用户确认前返回这个错误，HTTP 400 + error 字段
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"authorization_pending","error_description":"waiting"}`)
			return
		}
		io.WriteString(w, tokenResp)
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"error":"not_found","error_description":%q}`, r.URL.Path)
	}
}

func (f *fakeOAuth) lastQuery() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) == 0 {
		return nil
	}
	return f.queries[len(f.queries)-1]
}

func (f *fakeOAuth) queryAt(i int) url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.queries) {
		return nil
	}
	return f.queries[i]
}

func testOAuther(t *testing.T, srvURL string, store TokenStore) *OAuther {
	t.Helper()
	fastPolling(t)
	return NewOAuther("APPKEY", "APPSECRET", "basic,netdisk", srvURL, "oob",
		store, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// fastPolling 把文档要求的 5 秒轮询下限临时降到 5ms，
// 否则每个设备码测试都要真等好几秒。测试结束后自动恢复。
func fastPolling(t *testing.T) {
	t.Helper()
	prev := minPollInterval
	minPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { minPollInterval = prev })
}

// ---------------------------------------------------------------------------
// 设备码模式
// ---------------------------------------------------------------------------

// 锁定文档要求的参数：response_type=device_code + client_id + scope，
// 且**不能**带 qrcode / force_login（那是授权码模式的参数）。
func TestRequestDeviceCode_UsesDocumentedParams(t *testing.T) {
	fake := newFakeOAuth()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	dc, err := o.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatalf("申请设备码失败: %v", err)
	}

	q := fake.queryAt(0)
	if q.Get("response_type") != "device_code" {
		t.Errorf("response_type 应为 device_code，实际 %q", q.Get("response_type"))
	}
	if q.Get("client_id") != "APPKEY" {
		t.Errorf("client_id = %q", q.Get("client_id"))
	}
	if q.Get("scope") != "basic,netdisk" {
		t.Errorf("scope 应为 basic,netdisk，实际 %q", q.Get("scope"))
	}
	if q.Get("qrcode") != "" || q.Get("force_login") != "" {
		t.Error("设备码接口不接受 qrcode/force_login 参数（那是授权码模式的）")
	}

	if dc.DeviceCode != "dev-code-123" {
		t.Errorf("device_code = %q", dc.DeviceCode)
	}
	if dc.UserCode != "8drp69hk" {
		t.Errorf("user_code = %q（用户需要手输这个码，解析错了就没法授权）", dc.UserCode)
	}
	if dc.VerificationURL == "" {
		t.Error("verification_url 未解析")
	}
	if dc.QRCodeURL == "" {
		t.Error("qrcode_url 未解析")
	}
	if dc.ExpiresIn != 300 || dc.Interval != 5 {
		t.Errorf("expires_in/interval = %d/%d", dc.ExpiresIn, dc.Interval)
	}
}

// 轮询必须用 code=<device_code>，不是 device_code=；grant_type=device_token。
func TestPollDeviceToken_UsesCodeParamNotDeviceCode(t *testing.T) {
	fake := newFakeOAuth()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	dir := t.TempDir()
	store, err := NewFileTokenStore(filepath.Join(dir, "token.json"))
	if err != nil {
		t.Fatal(err)
	}
	o := testOAuther(t, srv.URL, store)

	dc := &DeviceCode{DeviceCode: "dev-code-123", UserCode: "u", Interval: 0, ExpiresIn: 30}
	tok, err := o.PollDeviceToken(context.Background(), dc, nil)
	if err != nil {
		t.Fatalf("轮询失败: %v", err)
	}

	q := fake.lastQuery()
	if q.Get("grant_type") != "device_token" {
		t.Errorf("grant_type 应为 device_token，实际 %q", q.Get("grant_type"))
	}
	if q.Get("code") != "dev-code-123" {
		t.Errorf("设备码应放在 code 参数里，实际 code=%q device_code=%q",
			q.Get("code"), q.Get("device_code"))
	}
	if q.Get("client_secret") != "APPSECRET" {
		t.Error("缺少 client_secret")
	}
	if tok.AccessToken != "at-new" || tok.RefreshToken != "rt-new" {
		t.Errorf("令牌解析错误: %+v", tok)
	}
	if tok.ExpiresIn != 2592000 {
		t.Errorf("expires_in = %d", tok.ExpiresIn)
	}

	// 令牌必须已落盘
	saved, err := store.Load()
	if err != nil || saved == nil {
		t.Fatalf("令牌未持久化: %v", err)
	}
	if saved.AccessToken != "at-new" {
		t.Errorf("落盘的令牌不对: %s", saved.AccessToken)
	}
}

// 用户还没确认时应持续轮询，拿到令牌为止。
func TestPollDeviceToken_WaitsThroughPending(t *testing.T) {
	fake := newFakeOAuth()
	fake.pendCount = 3
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	dc := &DeviceCode{DeviceCode: "d", Interval: 0, ExpiresIn: 60}

	var waits int
	tok, err := o.PollDeviceToken(context.Background(), dc, func(elapsed, remaining time.Duration) {
		waits++
	})
	if err != nil {
		t.Fatalf("应在 pending 结束后成功: %v", err)
	}
	if tok.AccessToken != "at-new" {
		t.Error("令牌不对")
	}
	if waits < 3 {
		t.Errorf("应至少轮询 3 次，实际 %d", waits)
	}
}

// 用户拒绝时百度返回 authorization_declined（不是标准的 access_denied）。
func TestPollDeviceToken_Declined(t *testing.T) {
	fake := newFakeOAuth()
	fake.nextError = "authorization_declined"
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	dc := &DeviceCode{DeviceCode: "d", Interval: 0, ExpiresIn: 60}
	_, err := o.PollDeviceToken(context.Background(), dc, nil)
	if err == nil {
		t.Fatal("用户拒绝时应当报错")
	}
	if !strings.Contains(err.Error(), "拒绝") {
		t.Errorf("错误信息应说明是用户拒绝授权: %v", err)
	}
}

func TestPollDeviceToken_Expired(t *testing.T) {
	fake := newFakeOAuth()
	fake.nextError = "expired_token"
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	dc := &DeviceCode{DeviceCode: "d", Interval: 0, ExpiresIn: 60}
	_, err := o.PollDeviceToken(context.Background(), dc, nil)
	if err == nil || !strings.Contains(err.Error(), "过期") {
		t.Errorf("应提示设备码过期: %v", err)
	}
}

// 百度返回 slow_down 时必须拉长间隔，而不是原速疯狂重试
// （继续高频轮询会导致设备码被封，用户只能重新走一遍授权）。
func TestPollDeviceToken_SlowDownBacksOff(t *testing.T) {
	fake := newFakeOAuth()
	fake.nextError = "slow_down" // 每次轮询都返回 slow_down
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	dc := &DeviceCode{DeviceCode: "d", Interval: 0, ExpiresIn: 60}

	// 观察窗口 300ms：若没有退避，5ms 间隔会打出几十次请求；
	// 正确行为是收到 slow_down 后间隔 +5s，窗口内只应有 1 次请求。
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := o.PollDeviceToken(ctx, dc, nil); err == nil {
		t.Fatal("持续 slow_down 且上下文超时，应当以错误结束")
	}

	fake.mu.Lock()
	polls := len(fake.paths)
	fake.mu.Unlock()
	if polls != 1 {
		t.Errorf("收到 slow_down 后应退避 5 秒，300ms 窗口内只该有 1 次请求，实际 %d 次", polls)
	}
}

// 轮询间隔下限必须在两处都生效：即使 DeviceCode 被手工构造成 Interval=0，
// 也不能真的 0 间隔狂打接口。
func TestPollInterval_EnforcesFloor(t *testing.T) {
	defer func(v time.Duration) { minPollInterval = v }(minPollInterval)
	minPollInterval = 5 * time.Second

	if got := pollInterval(&DeviceCode{Interval: 0}); got != 5*time.Second {
		t.Errorf("Interval=0 应被抬到 5s，实际 %v", got)
	}
	if got := pollInterval(&DeviceCode{Interval: 1}); got != 5*time.Second {
		t.Errorf("Interval=1 低于文档下限，应抬到 5s，实际 %v", got)
	}
	if got := pollInterval(&DeviceCode{Interval: 10}); got != 10*time.Second {
		t.Errorf("Interval=10 应原样保留，实际 %v", got)
	}
}

// 轮询间隔必须 >= 5 秒（文档硬性要求，"每两次请求时间间隔应大于 5 秒"）。
func TestRequestDeviceCode_IntervalFloor(t *testing.T) {
	fake := newFakeOAuth()
	fake.deviceCodeResp = `{"device_code":"d","user_code":"u","expires_in":300,"interval":1}`
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	// 这个用例要验证的正是"生产环境的 5 秒下限"，所以撤销测试注入的快速轮询
	minPollInterval = 5 * time.Second

	dc, err := o.RequestDeviceCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if dc.Interval != 5 {
		t.Errorf("服务端给 interval=1，应被抬到文档要求的 5 秒，实际 %d", dc.Interval)
	}
}

// 二维码内容按文档规则拼接：/device?display=mobile&code=<user_code>
func TestDeviceCode_MobileQRContent(t *testing.T) {
	dc := &DeviceCode{UserCode: "8drp69hk"}
	got := dc.MobileQRContent("https://openapi.baidu.com")
	want := "https://openapi.baidu.com/device?display=mobile&code=8drp69hk"
	if got != want {
		t.Errorf("MobileQRContent() = %q\n期望 %q", got, want)
	}
	// 没有 user_code 时退回 qrcode_url
	dc2 := &DeviceCode{QRCodeURL: "https://x/qr"}
	if got := dc2.MobileQRContent(""); got != "https://x/qr" {
		t.Errorf("应回退到 qrcode_url，实际 %q", got)
	}
}

// ---------------------------------------------------------------------------
// 授权码模式
// ---------------------------------------------------------------------------

func TestAuthorizeURL(t *testing.T) {
	o := NewOAuther("APPKEY", "SECRET", "basic,netdisk",
		"https://openapi.baidu.com", "oob", nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	u, err := url.Parse(o.AuthorizeURL())
	if err != nil {
		t.Fatal(err)
	}
	if u.Path != "/oauth/2.0/authorize" {
		t.Errorf("path = %q", u.Path)
	}
	q := u.Query()
	if q.Get("response_type") != "code" {
		t.Errorf("response_type = %q", q.Get("response_type"))
	}
	if q.Get("client_id") != "APPKEY" {
		t.Errorf("client_id = %q", q.Get("client_id"))
	}
	// scope 缺 netdisk 是最常见的"授权成功但调不了网盘接口"原因
	if q.Get("scope") != "basic,netdisk" {
		t.Errorf("scope 必须含 netdisk，实际 %q", q.Get("scope"))
	}
	if q.Get("redirect_uri") != "oob" {
		t.Errorf("redirect_uri = %q", q.Get("redirect_uri"))
	}
}

func TestExchangeCode(t *testing.T) {
	fake := newFakeOAuth()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	dir := t.TempDir()
	store, _ := NewFileTokenStore(filepath.Join(dir, "token.json"))
	o := testOAuther(t, srv.URL, store)

	tok, err := o.ExchangeCode(context.Background(), "AUTHCODE", "oob")
	if err != nil {
		t.Fatalf("换取令牌失败: %v", err)
	}
	q := fake.lastQuery()
	if q.Get("grant_type") != "authorization_code" {
		t.Errorf("grant_type = %q", q.Get("grant_type"))
	}
	if q.Get("code") != "AUTHCODE" {
		t.Errorf("code = %q", q.Get("code"))
	}
	if q.Get("redirect_uri") != "oob" {
		t.Errorf("redirect_uri 必须与获取 code 时一致，实际 %q", q.Get("redirect_uri"))
	}
	if tok.AccessToken != "at-new" {
		t.Error("令牌解析错误")
	}
}

func TestExchangeCode_OAuthErrorIsReported(t *testing.T) {
	fake := newFakeOAuth()
	fake.nextError = "invalid_grant" // 授权码只能用一次，重复使用就是这个错
	srv := httptest.NewServer(fake)
	defer srv.Close()

	o := testOAuther(t, srv.URL, nil)
	_, err := o.ExchangeCode(context.Background(), "USED-CODE", "oob")
	if err == nil {
		t.Fatal("无效的授权码应当报错")
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("错误信息应包含百度的 error 值: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 刷新令牌
// ---------------------------------------------------------------------------

// refresh_token 单次有效：刷新后必须把**新的** refresh_token 落盘，
// 否则下一次刷新就会失败，用户只能重新授权。
func TestRefresh_PersistsNewRefreshToken(t *testing.T) {
	fake := newFakeOAuth()
	fake.tokenResp = `{"access_token":"at-2","refresh_token":"rt-2","expires_in":2592000,"scope":"basic netdisk"}`
	srv := httptest.NewServer(fake)
	defer srv.Close()

	dir := t.TempDir()
	store, _ := NewFileTokenStore(filepath.Join(dir, "token.json"))
	if err := store.Save(&Token{AccessToken: "at-1", RefreshToken: "rt-1"}); err != nil {
		t.Fatal(err)
	}
	o := testOAuther(t, srv.URL, store)

	tok, err := o.Refresh(context.Background(), "rt-1")
	if err != nil {
		t.Fatalf("刷新失败: %v", err)
	}
	if tok.RefreshToken != "rt-2" {
		t.Errorf("应返回新的 refresh_token，实际 %q", tok.RefreshToken)
	}

	saved, _ := store.Load()
	if saved == nil || saved.RefreshToken != "rt-2" {
		t.Errorf("新的 refresh_token 必须落盘，实际 %+v", saved)
	}
	q := fake.lastQuery()
	if q.Get("grant_type") != "refresh_token" || q.Get("refresh_token") != "rt-1" {
		t.Errorf("刷新请求参数不对: %v", q)
	}
}

func TestRefresh_RejectsEmptyToken(t *testing.T) {
	o := testOAuther(t, "http://127.0.0.1:1", nil)
	if _, err := o.Refresh(context.Background(), "  "); err == nil {
		t.Error("空 refresh_token 应当报错并提示重新登录")
	} else if !strings.Contains(err.Error(), "auth login") {
		t.Errorf("错误信息应引导重新登录: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 令牌存储
// ---------------------------------------------------------------------------

func TestFileTokenStore_RoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "token.json") // 目录不存在，应自动创建
	store, err := NewFileTokenStore(path)
	if err != nil {
		t.Fatalf("创建存储失败: %v", err)
	}
	if store.Path() != path {
		t.Errorf("Path() = %q", store.Path())
	}

	// 不存在时返回 (nil, nil)
	got, err := store.Load()
	if err != nil || got != nil {
		t.Fatalf("空存储应返回 (nil,nil)，实际 (%v, %v)", got, err)
	}

	tok := &Token{
		AccessToken: "at", RefreshToken: "rt", ExpiresIn: 3600,
		Scope: "basic netdisk", Account: "my-netdisk",
	}
	tok.finalize()
	if err := store.Save(tok); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	// 令牌是敏感凭证，权限必须是 0600
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("令牌文件权限应为 0600，实际 %04o（其它用户可读取凭证）", perm)
	}

	loaded, err := store.Load()
	if err != nil || loaded == nil {
		t.Fatalf("读取失败: %v", err)
	}
	if loaded.AccessToken != "at" || loaded.RefreshToken != "rt" || loaded.Account != "my-netdisk" {
		t.Errorf("字段未正确往返: %+v", loaded)
	}
	if loaded.ExpiresAt.IsZero() {
		t.Error("过期时间应被保留，否则无法判断何时刷新")
	}

	// 空 access_token 视为无效
	if err := store.Save(&Token{AccessToken: ""}); err != nil {
		t.Fatal(err)
	}
	if again, _ := store.Load(); again != nil {
		t.Error("空令牌应被当作不存在")
	}

	// 损坏的文件应报错而不是 panic
	os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := store.Load(); err == nil {
		t.Error("损坏的令牌文件应当报错")
	}
}

func TestToken_ExpirySafetyMargin(t *testing.T) {
	tok := &Token{AccessToken: "x", ExpiresIn: 3600}
	tok.finalize()
	// 应预留 5 分钟余量，避免请求途中刚好过期
	remaining := tok.Remaining()
	if remaining > 56*time.Minute {
		t.Errorf("未预留安全余量，剩余 %v", remaining)
	}
	if remaining < 50*time.Minute {
		t.Errorf("余量扣得太多，剩余 %v", remaining)
	}

	// 极短有效期不应把过期时间算到过去
	short := &Token{AccessToken: "x", ExpiresIn: 60}
	short.finalize()
	if short.Expired() {
		t.Error("60 秒有效期的新令牌不应立即被判为过期")
	}
	if short.ExpiresAt.Before(short.ObtainedAt) {
		t.Error("过期时间早于获取时间，计算有误")
	}
}

// ---------------------------------------------------------------------------
// 客户端令牌自动刷新
// ---------------------------------------------------------------------------

// 服务端返回 token 失效（errno=-6/20016）时，客户端应自动刷新并重试。
func TestClient_AutoRefreshOnTokenExpired(t *testing.T) {
	var (
		mu        sync.Mutex
		calls     int
		refreshed bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		mu.Lock()
		defer mu.Unlock()

		if r.URL.Path == "/oauth/2.0/token" {
			refreshed = true
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"access_token":"at-refreshed","refresh_token":"rt-2","expires_in":2592000,"scope":"basic netdisk"}`)
			return
		}
		if r.URL.Path == "/rest/2.0/xpan/nas" && q.Get("method") == "uinfo" {
			calls++
			w.Header().Set("Content-Type", "application/json")
			if q.Get("access_token") == "at-stale" {
				// 官方 FAQ：token 失效时 uinfo 返回 errno=-6
				io.WriteString(w, `{"errno":-6,"errmsg":"Invalid Bduss","request_id":"1"}`)
				return
			}
			io.WriteString(w, `{"errno":0,"baidu_name":"u","netdisk_name":"n","uk":1,"vip_type":2,"request_id":"1"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	dir := t.TempDir()
	store, _ := NewFileTokenStore(filepath.Join(dir, "token.json"))
	o := NewOAuther("AK", "SK", "basic,netdisk", srv.URL, "oob", store,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	stale := &Token{
		AccessToken: "at-stale", RefreshToken: "rt-1",
		ExpiresAt: time.Now().Add(time.Hour), // 本地看还没过期，但服务端说失效了
	}
	c := NewClient(o, stale, Options{
		BaseURL: srv.URL, UserAgent: "pan.baidu.com",
		Retry: retryDefault(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	info, err := c.UserInfo(context.Background())
	if err != nil {
		t.Fatalf("应在自动刷新后成功，实际报错: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !refreshed {
		t.Error("errno=-6 时应触发令牌刷新")
	}
	if calls < 2 {
		t.Errorf("刷新后应重试请求，实际只调用了 %d 次", calls)
	}
	if info.VipType != 2 {
		t.Errorf("解析结果不对: %+v", info)
	}
	// 刷新后的新令牌（含新 refresh_token）必须落盘
	saved, _ := store.Load()
	if saved == nil || saved.RefreshToken != "rt-2" {
		t.Errorf("刷新后未持久化新令牌: %+v", saved)
	}
}

// 用户主动撤销授权（errno=20017）时刷新也没用，必须立即失败并提示重新登录。
func TestClient_RevokedTokenIsNotRetried(t *testing.T) {
	var calls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"errno":20017,"errmsg":"access_token invalid","request_id":"1"}`)
	}))
	defer srv.Close()

	c := NewClient(nil, &Token{AccessToken: "at", ExpiresAt: time.Now().Add(time.Hour)}, Options{
		BaseURL: srv.URL, Retry: retryDefault(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	_, err := c.UserInfo(context.Background())
	if err == nil {
		t.Fatal("应当报错")
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Errorf("令牌被撤销时不应重试，实际调用了 %d 次", n)
	}
	if !strings.Contains(err.Error(), "20017") {
		t.Errorf("错误信息应包含 errno: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 用户信息 / 容量（对着 testkit 假网盘）
// ---------------------------------------------------------------------------

func TestUserInfoAndQuota(t *testing.T) {
	fakeBD := newBaiduServer(t)
	defer fakeBD.Close()

	c := NewClient(nil, &Token{AccessToken: "at", ExpiresAt: time.Now().Add(time.Hour)}, Options{
		BaseURL: fakeBD.URL, Retry: retryDefault(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	info, err := c.UserInfo(context.Background())
	if err != nil {
		t.Fatalf("获取用户信息失败: %v", err)
	}
	if info.BaiduName == "" || info.NetdiskName == "" {
		t.Errorf("用户名字段为空: %+v", info)
	}
	// 必须带 vip_version=v2，否则 vip_type 语义不对
	if v := fakeBD.queryAt(0).Get("vip_version"); v != "v2" {
		t.Errorf("uinfo 应带 vip_version=v2，实际 %q", v)
	}

	q, err := c.Quota(context.Background())
	if err != nil {
		t.Fatalf("获取容量失败: %v", err)
	}
	if q.Total <= 0 || q.Used <= 0 {
		t.Errorf("容量字段解析错误: %+v", q)
	}
}

func TestQuota_PathHasNoMethodParam(t *testing.T) {
	fakeBD := newBaiduServer(t)
	defer fakeBD.Close()

	c := NewClient(nil, &Token{AccessToken: "at", ExpiresAt: time.Now().Add(time.Hour)}, Options{
		BaseURL: fakeBD.URL, Retry: retryDefault(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if _, err := c.Quota(context.Background()); err != nil {
		t.Fatal(err)
	}
	// /api/quota 是老接口，没有 method 参数
	for _, p := range fakeBD.paths {
		if strings.Contains(p, "/api/quota") {
			return
		}
	}
	t.Errorf("应请求 /api/quota，实际请求了 %v", fakeBD.paths)
}

// newBaiduServer 起一个同时提供 xpan 与 OAuth 端点的假服务器。
func newBaiduServer(t *testing.T) *fakeOAuth2 {
	t.Helper()
	f := &fakeOAuth2{}
	f.srv = httptest.NewServer(f)
	f.URL = f.srv.URL
	return f
}

type fakeOAuth2 struct {
	srv     *httptest.Server
	URL     string
	mu      sync.Mutex
	queries []url.Values
	paths   []string
}

func (f *fakeOAuth2) Close() { f.srv.Close() }

func (f *fakeOAuth2) queryAt(i int) url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.queries) {
		return nil
	}
	return f.queries[i]
}

func (f *fakeOAuth2) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.queries = append(f.queries, r.URL.Query())
	f.paths = append(f.paths, r.URL.Path)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/rest/2.0/xpan/nas" && r.URL.Query().Get("method") == "uinfo":
		io.WriteString(w, `{"errno":0,"baidu_name":"测试用户","netdisk_name":"test-nd","uk":208281036,"vip_type":2,"request_id":"999"}`)
	case r.URL.Path == "/api/quota":
		io.WriteString(w, `{"errno":0,"total":2205465706496,"used":686653888910,"free":1518811817586,"expire":false,"request_id":4890482559098510375}`)
	default:
		io.WriteString(w, `{"errno":3,"errmsg":"unsupported"}`)
	}
}

// retryDefault 返回测试用的重试配置：最多 3 次尝试、1ms 退避，
// 既能覆盖"自动刷新后重试"的路径，又不会拖慢测试。
func retryDefault() retry.Config { return retry.Default(3, time.Millisecond) }
