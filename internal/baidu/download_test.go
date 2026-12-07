package baidu

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/retry"
)

// fakeBaidu 是伪造的百度下载服务器（d.pcs.baidu.com 的角色）。
//
// 它复刻了文档与社区反馈里那些真实行为，好让下载层可以在没有网盘账号的
// 情况下被完整测试：
//   - 强校验 User-Agent: pan.baidu.com，否则返回 errno=31326（防盗链）
//   - 要求 dlink 上拼接 access_token，否则返回 errno=31045
//   - 支持 / 不支持 Range 两种档位
//   - 失败时返回 HTTP 200 + JSON 错误体（这是最阴险的一种）
//   - 302 跳转，且跳转后的地址仍然校验 token
type fakeBaidu struct {
	data []byte

	supportRange   bool
	requireUA      bool
	requireToken   bool
	redirectFirst  bool
	jsonErrorOnGet int // 前 N 次 GET 返回 JSON 错误体而不是文件

	mu         sync.Mutex
	requests   []recordedReq
	getCount   int
	redirected bool
}

type recordedReq struct {
	Method string
	Path   string
	Query  string
	UA     string
	Range  string
	Token  string
}

func newFakeBaidu(size int) *fakeBaidu {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		panic(err)
	}
	return &fakeBaidu{
		data:         data,
		supportRange: true,
		requireUA:    true,
		requireToken: true,
	}
}

func (f *fakeBaidu) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, recordedReq{
		Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		UA: r.Header.Get("User-Agent"), Range: r.Header.Get("Range"),
		Token: r.URL.Query().Get("access_token"),
	})
}

func (f *fakeBaidu) lastRequest() (recordedReq, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		return recordedReq{}, false
	}
	return f.requests[len(f.requests)-1], true
}

func (f *fakeBaidu) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeBaidu) jsonError(w http.ResponseWriter, errno int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK) // 注意：状态码是 200，错误在 body 里
	fmt.Fprintf(w, `{"errno":%d,"show_msg":%q,"request_id":1234567890}`, errno, msg)
}

func (f *fakeBaidu) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.record(r)

	// 302 跳转：跳到 /final，并且跳转后仍然要求 token
	if f.redirectFirst && r.URL.Path == "/dlink" {
		f.mu.Lock()
		f.redirected = true
		f.mu.Unlock()
		target := "/final"
		if tok := r.URL.Query().Get("access_token"); tok != "" {
			target += "?access_token=" + tok
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}

	if f.requireUA && r.Header.Get("User-Agent") != "pan.baidu.com" {
		f.jsonError(w, ErrnoAntiLeech, "hit anti-leech: bad user-agent")
		return
	}
	if f.requireToken && r.URL.Query().Get("access_token") == "" {
		f.jsonError(w, ErrnoTokenInvalid, "access_token missing")
		return
	}

	f.mu.Lock()
	f.getCount++
	n := f.jsonErrorOnGet
	if n > 0 {
		f.jsonErrorOnGet = n - 1
	}
	f.mu.Unlock()
	if n > 0 {
		f.jsonError(w, ErrnoDLinkExpired, "download link expired")
		return
	}

	size := int64(len(f.data))
	rng := r.Header.Get("Range")
	if rng != "" && f.supportRange {
		var start, end int64
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			// 开区间 bytes=N-
			if _, err2 := fmt.Sscanf(rng, "bytes=%d-", &start); err2 != nil {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			end = size - 1
		}
		if start < 0 || start >= size || end >= size || end < start {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		chunk := f.data[start : end+1]
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("Content-Length", fmt.Sprint(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(chunk)
		return
	}

	// 不支持 Range（或没带 Range）：返回整个文件
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprint(size))
	w.WriteHeader(http.StatusOK)
	w.Write(f.data)
}

// --- 测试脚手架 ---

// newTestDownloader 构造一个指向伪造服务器的 Client + Downloader（OAuth 模式）。
func newTestDownloader(t *testing.T, srvURL string, appendToken bool) (*Client, *Downloader) {
	t.Helper()
	return newTestDownloaderUA(t, srvURL, appendToken, "pan.baidu.com")
}

// newTestDownloaderUA 允许指定下载 UA，用于测试防盗链场景。
func newTestDownloaderUA(t *testing.T, srvURL string, appendToken bool, ua string) (*Client, *Downloader) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	token := &Token{
		AccessToken:  "test-access-token",
		RefreshToken: "test-refresh-token",
		ExpiresIn:    3600,
		ExpiresAt:    time.Now().Add(time.Hour),
	}
	cred := NewOAuthCredential(nil, token, appendToken, ua, log)
	c := NewClientWithCredential(cred, openAPIProfile(), Options{
		BaseURL: srvURL,
		Retry:   retry.Default(1, time.Millisecond),
		Log:     log,
	})
	d := NewDownloader(c, DownloaderOptions{Log: log})
	return c, d
}

// newTestBDUSSDownloader 构造 BDUSS(Cookie) 模式的 Client + Downloader。
func newTestBDUSSDownloader(t *testing.T, srvURL, bduss, stoken, ua string) (*Client, *Downloader) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cred := NewBDUSSCredential(bduss, stoken, "", "", ua)
	c := NewClientWithCredential(cred, webAPIProfile(), Options{
		BaseURL: srvURL,
		Retry:   retry.Default(1, time.Millisecond),
		Log:     log,
	})
	d := NewDownloader(c, DownloaderOptions{Log: log})
	return c, d
}

func testEntry(srvURL string, size int64) FileEntry {
	return FileEntry{
		FSID:     987654321,
		Path:     "/apps/TestApp/blob.bin",
		Size:     size,
		DLink:    srvURL + "/dlink",
		Filename: "blob.bin",
	}
}

// ---------------------------------------------------------------------------
// Range 探测
// ---------------------------------------------------------------------------

func TestProbe_RangeSupported(t *testing.T) {
	fake := newFakeBaidu(64 * 1024)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, int64(len(fake.data))))

	if err := fs.Probe(context.Background()); err != nil {
		t.Fatalf("探测失败: %v", err)
	}
	if !fs.CanRandomRead() {
		t.Error("服务器返回了 206，应当判定为支持 Range")
	}
}

func TestProbe_RangeNotSupported(t *testing.T) {
	fake := newFakeBaidu(64 * 1024)
	fake.supportRange = false // 忽略 Range，直接返回 200
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, int64(len(fake.data))))

	if err := fs.Probe(context.Background()); err != nil {
		t.Fatalf("探测失败: %v", err)
	}
	if fs.CanRandomRead() {
		t.Error("服务器忽略 Range 返回 200，必须判定为不支持，否则会错传数据")
	}
}

// 探测结果必须被缓存：多次调用 CanRandomRead 不应重复发请求。
func TestProbe_ResultCached(t *testing.T) {
	fake := newFakeBaidu(8 * 1024)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, int64(len(fake.data))))

	for i := 0; i < 3; i++ {
		if err := fs.Probe(context.Background()); err != nil {
			t.Fatalf("第 %d 次探测失败: %v", i+1, err)
		}
	}
	if got := fake.requestCount(); got != 1 {
		t.Errorf("探测结果应被缓存，只发 1 次请求，实际 %d 次", got)
	}
}

// ---------------------------------------------------------------------------
// 读取正确性
// ---------------------------------------------------------------------------

func TestReadPart_ReassemblesExactBytes(t *testing.T) {
	const size = 256 * 1024
	fake := newFakeBaidu(size)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, size))

	partSize := int64(64 * 1024)
	var got []byte
	for off := int64(0); off < size; off += partSize {
		n := partSize
		if off+n > size {
			n = size - off
		}
		buf := make([]byte, n)
		if err := fs.ReadPart(context.Background(), buf, off); err != nil {
			t.Fatalf("读取 offset=%d 失败: %v", off, err)
		}
		got = append(got, buf...)
	}
	if !bytes.Equal(got, fake.data) {
		t.Fatalf("分片重组后与源数据不一致（%d vs %d 字节）", len(got), len(fake.data))
	}
}

func TestReadPart_RejectsOutOfRange(t *testing.T) {
	fake := newFakeBaidu(1024)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, 1024))

	buf := make([]byte, 100)
	err := fs.ReadPart(context.Background(), buf, 1000) // 1000+100 > 1024
	if err == nil {
		t.Fatal("越界读取应当报错")
	}
	if retry.IsRetryable(err) {
		t.Error("越界是程序逻辑问题，不该被当成可重试错误反复重试")
	}
	if fake.requestCount() != 0 {
		t.Error("越界时不应真的发出请求")
	}
}

func TestOpenStream_SequentialRead(t *testing.T) {
	const size = 128 * 1024
	fake := newFakeBaidu(size)
	fake.supportRange = false
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, size))

	rc, err := fs.OpenStream(context.Background(), 0)
	if err != nil {
		t.Fatalf("打开顺序流失败: %v", err)
	}
	defer rc.Close()

	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("读取顺序流失败: %v", err)
	}
	if !bytes.Equal(got, fake.data) {
		t.Error("顺序流内容与源数据不一致")
	}
}

// ---------------------------------------------------------------------------
// 鉴权与防盗链
// ---------------------------------------------------------------------------

// 文档要求：dlink 必须拼接 access_token，UA 必须是 pan.baidu.com。
func TestRequestCarriesTokenAndUserAgent(t *testing.T) {
	fake := newFakeBaidu(4096)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, 4096))

	buf := make([]byte, 4096)
	if err := fs.ReadPart(context.Background(), buf, 0); err != nil {
		t.Fatalf("读取失败: %v", err)
	}

	req, ok := fake.lastRequest()
	if !ok {
		t.Fatal("服务器没有收到请求")
	}
	if req.Token != "test-access-token" {
		t.Errorf("dlink 未拼接 access_token，实际 query=%q", req.Query)
	}
	if req.UA != "pan.baidu.com" {
		t.Errorf("User-Agent 必须是 pan.baidu.com，实际 %q", req.UA)
	}
}

// 关闭 appendToken 时不应拼接（用于 dlink 已自带 token 的场景）。
func TestAppendTokenDisabled(t *testing.T) {
	fake := newFakeBaidu(4096)
	fake.requireToken = false
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, false)
	fs := NewFileSource(dl, testEntry(srv.URL, 4096))

	buf := make([]byte, 4096)
	if err := fs.ReadPart(context.Background(), buf, 0); err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	req, _ := fake.lastRequest()
	if req.Token != "" {
		t.Errorf("append_token_to_dlink=false 时不应拼接 token，实际 query=%q", req.Query)
	}
}

// dlink 已自带 token 时不要重复拼接，否则会破坏签名（errno=31362）。
func TestAppendTokenNotDuplicated(t *testing.T) {
	fake := newFakeBaidu(4096)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	e := testEntry(srv.URL, 4096)
	e.DLink = srv.URL + "/dlink?sign=abc&access_token=preset-token"
	fs := NewFileSource(dl, e)

	buf := make([]byte, 4096)
	if err := fs.ReadPart(context.Background(), buf, 0); err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	req, _ := fake.lastRequest()
	if strings.Count(req.Query, "access_token=") != 1 {
		t.Errorf("access_token 被重复拼接: %q", req.Query)
	}
	if req.Token != "preset-token" {
		t.Errorf("应保留 dlink 自带的 token，实际 %q", req.Token)
	}
}

// UA 不对时百度返回 errno=31326，错误信息必须直接点出防盗链，
// 因为这几乎是最难自己排查的一类失败。
func TestAntiLeechErrorIsActionable(t *testing.T) {
	fake := newFakeBaidu(4096)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	// 故意把 UA 改成浏览器 UA（凭证持有 UA，所以在这里指定）
	_, dl := newTestDownloaderUA(t, srv.URL, true, "Mozilla/5.0 (Windows NT 10.0; Win64; x64)")
	fs := NewFileSource(dl, testEntry(srv.URL, 4096))

	err := fs.Probe(context.Background())
	if err == nil {
		t.Fatal("错误的 UA 应当导致探测失败")
	}
	msg := err.Error()
	if !strings.Contains(msg, "31326") && !strings.Contains(msg, "防盗链") {
		t.Errorf("错误信息应指明防盗链问题，实际: %s", msg)
	}
	if retry.IsRetryable(err) {
		t.Error("防盗链是配置问题，重试没有意义，应判定为不可重试")
	}
}

// ---------------------------------------------------------------------------
// JSON 错误体（HTTP 200 但内容是错误）
// ---------------------------------------------------------------------------

// 这是最阴险的一类失败：状态码 200，body 却是 JSON 错误。
// 如果不识别，就会把这段 JSON 当成文件内容写进 OSS。
func TestJSONErrorBodyNotTreatedAsFileContent(t *testing.T) {
	fake := newFakeBaidu(4096)
	fake.jsonErrorOnGet = 1 // 第一次 GET 返回 dlink 过期错误
	srv := httptest.NewServer(fake)
	defer srv.Close()

	var refreshCalls int
	c, _ := newTestDownloader(t, srv.URL, true)
	dl := NewDownloader(c, DownloaderOptions{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error) {
			refreshCalls++
			e := testEntry(srv.URL, 4096)
			e.FSID = fsid
			return &e, nil
		},
	})
	fs := NewFileSource(dl, testEntry(srv.URL, 4096))

	buf := make([]byte, 4096)
	err := fs.ReadPart(context.Background(), buf, 0)
	if err != nil {
		t.Fatalf("dlink 过期后应自动刷新并重试成功，实际报错: %v", err)
	}
	if refreshCalls == 0 {
		t.Error("遇到 errno=31360 应当触发 dlink 刷新")
	}
	// 关键断言：拿到的必须是真实文件内容，而不是那段 JSON
	if bytes.Contains(buf, []byte(`"errno"`)) {
		t.Error("JSON 错误体被当成了文件内容！这会把错误信息写进 OSS")
	}
	if !bytes.Equal(buf, fake.data) {
		t.Error("重试后拿到的内容与源数据不一致")
	}
}

// 顺序流路径也要能识别 JSON 错误体。
func TestJSONErrorBodyOnStream(t *testing.T) {
	fake := newFakeBaidu(4096)
	fake.jsonErrorOnGet = 1
	fake.supportRange = false
	srv := httptest.NewServer(fake)
	defer srv.Close()

	c, _ := newTestDownloader(t, srv.URL, true)
	dl := NewDownloader(c, DownloaderOptions{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error) {
			e := testEntry(srv.URL, 4096)
			e.FSID = fsid
			return &e, nil
		},
	})
	fs := NewFileSource(dl, testEntry(srv.URL, 4096))

	rc, err := fs.OpenStream(context.Background(), 0)
	if err != nil {
		t.Fatalf("应在刷新 dlink 后成功: %v", err)
	}
	defer rc.Close()
	got, _ := io.ReadAll(rc)
	if bytes.Contains(got, []byte(`"errno"`)) {
		t.Error("顺序流路径也把 JSON 错误体当成了文件内容")
	}
}

// ---------------------------------------------------------------------------
// 302 跳转
// ---------------------------------------------------------------------------

// 文档：dlink 可能发生 302 跳转，客户端应跟随并保留鉴权参数。
func TestFollowsRedirectPreservingToken(t *testing.T) {
	fake := newFakeBaidu(8192)
	fake.redirectFirst = true
	srv := httptest.NewServer(fake)
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, true)
	fs := NewFileSource(dl, testEntry(srv.URL, 8192))

	buf := make([]byte, 8192)
	if err := fs.ReadPart(context.Background(), buf, 0); err != nil {
		t.Fatalf("跟随 302 后读取失败: %v", err)
	}
	if !bytes.Equal(buf, fake.data) {
		t.Error("302 跳转后拿到的内容不正确")
	}

	fake.mu.Lock()
	redirected := fake.redirected
	fake.mu.Unlock()
	if !redirected {
		t.Error("测试服务器未记录到跳转")
	}

	// 跳转后的请求必须仍然带着 access_token
	fake.mu.Lock()
	var finalToken string
	for _, r := range fake.requests {
		if r.Path == "/final" {
			finalToken = r.Token
		}
	}
	fake.mu.Unlock()
	if finalToken == "" {
		t.Error("302 跳转后 access_token 丢失，会被百度拒绝")
	}
}

// ---------------------------------------------------------------------------
// 限速
// ---------------------------------------------------------------------------

func TestSpeedLimiterStillDeliversExactBytes(t *testing.T) {
	const size = 512 * 1024
	fake := newFakeBaidu(size)
	srv := httptest.NewServer(fake)
	defer srv.Close()

	c, _ := newTestDownloader(t, srv.URL, true)
	dl := NewDownloader(c, DownloaderOptions{
		SpeedLimitKB: 4096, // 4MB/s，足够快以免拖慢测试
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	fs := NewFileSource(dl, testEntry(srv.URL, size))

	rc, err := fs.OpenStream(context.Background(), 0)
	if err != nil {
		t.Fatalf("打开流失败: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if !bytes.Equal(got, fake.data) {
		t.Errorf("限速包装器破坏了数据完整性（%d vs %d 字节）", len(got), size)
	}
}

// ---------------------------------------------------------------------------
// 回归测试：错误体探测绝不能消费掉真实文件字节
// ---------------------------------------------------------------------------

// 百度并不总是返回 application/octet-stream。当 Content-Type 缺失或是
// text/* 时，"检测 JSON 错误体"的逻辑如果把 body 读走了，调用方就会
// 少读开头那一段字节 —— 而且不会报任何错，属于静默数据损坏。
//
// 这个测试锁死该行为：inspectBody 必须用 peek，不能消费。
func TestNonBinaryContentTypeDoesNotLoseBytes(t *testing.T) {
	const size = 64 * 1024
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	// 确保首字节不是 '{'，走"peek 后判定不是 JSON"的分支
	data[0] = 'X'

	for _, ct := range []string{"", "text/plain", "text/html"} {
		ct := ct
		t.Run("content-type="+orDefault(ct, "empty"), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				w.Header().Set("Content-Length", strconv.Itoa(size))
				w.WriteHeader(http.StatusOK)
				w.Write(data)
			}))
			defer srv.Close()

			c, _ := newTestDownloader(t, srv.URL, false)
			dl := NewDownloader(c, DownloaderOptions{
				Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			fs := NewFileSource(dl, testEntry(srv.URL, size))

			rc, err := fs.OpenStream(context.Background(), 0)
			if err != nil {
				t.Fatalf("打开流失败: %v", err)
			}
			defer rc.Close()

			got, err := io.ReadAll(rc)
			if err != nil {
				t.Fatalf("读取失败: %v", err)
			}
			if len(got) != size {
				t.Fatalf("丢失了字节：期望 %d，实际 %d（错误体探测把 body 读走了）",
					size, len(got))
			}
			if !bytes.Equal(got, data) {
				t.Error("内容与源数据不一致")
			}
		})
	}
}

// 转存一个真正的 JSON 文件时（内容以 '{' 开头、Content-Type 是 text/*），
// 不能被误判成错误响应。
func TestRealJSONFileNotMistakenForError(t *testing.T) {
	payload := []byte(`{"config":{"timeout":30,"retries":3,"endpoints":["a","b","c"]}}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		w.Write(payload)
	}))
	defer srv.Close()

	c, _ := newTestDownloader(t, srv.URL, false)
	dl := NewDownloader(c, DownloaderOptions{Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	fs := NewFileSource(dl, testEntry(srv.URL, int64(len(payload))))

	rc, err := fs.OpenStream(context.Background(), 0)
	if err != nil {
		t.Fatalf("正常的 JSON 文件不应被判成错误响应: %v", err)
	}
	defer rc.Close()

	got, _ := io.ReadAll(rc)
	if !bytes.Equal(got, payload) {
		t.Errorf("JSON 文件内容被破坏:\n期望 %s\n实际 %s", payload, got)
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// ---------------------------------------------------------------------------
// 回归：dlink 过期时 Probe 必须刷新重取
// ---------------------------------------------------------------------------

// 批量预取的 dlink 在长任务后半程必然过期。ReadPart/OpenStream 早已有刷新重试，
// 但 Probe 走的是另一条路径，撞到过期链接就直接判失败、连重试机会都没有。
// 实测代价：81,906 个文件的目录预取耗时 1h40m，后半程 1,566 个文件因此失败。
func TestProbe_RetriesOnExpiredDLink(t *testing.T) {
	const size = 8 * 1024
	var (
		mu        sync.Mutex
		probeHits int
		refreshes int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		probeHits++
		n := probeHits
		mu.Unlock()

		// 第一次返回 403 + error_code 31360（真实观测到的过期响应格式）
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error_code":31360,"error_msg":"expire time"}`)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", "bytes 0-1023/"+strconv.Itoa(size))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, 1024))
	}))
	defer srv.Close()

	c, _ := newTestDownloader(t, srv.URL, false)
	dl := NewDownloader(c, DownloaderOptions{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error) {
			mu.Lock()
			refreshes++
			mu.Unlock()
			e := testEntry(srv.URL, size)
			e.FSID = fsid
			return &e, nil
		},
	})
	fs := NewFileSource(dl, testEntry(srv.URL, size))

	if err := fs.Probe(context.Background()); err != nil {
		t.Fatalf("dlink 过期后应刷新重取并成功，实际失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshes == 0 {
		t.Error("过期时应触发 dlink 刷新")
	}
	if probeHits < 2 {
		t.Errorf("刷新后应重新探测，实际只探测了 %d 次", probeHits)
	}
}

// ---------------------------------------------------------------------------
// 回归：error_code 格式的 JSON 错误不能被当成文件内容
// ---------------------------------------------------------------------------

// 百度下载网关用 {"error_code":...,"error_msg":...}，而 xpan 用 {"errno":...}。
// 只认 errno 会漏掉前者 —— 后果不是报错，而是把这段 JSON 当成文件字节写进 OSS，
// 属于静默数据损坏，比直接失败危险得多。
func TestErrorCodeFormatNotTreatedAsFileContent(t *testing.T) {
	payload := `{"error_code":31360,"error_msg":"expire time","request_id":123}`

	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		status := status
		t.Run("HTTP"+strconv.Itoa(status), func(t *testing.T) {
			var refreshes int
			var mu sync.Mutex
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				refreshes++
				n := refreshes
				mu.Unlock()
				// 前两次返回错误体，之后返回真实数据
				if n <= 2 {
					// 故意不声明 Content-Type，模拟最坏情况
					w.WriteHeader(status)
					io.WriteString(w, payload)
					return
				}
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("REALFILEDATA"))
			}))
			defer srv.Close()

			c, _ := newTestDownloader(t, srv.URL, false)
			dl := NewDownloader(c, DownloaderOptions{
				Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				Refresh: func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error) {
					e := testEntry(srv.URL, 12)
					e.FSID = fsid
					return &e, nil
				},
			})
			fs := NewFileSource(dl, testEntry(srv.URL, 12))

			rc, err := fs.OpenStream(context.Background(), 0)
			if err != nil {
				t.Fatalf("应刷新后成功: %v", err)
			}
			defer rc.Close()
			got, _ := io.ReadAll(rc)
			if bytes.Contains(got, []byte("error_code")) {
				t.Errorf("JSON 错误体被当成了文件内容！实际读到: %s", got)
			}
			if string(got) != "REALFILEDATA" {
				t.Errorf("应读到真实文件内容，实际: %q", got)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 回归：request_id 含错误码子串，不得据此误判错误类型
// ---------------------------------------------------------------------------

// 真实事故：响应体为
//
//	{"error_code":31360,"error_msg":"expire time out error",
//	 "request_id":8753268313266012795}
//
// request_id 里恰好含 "31326"，旧实现用 strings.Contains 找错误码，
// 于是把「链接过期(31360，可重试)」误判成「防盗链(31326，永久失败)」，
// 文件直接丢失且不重试。必须解析 JSON 字段而非匹配子串。
func TestDLinkError_RequestIDMustNotSpoofErrorCode(t *testing.T) {
	const size = 4096
	var (
		mu        sync.Mutex
		hits      int
		refreshes int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			// request_id 故意含 31326 与 31362 两个子串
			io.WriteString(w, `{"error_code":31360,"error_msg":"expire time out error",`+
				`"request_id":8753268313266012795}`)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		w.Write(make([]byte, size))
	}))
	defer srv.Close()

	c, _ := newTestDownloader(t, srv.URL, false)
	dl := NewDownloader(c, DownloaderOptions{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error) {
			mu.Lock()
			refreshes++
			mu.Unlock()
			e := testEntry(srv.URL, size)
			e.FSID = fsid
			return &e, nil
		},
	})
	fs := NewFileSource(dl, testEntry(srv.URL, size))

	err := fs.Probe(context.Background())
	if err != nil {
		t.Fatalf("31360 过期应刷新后成功，却被判失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if refreshes == 0 {
		t.Error("应触发 dlink 刷新；若为 0 说明被 request_id 里的 31326 误判成永久错误")
	}
}

// 真正的防盗链(31326)仍须判为永久失败，不能因为上面的修复而放过。
func TestDLinkError_GenuineAntiLeechStillPermanent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"error_code":31326,"error_msg":"anti leech","request_id":123}`)
	}))
	defer srv.Close()

	_, dl := newTestDownloader(t, srv.URL, false)
	fs := NewFileSource(dl, testEntry(srv.URL, 1024))
	err := fs.Probe(context.Background())
	if err == nil {
		t.Fatal("真正的防盗链应报错")
	}
	if retry.IsRetryable(err) {
		t.Error("防盗链是配置问题，不应重试")
	}
	if !strings.Contains(err.Error(), "31326") {
		t.Errorf("错误信息应指明 31326: %v", err)
	}
}

// errno=12（批量处理部分失败）应可重试 —— 取 dlink 时偶发。
func TestAPIError_PartialFailedIsRetryable(t *testing.T) {
	e := &APIError{Errno: ErrnoPartialFailed}
	if !e.IsRetryable() {
		t.Error("errno=12 批量部分失败应可重试")
	}
}
