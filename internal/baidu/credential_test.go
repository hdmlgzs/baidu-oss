package baidu

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"github.com/hdmlgzs/baidu-oss/internal/testkit"
)

// ---------------------------------------------------------------------------
// OAuth 凭证
// ---------------------------------------------------------------------------

func testOAuthCred(appendToken bool) *OAuthCredential {
	tok := &Token{
		AccessToken: "AT-123", RefreshToken: "RT-1",
		ExpiresAt: time.Now().Add(time.Hour),
	}
	return NewOAuthCredential(nil, tok, appendToken, "", nil)
}

// OAuth 模式：access_token 必须放在 query 参数里。
func TestOAuthCredential_SignAPI(t *testing.T) {
	c := testOAuthCred(true)
	q := url.Values{}
	h := http.Header{}
	if err := c.SignAPI(context.Background(), q, h); err != nil {
		t.Fatalf("加签失败: %v", err)
	}
	if q.Get("access_token") != "AT-123" {
		t.Errorf("access_token 未写入 query: %v", q)
	}
	if h.Get("Cookie") != "" {
		t.Error("OAuth 模式不应设置 Cookie")
	}
	if c.Mode() != ModeOAuth {
		t.Errorf("Mode() = %q", c.Mode())
	}
}

// 文档要求：dlink 必须拼接 &access_token=，且不能重复拼接。
func TestOAuthCredential_SignDownloadAppendsToken(t *testing.T) {
	c := testOAuthCred(true)
	u, _ := url.Parse("https://d.pcs.baidu.com/file/abc?fid=1&sign=xyz")
	if err := c.SignDownload(context.Background(), u, http.Header{}); err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("access_token") != "AT-123" {
		t.Errorf("dlink 未拼接 access_token: %s", u.String())
	}
	// 原有查询参数必须原样保留，否则签名校验失败（errno=31362）
	if u.Query().Get("fid") != "1" || u.Query().Get("sign") != "xyz" {
		t.Errorf("dlink 原有参数被破坏: %s", u.String())
	}

	// 已自带 token 时不重复拼接
	u2, _ := url.Parse("https://d.pcs.baidu.com/file/abc?access_token=preset")
	if err := c.SignDownload(context.Background(), u2, http.Header{}); err != nil {
		t.Fatal(err)
	}
	if got := u2.Query().Get("access_token"); got != "preset" {
		t.Errorf("应保留 dlink 自带的 token，实际 %q", got)
	}
	if strings.Count(u2.RawQuery, "access_token=") != 1 {
		t.Errorf("access_token 被重复拼接: %s", u2.RawQuery)
	}
}

func TestOAuthCredential_AppendTokenDisabled(t *testing.T) {
	c := testOAuthCred(false)
	u, _ := url.Parse("https://d.pcs.baidu.com/file/abc?fid=1")
	if err := c.SignDownload(context.Background(), u, http.Header{}); err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("access_token") != "" {
		t.Errorf("appendToken=false 时不应拼接: %s", u.String())
	}
}

// OAuth 模式的 UA 必须是 pan.baidu.com（文档硬要求）。
func TestOAuthCredential_UserAgent(t *testing.T) {
	if got := testOAuthCred(true).UserAgent(); got != "pan.baidu.com" {
		t.Errorf("默认 UA = %q, 期望 pan.baidu.com", got)
	}
	c := NewOAuthCredential(nil, nil, true, "custom-ua", nil)
	if got := c.UserAgent(); got != "custom-ua" {
		t.Errorf("自定义 UA 未生效: %q", got)
	}
}

func TestOAuthCredential_Available(t *testing.T) {
	if testOAuthCred(true).Available() != true {
		t.Error("有令牌时应为 true")
	}
	if NewOAuthCredential(nil, nil, true, "", nil).Available() {
		t.Error("无令牌时应为 false")
	}
	if NewOAuthCredential(nil, &Token{}, true, "", nil).Available() {
		t.Error("空 access_token 应为 false")
	}
}

// Describe 不得泄漏完整令牌 —— 这段文字会出现在 doctor 输出和日志里。
func TestOAuthCredential_DescribeMasksSecret(t *testing.T) {
	c := NewOAuthCredential(nil, &Token{
		AccessToken:  "121.aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		RefreshToken: "127.bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ExpiresAt:    time.Now().Add(time.Hour),
	}, true, "", nil)
	desc := c.Describe()
	if strings.Contains(desc, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa") {
		t.Errorf("Describe 泄漏了完整 access_token: %s", desc)
	}
	if strings.Contains(desc, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb") {
		t.Errorf("Describe 泄漏了完整 refresh_token: %s", desc)
	}
	if !strings.Contains(desc, "剩余") {
		t.Errorf("应展示剩余有效期: %s", desc)
	}
}

// ---------------------------------------------------------------------------
// BDUSS 凭证
// ---------------------------------------------------------------------------

func TestBDUSSCredential_SignAPISetsCookie(t *testing.T) {
	c := NewBDUSSCredential("BDUSS-VALUE", "STOKEN-VALUE", "PTOKEN-VALUE", "", "")
	q := url.Values{}
	h := http.Header{}
	if err := c.SignAPI(context.Background(), q, h); err != nil {
		t.Fatalf("加签失败: %v", err)
	}
	cookie := h.Get("Cookie")
	for _, want := range []string{"BDUSS=BDUSS-VALUE", "STOKEN=STOKEN-VALUE", "PTOKEN=PTOKEN-VALUE"} {
		if !strings.Contains(cookie, want) {
			t.Errorf("Cookie 缺少 %q，实际: %s", want, cookie)
		}
	}
	// Cookie 模式不应往 query 里塞 access_token
	if q.Get("access_token") != "" {
		t.Errorf("BDUSS 模式不应设置 access_token: %v", q)
	}
	if c.Mode() != ModeBDUSS {
		t.Errorf("Mode() = %q", c.Mode())
	}
}

// 下载请求同样要带 Cookie —— dlink 在 d.pcs.baidu.com 上，
// Go 跨主机重定向默认会丢弃 Cookie，所以每次都要重新加签。
func TestBDUSSCredential_SignDownloadSetsCookie(t *testing.T) {
	c := NewBDUSSCredential("BDUSS-VALUE", "STOKEN-VALUE", "", "", "")
	u, _ := url.Parse("https://d.pcs.baidu.com/file/abc?fid=1")
	h := http.Header{}
	if err := c.SignDownload(context.Background(), u, h); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.Get("Cookie"), "BDUSS=BDUSS-VALUE") {
		t.Errorf("下载请求未带 Cookie: %q", h.Get("Cookie"))
	}
	if u.Query().Get("access_token") != "" {
		t.Error("BDUSS 模式不应给 dlink 拼 access_token")
	}
}

// 缺 BDUSS 时必须明确报错，而不是发一个注定失败的请求。
func TestBDUSSCredential_RequiresBDUSS(t *testing.T) {
	c := NewBDUSSCredential("", "", "", "", "")
	if c.Available() {
		t.Error("没有 BDUSS 时 Available 应为 false")
	}
	err := c.SignAPI(context.Background(), url.Values{}, http.Header{})
	if err == nil {
		t.Fatal("缺 BDUSS 应报错")
	}
	if !strings.Contains(err.Error(), "auth login --mode bduss") {
		t.Errorf("错误应引导用户去配置: %v", err)
	}
	if err := c.SignDownload(context.Background(), &url.URL{}, http.Header{}); err == nil {
		t.Error("下载加签也应报错")
	}
}

// Cookie 模式的默认 UA 是客户端 UA，不是 pan.baidu.com。
func TestBDUSSCredential_UserAgent(t *testing.T) {
	if got := NewBDUSSCredential("x", "", "", "", "").UserAgent(); got != DefaultBDUSSUserAgent {
		t.Errorf("默认 UA = %q, 期望 %q", got, DefaultBDUSSUserAgent)
	}
	custom := "netdisk;11.12.3;PC;PC-Windows;10.0.19041"
	if got := NewBDUSSCredential("x", "", "", "", custom).UserAgent(); got != custom {
		t.Errorf("自定义 UA 未生效: %q", got)
	}
}

func TestBDUSSCredential_ExtraCookiesAndDescribe(t *testing.T) {
	c := NewBDUSSCredential("BDUSSLONGVALUE123", "STOK", "", "BAIDUID=abc; locale=zh", "")
	cookie := c.Cookie()
	if !strings.Contains(cookie, "BAIDUID=abc") || !strings.Contains(cookie, "locale=zh") {
		t.Errorf("额外 Cookie 未附加: %s", cookie)
	}
	desc := c.Describe()
	if strings.Contains(desc, "BDUSSLONGVALUE123") {
		t.Errorf("Describe 泄漏了完整 BDUSS: %s", desc)
	}
	if !strings.Contains(desc, "BDUSS=") {
		t.Errorf("应显示打码后的 BDUSS: %s", desc)
	}
}

// ---------------------------------------------------------------------------
// Cookie 持久化
// ---------------------------------------------------------------------------

func TestFileCookieStore_RoundTripAndPermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "cookie.json")
	store, err := NewFileCookieStore(path)
	if err != nil {
		t.Fatalf("创建失败（应自动建目录）: %v", err)
	}
	if store.Path() != path {
		t.Errorf("Path() = %q", store.Path())
	}

	got, err := store.Load()
	if err != nil || got != nil {
		t.Fatalf("空存储应返回 (nil,nil)，实际 (%v, %v)", got, err)
	}

	ck := &CookieSet{
		BDUSS: "BDUSS-VALUE", STOKEN: "STOKEN-VALUE",
		ExtraCookies: "BAIDUID=x", Account: "myaccount",
	}
	if err := store.Save(ck); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	// BDUSS 等同账号密码，权限必须收紧到 0600
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("cookie 文件权限应为 0600，实际 %04o（其它用户可读取凭证）", perm)
	}

	loaded, err := store.Load()
	if err != nil || loaded == nil {
		t.Fatalf("读取失败: %v", err)
	}
	if loaded.BDUSS != "BDUSS-VALUE" || loaded.STOKEN != "STOKEN-VALUE" ||
		loaded.ExtraCookies != "BAIDUID=x" || loaded.Account != "myaccount" {
		t.Errorf("字段未正确往返: %+v", loaded)
	}
	if loaded.SavedAt.IsZero() {
		t.Error("应记录保存时间，便于提示 Cookie 可能已过期")
	}

	// 空 BDUSS 视为无效
	if err := store.Save(&CookieSet{BDUSS: "  "}); err != nil {
		t.Fatal(err)
	}
	if again, _ := store.Load(); again != nil {
		t.Error("空 BDUSS 应被当作不存在")
	}

	// 损坏文件应报错而非 panic
	os.WriteFile(path, []byte("{bad json"), 0o600)
	if _, err := store.Load(); err == nil {
		t.Error("损坏的 cookie 文件应报错")
	}

	// Delete 幂等
	if err := store.Delete(); err != nil {
		t.Errorf("删除失败: %v", err)
	}
	if err := store.Delete(); err != nil {
		t.Errorf("重复删除不应报错: %v", err)
	}
}

func TestMaskToken(t *testing.T) {
	cases := map[string]string{
		"":                       "***",
		"short":                  "***",
		"12345678":               "***",
		"123456789012":           "123***012",
		"abcdefghijklmnopqrstuv": "abcdef...stuv",
	}
	for in, want := range cases {
		if got := maskToken(in); got != want {
			t.Errorf("maskToken(%q) = %q, 期望 %q", in, got, want)
		}
		if in != "" && maskToken(in) == in {
			t.Errorf("maskToken(%q) 不应原样返回", in)
		}
	}
}

// ---------------------------------------------------------------------------
// API 方言差异
// ---------------------------------------------------------------------------

// 两套接口的路径/参数差异是 BDUSS 模式能否跑通的关键，用测试锁死。
func TestAPIProfileDifferences(t *testing.T) {
	open := OpenAPIProfile()
	web := WebAPIProfile()

	if open.ListPath != "/rest/2.0/xpan/file" || open.ListMethod != "list" {
		t.Errorf("xpan 列表接口不符: %s %s", open.ListPath, open.ListMethod)
	}
	if open.ListPaging != pagingStart {
		t.Errorf("xpan 用 start 偏移分页，实际 %q", open.ListPaging)
	}
	if !open.supportsListAll() {
		t.Error("xpan 应支持 listall 递归接口")
	}
	if open.ListAllPath != "/rest/2.0/xpan/multimedia" || open.ListAllDirParam != "path" {
		t.Errorf("xpan listall 参数不符: %s %s", open.ListAllPath, open.ListAllDirParam)
	}
	if !open.MetasByFSIDs {
		t.Error("xpan filemetas 用 fsids 定位文件")
	}

	if web.ListPath != "/api/list" {
		t.Errorf("网页版列表接口不符: %s", web.ListPath)
	}
	// 网页版也必须用 start 偏移分页。
	//
	// 早期实现误以为网页版用 page 页码，实测（2026-11-21）发现服务端
	// **完全忽略 page 参数**：page=1/2/3 都返回同一批前 1000 条；
	// 而 start=0/1000/2000 能正确返回不同批次。
	// 用错参数会导致任何超过 1000 个文件的目录被静默截断。
	if web.ListPaging != pagingStart {
		t.Errorf("网页版也必须用 start 偏移分页（page 会被服务端忽略，导致目录被截断），实际 %q",
			web.ListPaging)
	}
	// 网页版没有递归接口 —— 必须走 BFS，否则会在不存在的路径上浪费请求
	if web.supportsListAll() {
		t.Error("网页版没有 listall 接口")
	}
	if web.MetasByFSIDs {
		t.Error("网页版 filemetas 只认 target（路径数组），不认 fsids")
	}
	if web.MetasPath != "/api/filemetas" {
		t.Errorf("网页版 filemetas 路径不符: %s", web.MetasPath)
	}
	// 网页版必须带 app_id 等固定参数，否则可能返回异常结构
	for _, k := range []string{"app_id", "channel", "web", "clienttype"} {
		if web.ExtraQuery.Get(k) == "" {
			t.Errorf("网页版缺少必需的固定参数 %q", k)
		}
	}
	if open.ExtraQuery != nil && len(open.ExtraQuery) > 0 {
		t.Errorf("xpan 不需要额外固定参数，实际 %v", open.ExtraQuery)
	}
}

// 网页版的 filemetas 响应把条目放在 info 字段，xpan(fsids) 放在 list。
// Entries() 必须两者都能取到，否则 BDUSS 模式拿不到 dlink。
func TestMetaResponse_EntriesAcceptsBothFields(t *testing.T) {
	var fromList metaResponse
	if err := json.Unmarshal([]byte(`{"errno":0,"list":[{"fs_id":1,"filename":"a"}]}`), &fromList); err != nil {
		t.Fatal(err)
	}
	if len(fromList.Entries()) != 1 || fromList.Entries()[0].FileName() != "a" {
		t.Errorf("list 字段未正确读取: %+v", fromList.Entries())
	}

	var fromInfo metaResponse
	if err := json.Unmarshal([]byte(`{"errno":0,"info":[{"fs_id":2,"server_filename":"b"}]}`), &fromInfo); err != nil {
		t.Fatal(err)
	}
	if len(fromInfo.Entries()) != 1 || fromInfo.Entries()[0].FileName() != "b" {
		t.Errorf("info 字段未正确读取: %+v", fromInfo.Entries())
	}

	// 两个都为空时返回空切片而不是 nil panic
	var empty metaResponse
	_ = json.Unmarshal([]byte(`{"errno":0}`), &empty)
	if len(empty.Entries()) != 0 {
		t.Error("应为空")
	}
}

// errno=1 是网页版最常见的偶发错误，必须可重试。
//
// 实测（2026-11-21）：同一目录同一请求第一次返回 errno=1，几秒后重试即成功。
// 如果按永久失败处理，一次抖动就会让整个目录扫描中止、丢掉该目录全部文件。
func TestAPIError_GenericErrnoIsRetryable(t *testing.T) {
	e := &APIError{Errno: ErrnoGeneric}
	if !e.IsRetryable() {
		t.Error("errno=1 应判定为可重试")
	}
	if !e.IsRateLimited() {
		t.Error("errno=1 应走限流/偶发分支以触发退避重试")
	}
	if e.Error() == "" {
		t.Error("应提供可读的错误描述")
	}
}

// 单个子目录列举失败不应中止整棵树遍历。
func TestWalk_ToleratesSubdirFailure(t *testing.T) {
	files := []testkit.BaiduFile{
		{FSID: 1, Path: "/tree/a/x.txt", Size: 10},
		{FSID: 2, Path: "/tree/b/y.txt", Size: 20},
		{FSID: 3, Path: "/tree/c/z.txt", Size: 30},
	}
	fakeBD := testkit.NewBaidu(files...)
	fakeBD.WebAPI = true
	defer fakeBD.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cred := NewBDUSSCredential("BD", "ST", "", "", "")
	c := NewClientWithCredential(cred, WebAPIProfile(), Options{
		BaseURL: fakeBD.URL(), Retry: retry.Default(1, time.Millisecond), Log: log,
	})

	var found []string
	err := c.Walk(context.Background(), "/tree", WalkOptions{}, func(e FileEntry) error {
		found = append(found, e.Path)
		return nil
	})
	if err != nil {
		t.Fatalf("遍历不应失败: %v", err)
	}
	if len(found) != 3 {
		t.Errorf("应遍历到 3 个文件，实际 %d 个", len(found))
	}
}
