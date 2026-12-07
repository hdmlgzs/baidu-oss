package transfer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/config"
	"github.com/hdmlgzs/baidu-oss/internal/ossx"
	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"github.com/hdmlgzs/baidu-oss/internal/testkit"
)

// bdussHarness 用 BDUSS(Cookie) 模式装配完整链路：
// 假网页版网盘 → 真实 transfer/ossx/baidu 代码 → 假 OSS。
type bdussHarness struct {
	mgr   *Manager
	cfg   *config.Config
	oss   *testkit.OSS
	baidu *testkit.Baidu
}

func newBDUSSHarness(t *testing.T, files ...testkit.BaiduFile) *bdussHarness {
	t.Helper()

	fakeBD := testkit.NewBaidu(files...)
	fakeBD.WebAPI = true // 切到网页版 /api 方言 + Cookie 鉴权
	fakeOSS := testkit.NewOSS(testBucket)
	t.Cleanup(func() { fakeBD.Close(); fakeOSS.Close() })

	cfg := config.DefaultConfig()
	cfg.Dir = t.TempDir()
	cfg.Transfer.StateDir = cfg.Dir + "/state"
	cfg.Baidu.Mode = config.ModeBDUSS
	// applyDefaults 是 config 包的私有方法，这里显式设置模式相关默认值
	cfg.Baidu.UserAgent = baidu.DefaultBDUSSUserAgent
	cfg.Baidu.AppendTokenToDLink = false // Cookie 模式不需要拼 access_token
	cfg.Transfer.Concurrency = 2
	cfg.Transfer.PartConcurrency = 2
	cfg.Transfer.PartSizeMB = 1
	cfg.Transfer.MaxRetry = 1
	cfg.Transfer.RetryBaseDelay = time.Millisecond
	cfg.Transfer.VerifyCRC64 = true
	cfg.Log.Progress = false
	cfg.Log.Level = "error"
	cfg.OSS.Endpoint = fakeOSS.URL()
	cfg.OSS.Bucket = testBucket
	cfg.OSS.AccessKeyID = "test-ak"
	cfg.OSS.AccessKeySecret = "test-sk"
	cfg.OSS.UseInternalEndpoint = "false"
	cfg.Baidu.BaseURL = fakeBD.URL()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	cred := baidu.NewBDUSSCredential("TEST-BDUSS-VALUE", "TEST-STOKEN", "", "", "")
	bd := baidu.NewClientWithCredential(cred, baidu.WebAPIProfile(), baidu.Options{
		BaseURL: fakeBD.URL(),
		Retry:   retry.Default(2, time.Millisecond),
		Log:     log,
	})

	oc, err := ossx.NewWithOptions(ossx.ClientParams{
		Endpoint: fakeOSS.URL(), Bucket: testBucket,
		AccessKeyID: "test-ak", AccessKeySecret: "test-sk",
		PathStyle: true, Log: log,
	})
	if err != nil {
		t.Fatalf("构造 OSS 客户端失败: %v", err)
	}

	store, ledger, err := newState(cfg)
	if err != nil {
		t.Fatal(err)
	}

	up := ossx.NewUploader(oc, cfg.PartSize(), cfg.Transfer.PartConcurrency,
		retry.Default(cfg.Transfer.MaxRetry+1, cfg.Transfer.RetryBaseDelay),
		store, cfg.Transfer.VerifyCRC64, log)
	dl := baidu.NewDownloader(bd, baidu.DownloaderOptions{
		Log: log,
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*baidu.FileEntry, error) {
			return bd.DLink(ctx, fsid, filePath)
		},
	})

	mgr := NewManager(cfg, bd, dl, oc, up, store, ledger, log)
	mgr.Progress = NewProgress(io.Discard, false)
	mgr.Out = io.Discard

	return &bdussHarness{mgr: mgr, cfg: cfg, oss: fakeOSS, baidu: fakeBD}
}

func (h *bdussHarness) baiduFile(p string) ([]byte, bool) {
	for _, f := range h.baidu.Files {
		if f.Path == p {
			return f.Data, true
		}
	}
	return nil, false
}

// BDUSS 模式的完整链路：网页版 list(BFS) → filemetas(target) → Cookie 下载 → 分片上传。
func TestBDUSS_EndToEnd(t *testing.T) {
	files := []testkit.BaiduFile{
		{FSID: 2001, Path: "/我的资源/small.txt", Size: 4096},
		{FSID: 2002, Path: "/我的资源/2026/big.bin", Size: 2*1024*1024 + 777},
	}
	h := newBDUSSHarness(t, files...)

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/我的资源",
		Recursive:  true,
		DestBucket: testBucket,
		DestPrefix: "bd/",
		// 网页版没有 listall，即使请求了也应自动走 BFS
		UseListAll:   true,
		SkipExisting: true,
	})
	if err != nil {
		t.Fatalf("BDUSS 模式转存失败: %v", err)
	}
	if sum.Planned != 2 {
		t.Errorf("应发现 2 个文件，实际 %d", sum.Planned)
	}
	if sum.Failed != 0 {
		for _, f := range sum.Failures {
			t.Errorf("  失败: %s: %v", f.SrcPath, f.Err)
		}
		t.Fatalf("%d 个文件失败", sum.Failed)
	}

	for _, f := range files {
		rel := strings.TrimPrefix(f.Path, "/我的资源/")
		key := "bd/" + rel
		want, _ := h.baiduFile(f.Path)
		got, ok := h.oss.ObjectData(key)
		if !ok {
			t.Errorf("缺少对象 %s", key)
			continue
		}
		if !bytes.Equal(got, want) {
			t.Errorf("对象 %s 内容不一致（%d vs %d 字节）", key, len(got), len(want))
		}
	}

	// 网页版没有递归接口，绝不能去请求 listall
	if h.baidu.HasRequestTo("listall") {
		t.Error("网页版方言没有 listall 接口，不应发出该请求")
	}
	// 必须走 /api/list 与 /api/filemetas
	if !h.baidu.HasRequestTo("/api/list") {
		t.Error("应通过 /api/list 列目录")
	}
	if !h.baidu.HasRequestTo("/api/filemetas") {
		t.Error("应通过 /api/filemetas 取 dlink")
	}
}

// Cookie 模式的鉴权方式与 OAuth 完全不同，必须逐项验证，
// 否则请求会全部被百度拒掉（errno=-6）。
func TestBDUSS_RequestCarriesCookieNotToken(t *testing.T) {
	h := newBDUSSHarness(t, testkit.BaiduFile{
		FSID: 3001, Path: "/d/f.bin", Size: 2048,
	})

	if _, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/d/f.bin", DestBucket: testBucket, DestPrefix: "c/",
	}); err != nil {
		t.Fatalf("转存失败: %v", err)
	}

	cookie := h.baidu.LastCookie()
	if !strings.Contains(cookie, "BDUSS=TEST-BDUSS-VALUE") {
		t.Errorf("下载请求未携带 BDUSS Cookie，实际: %q", cookie)
	}
	if !strings.Contains(cookie, "STOKEN=TEST-STOKEN") {
		t.Errorf("下载请求未携带 STOKEN，实际: %q", cookie)
	}
	// 网页版通道用客户端 UA；pan.baidu.com 在这个通道上会命中防盗链
	ua := h.baidu.LastUserAgent()
	if ua != baidu.DefaultBDUSSUserAgent {
		t.Errorf("下载 UA 应为 %q，实际 %q", baidu.DefaultBDUSSUserAgent, ua)
	}
	if ua == "pan.baidu.com" {
		t.Error("Cookie 模式误用了 OAuth 模式的 UA，会被防盗链拦截")
	}
}

// BDUSS 模式不受 /apps/<应用名>/ 限制 —— 这正是选它的主要理由，
// 用中文路径 + 任意目录来验证。
func TestBDUSS_ArbitraryPathsAllowed(t *testing.T) {
	h := newBDUSSHarness(t, testkit.BaiduFile{
		FSID: 4001, Path: "/我的文档/工作/2026年报表.xlsx", Size: 1024,
	})

	if _, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/我的文档/工作/2026年报表.xlsx",
		DestBucket: testBucket,
		DestPrefix: "报表/",
	}); err != nil {
		t.Fatalf("访问 /apps 之外的路径失败: %v", err)
	}
	if _, ok := h.oss.ObjectData("报表/2026年报表.xlsx"); !ok {
		t.Error("对象未写入")
	}
}

// Cookie 失效时必须给出明确的、可操作的错误，而不是笼统的网络错误。
func TestBDUSS_InvalidCookieGivesActionableError(t *testing.T) {
	fakeBD := testkit.NewBaidu(testkit.BaiduFile{FSID: 5001, Path: "/a.txt", Size: 10})
	fakeBD.WebAPI = true
	fakeOSS := testkit.NewOSS(testBucket)
	defer fakeBD.Close()
	defer fakeOSS.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// 空的 BDUSS → 客户端应在发请求前就拦下来
	cred := baidu.NewBDUSSCredential("", "", "", "", "")
	bd := baidu.NewClientWithCredential(cred, baidu.WebAPIProfile(), baidu.Options{
		BaseURL: fakeBD.URL(), Retry: retry.Default(1, time.Millisecond), Log: log,
	})

	_, err := bd.Stat(context.Background(), "/a.txt")
	if err == nil {
		t.Fatal("空 BDUSS 应当报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "BDUSS") {
		t.Errorf("错误应明确指出是 BDUSS 问题: %v", msg)
	}
	if retry.IsRetryable(err) {
		t.Error("凭证缺失重试没有意义，应判定为不可重试")
	}
}

// 单文件（非递归）在 BDUSS 模式下同样要能跑通。
func TestBDUSS_SingleFile(t *testing.T) {
	h := newBDUSSHarness(t, testkit.BaiduFile{
		FSID: 6001, Path: "/only.txt", Size: 8192,
	})
	if _, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/only.txt", DestBucket: testBucket, DestPrefix: "s/",
	}); err != nil {
		t.Fatalf("单文件转存失败: %v", err)
	}
	want, _ := h.baiduFile("/only.txt")
	got, ok := h.oss.ObjectData("s/only.txt")
	if !ok {
		t.Fatal("对象未写入")
	}
	if !bytes.Equal(got, want) {
		t.Error("内容不一致")
	}
}

// 账号信息接口在 BDUSS 模式下走的是网页版端点，应能取到会员类型。
func TestBDUSS_AccountInfo(t *testing.T) {
	fakeBD := testkit.NewBaidu()
	fakeBD.WebAPI = true
	fakeBD.VipType = 2 // 模拟 SVIP 账号
	defer fakeBD.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cred := baidu.NewBDUSSCredential("BD", "ST", "", "", "")
	bd := baidu.NewClientWithCredential(cred, baidu.WebAPIProfile(), baidu.Options{
		BaseURL: fakeBD.URL(), Retry: retry.Default(2, time.Millisecond), Log: log,
	})

	acct, err := bd.Account(context.Background())
	if err != nil {
		t.Fatalf("获取账号信息失败: %v", err)
	}
	if acct.Mode != baidu.ModeBDUSS {
		t.Errorf("Mode = %q", acct.Mode)
	}
	if acct.Name == "" {
		t.Error("应取到用户名")
	}
	// 假服务器返回 svip active
	if !acct.IsSVIP() {
		t.Errorf("应识别为 SVIP，实际 type=%d desc=%q", acct.VipType, acct.VipDesc)
	}

	q, err := bd.Quota(context.Background())
	if err != nil {
		t.Fatalf("获取容量失败: %v", err)
	}
	if q.Total <= 0 {
		t.Errorf("容量解析错误: %+v", q)
	}
}

// 回归测试：网页版 API 在高页码时会重复返回同一页。
// 原实现只看"本页是否满 1000 条"就继续翻，会无限循环把命令挂死
// （实测在某个目录上翻到 page=628、62.8 万条仍未结束）。
func TestBDUSS_RepeatedPageDoesNotHang(t *testing.T) {
	// 必须是"满页"场景才会触发这个 bug：客户端只在每页恰好 1000 条时
	// 才继续翻页。所以要造 2500 个文件 —— 第 1 页 1000 条、第 2 页 1000 条，
	// 第 3 页服务端重复返回第 2 页，此时必须靠内容去重识别并终止。
	const total = 2500
	var files []testkit.BaiduFile
	for i := 0; i < total; i++ {
		files = append(files, testkit.BaiduFile{
			FSID: int64(9000 + i),
			Path: fmt.Sprintf("/big/%04d.txt", i),
			Size: 16,
		})
	}
	fakeBD := testkit.NewBaidu(files...)
	fakeBD.WebAPI = true
	// 页码超过 2 之后永远返回第 2 页（模拟真实网页版 API 的行为）
	fakeBD.RepeatLastPage = 2
	defer fakeBD.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cred := baidu.NewBDUSSCredential("BD", "ST", "", "", "")
	bd := baidu.NewClientWithCredential(cred, baidu.WebAPIProfile(), baidu.Options{
		BaseURL: fakeBD.URL(), Retry: retry.Default(1, time.Millisecond), Log: log,
	})

	done := make(chan struct{})
	var entries []baidu.FileEntry
	var err error
	go func() {
		defer close(done)
		entries, err = bd.ListDir(context.Background(), "/big", baidu.OrderName, false)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ListDir 在服务端重复返回同一页时死循环了（这正是要修的 bug）")
	}

	if err != nil {
		t.Fatalf("不应报错: %v", err)
	}
	// 去重后不应有重复条目
	seen := map[int64]bool{}
	for _, e := range entries {
		if seen[e.FSID] {
			t.Errorf("出现重复条目 fs_id=%d", e.FSID)
		}
		seen[e.FSID] = true
	}
	// 恰好两页满页 = 2000 条，第 3 页全重复应被识别并终止
	if len(entries) != 2000 {
		t.Errorf("应恰好收集前两页 2000 条（重复页被识别），实际 %d 条", len(entries))
	}
	t.Logf("正确终止：收集 %d 条，未死循环", len(entries))
}

// 批量预取 dlink 必须真的生效 —— 这是小文件密集型批次的关键优化。
// 逐个取 dlink 在 7 万文件的批次上要 6 小时以上，批量后只需几分钟。
func TestBDUSS_BatchPrefetchReducesAPICalls(t *testing.T) {
	const n = 150 // 应只需 2 次 filemetas 调用（每批 100）
	var files []testkit.BaiduFile
	for i := 0; i < n; i++ {
		files = append(files, testkit.BaiduFile{
			FSID: int64(7000 + i),
			Path: fmt.Sprintf("/pf/%03d.txt", i),
			Size: 1024,
		})
	}
	h := newBDUSSHarness(t, files...)

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/pf", Recursive: true,
		DestBucket: testBucket, DestPrefix: "pf/",
		UseListAll: true,
	})
	if err != nil {
		t.Fatalf("转存失败: %v", err)
	}
	if sum.Succeeded != n {
		t.Fatalf("应传 %d 个，实际 %d", n, sum.Succeeded)
	}

	calls := h.baidu.CountRequestsTo("/api/filemetas")
	// 预取 2 次 + 若有个别回退最多几次；总之必须远小于文件数
	if calls >= n {
		t.Errorf("filemetas 调用 %d 次，未生效批量预取（应远小于 %d 个文件）", calls, n)
	}
	if calls > 10 {
		t.Errorf("filemetas 调用次数偏多: %d 次", calls)
	}
	t.Logf("%d 个文件仅用 %d 次 filemetas 调用", n, calls)
}

// 回归：网页版接口用 target=[路径...] 定位文件，路径一长 URL 就会超限，
// 百度返回 errno=414。原实现按固定 100 条分批，121 个长中文路径的批次
// 直接整批失败（prefetched=0），还白等了 99 秒。
// 修法是按**编码后的 URL 长度**动态分批。
func TestBDUSS_LongPathsDoNotOverflowURL(t *testing.T) {
	// 构造超长中文路径：单个路径编码后就有几百字节
	const n = 60
	longSeg := strings.Repeat("城市设计国际竞赛投标方案", 3)
	var files []testkit.BaiduFile
	for i := 0; i < n; i++ {
		files = append(files, testkit.BaiduFile{
			FSID: int64(8000 + i),
			Path: fmt.Sprintf("/长路径/%02d-%s-%d.pdf", i, longSeg, i),
			Size: 512,
		})
	}
	h := newBDUSSHarness(t, files...)
	// 模拟真实限制：target 解码后超过 2000 字节就 414
	h.baidu.MaxTargetLen = 2000

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/长路径", Recursive: true,
		DestBucket: testBucket, DestPrefix: "long/",
		UseListAll: true,
	})
	if err != nil {
		t.Fatalf("转存失败: %v", err)
	}
	if sum.Succeeded != n {
		t.Fatalf("应传 %d 个，实际成功 %d 失败 %d", n, sum.Succeeded, sum.Failed)
	}
	// 分批后每次请求都不应超限（否则假服务器会返 414 导致失败）
	t.Logf("%d 个超长路径文件全部传完，分批未超 URL 限制", n)
}

// 回归：目录条目超过 1000 个时必须靠 start 偏移翻页拿全。
//
// 背景：早期实现给网页版用了 page 页码，而服务端**完全忽略 page**，
// page=1/2/3 都返回同一批前 1000 条。结果任何超过 1000 个文件的目录
// 都被静默截断，只传了前 1000 个，后面的全部丢失且无报错。
func TestBDUSS_LargeDirectoryPaginatesFully(t *testing.T) {
	const total = 2500
	var files []testkit.BaiduFile
	for i := 0; i < total; i++ {
		files = append(files, testkit.BaiduFile{
			FSID: int64(60000 + i),
			Path: fmt.Sprintf("/many/%05d.jpg", i),
			Size: 32,
		})
	}
	fakeBD := testkit.NewBaidu(files...)
	fakeBD.WebAPI = true
	defer fakeBD.Close()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cred := baidu.NewBDUSSCredential("BD", "ST", "", "", "")
	c := baidu.NewClientWithCredential(cred, baidu.WebAPIProfile(), baidu.Options{
		BaseURL: fakeBD.URL(), Retry: retry.Default(1, time.Millisecond), Log: log,
	})

	entries, err := c.ListDir(context.Background(), "/many", baidu.OrderName, false)
	if err != nil {
		t.Fatalf("列举失败: %v", err)
	}
	if len(entries) != total {
		t.Errorf("应列举全部 %d 个条目，实际 %d 个（说明分页被截断）", total, len(entries))
	}
	// 去重校验
	seen := map[int64]bool{}
	for _, e := range entries {
		if seen[e.FSID] {
			t.Errorf("重复条目 fs_id=%d", e.FSID)
		}
		seen[e.FSID] = true
	}
}

// 重跑已完成的目录时，不应再为必然被跳过的文件预取 dlink。
//
// 原实现先对全部文件预取、之后才逐个判断跳过。于是重跑一个早已传完的
// 81,906 文件目录，会白白预取 1h40m。预过滤把这部分开销降到接近零。
func TestBDUSS_RerunSkipsPrefetchForCompleted(t *testing.T) {
	const n = 150
	var files []testkit.BaiduFile
	for i := 0; i < n; i++ {
		files = append(files, testkit.BaiduFile{
			FSID: int64(50000 + i),
			Path: fmt.Sprintf("/rerun/%03d.txt", i),
			Size: 64,
		})
	}
	h := newBDUSSHarness(t, files...)
	req := Request{
		SrcPath: "/rerun", Recursive: true,
		DestBucket: testBucket, DestPrefix: "rr/",
		UseListAll: true, SkipExisting: true,
	}

	// 首轮：全部传输
	first, err := h.mgr.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("首轮失败: %v", err)
	}
	if first.Succeeded != n {
		t.Fatalf("首轮应传 %d 个，实际 %d", n, first.Succeeded)
	}
	callsAfterFirst := h.baidu.CountRequestsMatching("/api/filemetas", "dlink=1")

	// 次轮：账本已全，应完全跳过预取
	second, err := h.mgr.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("次轮失败: %v", err)
	}
	if second.Skipped != n {
		t.Errorf("次轮应跳过全部 %d 个，实际跳过 %d", n, second.Skipped)
	}
	if second.Planned != n {
		t.Errorf("Planned 应保留过滤前的总数 %d，实际 %d", n, second.Planned)
	}
	if second.BytesTransferred != 0 {
		t.Errorf("次轮不应传输任何字节，实际 %d", second.BytesTransferred)
	}

	delta := h.baidu.CountRequestsMatching("/api/filemetas", "dlink=1") - callsAfterFirst
	if delta != 0 {
		t.Errorf("已完成的文件不该再取 dlink，次轮却发了 %d 次预取请求", delta)
	}
}
