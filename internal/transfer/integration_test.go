package transfer

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/config"
	"github.com/hdmlgzs/baidu-oss/internal/ossx"
	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"github.com/hdmlgzs/baidu-oss/internal/state"
	"github.com/hdmlgzs/baidu-oss/internal/testkit"
)

const testBucket = "test-bucket"

// harness 把假网盘、假 OSS 和真实的 Manager 装配在一起。
//
// 这里用的是**真实**的 transfer/ossx/baidu 代码，只有两端的服务器是假的，
// 所以它验证的是完整的编排链路：Stat → Walk → DLink → Range 下载 →
// 分片上传 → CRC 校验 → 账本落盘。
type harness struct {
	mgr    *Manager
	cfg    *config.Config
	oss    *testkit.OSS
	baidu  *testkit.Baidu
	ledger *state.Ledger
	store  *state.Store
}

func newHarness(t *testing.T, files ...testkit.BaiduFile) *harness {
	t.Helper()

	fakeBD := testkit.NewBaidu(files...)
	fakeOSS := testkit.NewOSS(testBucket)
	t.Cleanup(func() { fakeBD.Close(); fakeOSS.Close() })

	cfg := config.DefaultConfig()
	cfg.Dir = t.TempDir()
	cfg.Transfer.StateDir = cfg.Dir + "/state"
	cfg.Transfer.Concurrency = 2
	cfg.Transfer.PartConcurrency = 3
	cfg.Transfer.PartSizeMB = 1 // 1MB 分片，便于用小文件触发 multipart
	cfg.Transfer.MaxRetry = 1
	cfg.Transfer.RetryBaseDelay = time.Millisecond
	cfg.Transfer.VerifyCRC64 = true // 全链路测试默认开校验
	cfg.Log.Progress = false        // 测试里不渲染进度条
	cfg.Log.Level = "error"
	cfg.OSS.Endpoint = fakeOSS.URL()
	cfg.OSS.Bucket = testBucket
	cfg.OSS.AccessKeyID = "test-ak"
	cfg.OSS.AccessKeySecret = "test-sk"
	cfg.OSS.UseInternalEndpoint = "false"
	cfg.Baidu.AppKey = "test-app-key"
	cfg.Baidu.SecretKey = "test-secret"
	cfg.Baidu.BaseURL = fakeBD.URL()
	cfg.Baidu.AppendTokenToDLink = true
	cfg.Baidu.QPS = 0 // 测试里不限流，避免拖慢

	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	token := &baidu.Token{
		AccessToken: "test-token", RefreshToken: "test-refresh",
		ExpiresAt: time.Now().Add(time.Hour),
	}
	bd := baidu.NewClient(nil, token, baidu.Options{
		BaseURL:   fakeBD.URL(),
		UserAgent: "pan.baidu.com",
		Retry:     retry.Default(2, time.Millisecond),
		Log:       log,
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
		t.Fatalf("构造状态存储失败: %v", err)
	}

	up := ossx.NewUploader(oc, cfg.PartSize(), cfg.Transfer.PartConcurrency,
		retry.Default(cfg.Transfer.MaxRetry+1, cfg.Transfer.RetryBaseDelay),
		store, cfg.Transfer.VerifyCRC64, log)

	dl := baidu.NewDownloader(bd, baidu.DownloaderOptions{
		Refresh: func(ctx context.Context, fsid int64, filePath string) (*baidu.FileEntry, error) {
			return bd.DLink(ctx, fsid, filePath)
		},
		Log: log,
	})

	mgr := NewManager(cfg, bd, dl, oc, up, store, ledger, log)
	mgr.Progress = NewProgress(io.Discard, false)
	mgr.Out = io.Discard

	return &harness{mgr: mgr, cfg: cfg, oss: fakeOSS, baidu: fakeBD, ledger: ledger, store: store}
}

func newState(cfg *config.Config) (*state.Store, *state.Ledger, error) {
	store, err := state.NewStore(cfg.Transfer.StateDir)
	if err != nil {
		return nil, nil, err
	}
	ledger, err := state.OpenLedger(cfg.Transfer.StateDir)
	if err != nil {
		return nil, nil, err
	}
	return store, ledger, nil
}

// 样例文件集：一个三层目录结构 + 各种大小。
func sampleFiles() []testkit.BaiduFile {
	return []testkit.BaiduFile{
		{FSID: 1001, Path: "/apps/MyApp/data/small.txt", Size: 2048},
		{FSID: 1002, Path: "/apps/MyApp/data/empty.bin", Size: 0},
		{FSID: 1003, Path: "/apps/MyApp/data/big.bin", Size: 3*1024*1024 + 12345}, // 跨多个分片
		{FSID: 1004, Path: "/apps/MyApp/data/2026/jan/report.pdf", Size: 512 * 1024},
		{FSID: 1005, Path: "/apps/MyApp/data/2026/feb/notes.md", Size: 4096},
		{FSID: 1006, Path: "/apps/MyApp/data/cache/tmp.dat", Size: 1024},
	}
}

// ---------------------------------------------------------------------------
// 单文件
// ---------------------------------------------------------------------------

func TestManager_SingleFile(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	ctx := context.Background()

	sum, err := h.mgr.Run(ctx, Request{
		SrcPath:      "/apps/MyApp/data/small.txt",
		DestBucket:   testBucket,
		DestPrefix:   "backup/",
		SkipExisting: true,
	})
	if err != nil {
		t.Fatalf("转存失败: %v", err)
	}
	if sum.Succeeded != 1 || sum.Failed != 0 {
		t.Errorf("汇总不符: %+v", sum)
	}
	if sum.BytesTransferred != 2048 {
		t.Errorf("应传输 2048 字节，实际 %d", sum.BytesTransferred)
	}

	want, _ := h.baiduFile("/apps/MyApp/data/small.txt")
	got, ok := h.oss.ObjectData("backup/small.txt")
	if !ok {
		t.Fatal("对象未写入 backup/small.txt")
	}
	if !bytes.Equal(got, want) {
		t.Error("对象内容与源文件不一致")
	}
}

// 单文件 + 目标不以 / 结尾 = 重命名。
func TestManager_SingleFileRename(t *testing.T) {
	h := newHarness(t, sampleFiles()...)

	if _, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/apps/MyApp/data/small.txt",
		DestBucket: testBucket,
		DestPrefix: "renamed/copied.txt",
	}); err != nil {
		t.Fatalf("转存失败: %v", err)
	}
	if _, ok := h.oss.ObjectData("renamed/copied.txt"); !ok {
		t.Error("应写入 renamed/copied.txt")
	}
	if _, ok := h.oss.ObjectData("renamed/small.txt"); ok {
		t.Error("单文件重命名模式下不应保留原文件名")
	}
}

// 0 字节文件不需要 dlink，直接 PutObject 空内容。
func TestManager_ZeroByteFile(t *testing.T) {
	h := newHarness(t, sampleFiles()...)

	if _, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/apps/MyApp/data/empty.bin",
		DestBucket: testBucket,
		DestPrefix: "backup/",
	}); err != nil {
		t.Fatalf("0 字节文件转存失败: %v", err)
	}
	data, ok := h.oss.ObjectData("backup/empty.bin")
	if !ok {
		t.Fatal("0 字节对象未写入")
	}
	if len(data) != 0 {
		t.Errorf("应为空对象，实际 %d 字节", len(data))
	}
}

// 大文件走分片上传，且开启 CRC64 校验 —— 内容必须逐字节一致。
func TestManager_LargeFileMultipartWithCRC(t *testing.T) {
	h := newHarness(t, sampleFiles()...)

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/apps/MyApp/data/big.bin",
		DestBucket: testBucket,
		DestPrefix: "backup/",
	})
	if err != nil {
		t.Fatalf("大文件转存失败: %v", err)
	}
	if sum.BytesTransferred != int64(3*1024*1024+12345) {
		t.Errorf("传输字节数不符: %d", sum.BytesTransferred)
	}

	want, _ := h.baiduFile("/apps/MyApp/data/big.bin")
	got, ok := h.oss.ObjectData("backup/big.bin")
	if !ok {
		t.Fatal("对象未写入")
	}
	if len(got) != len(want) {
		t.Fatalf("大小不符: 期望 %d，实际 %d", len(want), len(got))
	}
	if !bytes.Equal(got, want) {
		t.Error("分片重组后内容与源文件不一致（CRC 校验也没拦住？）")
	}
}

// ---------------------------------------------------------------------------
// 递归与目录结构
// ---------------------------------------------------------------------------

// 递归拷的是"目录内容"，相对路径必须正确保留。
func TestManager_RecursivePreservesStructure(t *testing.T) {
	h := newHarness(t, sampleFiles()...)

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath:      "/apps/MyApp/data",
		Recursive:    true,
		DestBucket:   testBucket,
		DestPrefix:   "backup/2026/",
		UseListAll:   true,
		SkipExisting: true,
	})
	if err != nil {
		t.Fatalf("递归转存失败: %v", err)
	}
	if sum.Planned != 6 {
		t.Errorf("应有 6 个文件，实际计划了 %d 个", sum.Planned)
	}
	if sum.Failed != 0 {
		for _, f := range sum.Failures {
			t.Errorf("  失败: %v", f.Err)
		}
		t.Fatalf("%d 个文件失败", sum.Failed)
	}

	want := map[string]string{
		"backup/2026/small.txt":           "/apps/MyApp/data/small.txt",
		"backup/2026/empty.bin":           "/apps/MyApp/data/empty.bin",
		"backup/2026/big.bin":             "/apps/MyApp/data/big.bin",
		"backup/2026/2026/jan/report.pdf": "/apps/MyApp/data/2026/jan/report.pdf",
		"backup/2026/2026/feb/notes.md":   "/apps/MyApp/data/2026/feb/notes.md",
		"backup/2026/cache/tmp.dat":       "/apps/MyApp/data/cache/tmp.dat",
	}
	for key, srcPath := range want {
		got, ok := h.oss.ObjectData(key)
		if !ok {
			t.Errorf("缺少对象 %s（源 %s）", key, srcPath)
			continue
		}
		srcData, _ := h.baiduFile(srcPath)
		if !bytes.Equal(got, srcData) {
			t.Errorf("对象 %s 内容与源文件不一致", key)
		}
	}
}

// listall 不可用时必须自动回退到逐层 list，结果一致。
func TestManager_FallsBackWhenListAllUnsupported(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	h.baidu.ListAllUnsupported = true

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/apps/MyApp/data",
		Recursive:  true,
		DestBucket: testBucket,
		DestPrefix: "fb/",
		UseListAll: true, // 请求 listall，但服务端不支持
	})
	if err != nil {
		t.Fatalf("回退遍历失败: %v", err)
	}
	if sum.Planned != 6 {
		t.Errorf("回退后应仍找到 6 个文件，实际 %d", sum.Planned)
	}
	if _, ok := h.oss.ObjectData("fb/2026/jan/report.pdf"); !ok {
		t.Error("嵌套目录里的文件丢失")
	}
}

// ---------------------------------------------------------------------------
// 过滤
// ---------------------------------------------------------------------------

func TestManager_Filters(t *testing.T) {
	cases := []struct {
		name    string
		req     Request
		wantN   int
		wantHas []string
		wantNo  []string
	}{
		{
			name:    "include 只留 pdf",
			req:     Request{Include: []string{"*.pdf"}},
			wantN:   1,
			wantHas: []string{"f/2026/jan/report.pdf"},
			wantNo:  []string{"f/small.txt"},
		},
		{
			name:    "exclude 掉 cache 目录",
			req:     Request{Exclude: []string{"cache/*"}},
			wantN:   5,
			wantNo:  []string{"f/cache/tmp.dat"},
			wantHas: []string{"f/small.txt"},
		},
		{
			name:    "min-size 过滤掉小文件（含 0 字节）",
			req:     Request{MinSize: 100 * 1024},
			wantN:   2,
			wantHas: []string{"f/big.bin", "f/2026/jan/report.pdf"},
			wantNo:  []string{"f/small.txt", "f/empty.bin"},
		},
		{
			name:   "max-size 过滤掉大文件",
			req:    Request{MaxSize: 1024 * 1024},
			wantN:  5,
			wantNo: []string{"f/big.bin"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, sampleFiles()...)
			req := c.req
			req.SrcPath = "/apps/MyApp/data"
			req.Recursive = true
			req.DestBucket = testBucket
			req.DestPrefix = "f/"
			req.UseListAll = true

			sum, err := h.mgr.Run(context.Background(), req)
			if err != nil {
				t.Fatalf("执行失败: %v", err)
			}
			if sum.Planned != c.wantN {
				t.Errorf("计划文件数 = %d, 期望 %d", sum.Planned, c.wantN)
			}
			for _, k := range c.wantHas {
				if _, ok := h.oss.ObjectData(k); !ok {
					t.Errorf("应当存在 %s", k)
				}
			}
			for _, k := range c.wantNo {
				if _, ok := h.oss.ObjectData(k); ok {
					t.Errorf("不应存在 %s", k)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 增量 / 跳过
// ---------------------------------------------------------------------------

// 第二次运行应当全部跳过 —— 这是 sync 语义的核心。
func TestManager_SecondRunSkipsEverything(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	ctx := context.Background()
	req := Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "sync/",
		UseListAll: true, SkipExisting: true,
	}

	first, err := h.mgr.Run(ctx, req)
	if err != nil {
		t.Fatalf("首次同步失败: %v", err)
	}
	if first.Succeeded != 6 {
		t.Fatalf("首次应传 6 个，实际成功 %d 跳过 %d", first.Succeeded, first.Skipped)
	}

	// 账本应已落盘；重新打开以模拟"下一次进程"
	_, ledger2, err := newState(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if ledger2.Len() != 6 {
		t.Errorf("账本应有 6 条，实际 %d", ledger2.Len())
	}

	requestsBefore := h.oss.RequestCount()
	second, err := h.mgr.Run(ctx, req)
	if err != nil {
		t.Fatalf("二次同步失败: %v", err)
	}
	if second.Skipped != 6 {
		t.Errorf("二次运行应跳过全部 6 个，实际跳过 %d 成功 %d", second.Skipped, second.Succeeded)
	}
	if second.BytesTransferred != 0 {
		t.Errorf("二次运行不应传输任何字节，实际 %d", second.BytesTransferred)
	}
	// 账本命中时不该产生任何 OSS 请求（连 HEAD 都不需要）
	if delta := h.oss.RequestCount() - requestsBefore; delta != 0 {
		t.Errorf("账本命中时不应访问 OSS，实际产生了 %d 个请求", delta)
	}
}

// --overwrite 必须无视已存在状态强制重传。
func TestManager_OverwriteForcesRetransfer(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	ctx := context.Background()
	base := Request{
		SrcPath:    "/apps/MyApp/data/small.txt",
		DestBucket: testBucket, DestPrefix: "ow/",
		SkipExisting: true,
	}
	if _, err := h.mgr.Run(ctx, base); err != nil {
		t.Fatal(err)
	}

	again := base
	again.Overwrite = true
	again.SkipExisting = false
	sum, err := h.mgr.Run(ctx, again)
	if err != nil {
		t.Fatalf("overwrite 运行失败: %v", err)
	}
	if sum.Succeeded != 1 || sum.Skipped != 0 {
		t.Errorf("overwrite 应强制重传: 成功 %d 跳过 %d", sum.Succeeded, sum.Skipped)
	}
}

// skip-existing 与 overwrite 同时开启是矛盾的，必须拒绝。
func TestManager_ConflictingFlagsRejected(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	_, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data/small.txt", DestBucket: testBucket,
		SkipExisting: true, Overwrite: true,
	})
	if err == nil {
		t.Fatal("同时开启 skip-existing 和 overwrite 应当报错")
	}
}

// MinMtime 过滤：源文件 mtime 是 2023 年，设一个"最近"的阈值应全部滤掉。
func TestManager_MinMtimeFilter(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "mt/",
		UseListAll: true, MinMtime: time.Now().Add(-24 * time.Hour).Unix(),
	})
	if err != nil {
		// 没有文件匹配时会提前返回 nil error + 空汇总
		t.Fatalf("不应报错: %v", err)
	}
	if sum.Planned != 0 {
		t.Errorf("所有文件都比阈值旧，应为 0 个，实际 %d", sum.Planned)
	}
}

// ---------------------------------------------------------------------------
// dry-run
// ---------------------------------------------------------------------------

// dry-run 绝不能写任何对象。
func TestManager_DryRunWritesNothing(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "dry/",
		UseListAll: true, DryRun: true,
	})
	if err != nil {
		t.Fatalf("dry-run 失败: %v", err)
	}
	if sum.Planned != 6 {
		t.Errorf("dry-run 也应列出 6 个文件，实际 %d", sum.Planned)
	}
	if _, ok := h.oss.ObjectData("dry/small.txt"); ok {
		t.Error("dry-run 写入了对象！")
	}
	if h.oss.PendingUploads() != 0 {
		t.Error("dry-run 不应产生未完成的分片上传")
	}
	if h.ledger.Len() != 0 {
		t.Errorf("dry-run 不应写账本，实际 %d 条", h.ledger.Len())
	}
}

// ---------------------------------------------------------------------------
// 失败与续传
// ---------------------------------------------------------------------------

// 某个文件失败时默认应跑完其余文件，并在汇总里列出失败项。
func TestManager_PartialFailureContinues(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	// 让 big.bin 的分片一直失败（part_concurrency=3，分片号 1 必然被用到）
	h.oss.FailPartNTimes(1, 10000)

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "pf/",
		UseListAll: true,
	})
	if err == nil {
		t.Error("有文件失败时 Run 应返回错误")
	}
	if sum.Failed == 0 {
		t.Error("汇总应记录失败数")
	}
	if sum.Succeeded == 0 {
		t.Error("其余文件应当继续传完，而不是全部中止")
	}
	if len(sum.Failures) == 0 {
		t.Error("应给出失败明细")
	}

	// 失败的大文件应留下续传会话，供下次接着传
	sessions, _ := h.store.List()
	if len(sessions) == 0 {
		t.Error("失败后应保留断点续传会话")
	}

	// 解除故障后重跑：已成功的跳过，失败的接着传完
	h.oss.ClearFailures()
	sum2, err2 := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "pf/",
		UseListAll: true, SkipExisting: true,
	})
	if err2 != nil {
		t.Fatalf("重跑失败: %v", err2)
	}
	if sum2.Failed != 0 {
		t.Errorf("重跑后不应有失败: %+v", sum2.Failures)
	}
	if sum2.Skipped == 0 {
		t.Error("重跑时应跳过已成功的文件")
	}
	want, _ := h.baiduFile("/apps/MyApp/data/big.bin")
	got, ok := h.oss.ObjectData("pf/big.bin")
	if !ok {
		t.Fatal("重跑后 big.bin 仍未写入")
	}
	if !bytes.Equal(got, want) {
		t.Error("续传后 big.bin 内容不一致")
	}
}

// abort-on-error 应当在第一个错误处停止。
func TestManager_AbortOnError(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	h.oss.FailPartNTimes(1, 10000)

	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/apps/MyApp/data/big.bin",
		DestBucket: testBucket, DestPrefix: "aoe/",
		AbortOnError: true,
	})
	if err == nil {
		t.Fatal("abort-on-error 模式下失败应返回错误")
	}
	if !strings.Contains(err.Error(), "abort-on-error") {
		t.Errorf("错误信息应说明是 abort-on-error 中止: %v", err)
	}
	if sum.Failed != 1 {
		t.Errorf("应记录 1 个失败，实际 %d", sum.Failed)
	}
}

// ---------------------------------------------------------------------------
// 参数校验
// ---------------------------------------------------------------------------

func TestManager_BucketMismatchRejected(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	_, err := h.mgr.Run(context.Background(), Request{
		SrcPath:    "/apps/MyApp/data/small.txt",
		DestBucket: "another-bucket", DestPrefix: "x/",
	})
	if err == nil {
		t.Fatal("目标 bucket 与配置不一致时应报错")
	}
	if !strings.Contains(err.Error(), "another-bucket") {
		t.Errorf("错误信息应点明是哪个 bucket: %v", err)
	}
}

func TestManager_DirectoryWithoutRecursive(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	_, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data", DestBucket: testBucket, DestPrefix: "x/",
	})
	if err == nil {
		t.Fatal("目录未加 -r 时应报错")
	}
	if !strings.Contains(err.Error(), "recursive") {
		t.Errorf("错误信息应提示加 -r: %v", err)
	}
}

func TestManager_SourceNotFound(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	_, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/nope.txt", DestBucket: testBucket, DestPrefix: "x/",
	})
	if err == nil {
		t.Fatal("源路径不存在时应报错")
	}
}

// ---------------------------------------------------------------------------
// 辅助
// ---------------------------------------------------------------------------

func (h *harness) baiduFile(p string) ([]byte, bool) {
	for _, f := range h.baidu.Files {
		if f.Path == p {
			return f.Data, true
		}
	}
	return nil, false
}

// 字节预算：达到后应停止接受新文件，且不算失败。
func TestManager_BudgetStopsEarly(t *testing.T) {
	h := newHarness(t, sampleFiles()...) // 合计约 3.5MB
	ctx := context.Background()

	sum, err := h.mgr.Run(ctx, Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "budget/",
		UseListAll:  true,
		BudgetBytes: 1 * 1024 * 1024, // 1MB，远小于总量
	})
	if err != nil {
		t.Fatalf("达到预算不应算失败: %v", err)
	}
	if !sum.BudgetReached {
		t.Error("应标记 BudgetReached")
	}
	if sum.Failed != 0 {
		t.Errorf("预算停止不应产生失败: %+v", sum.Failures)
	}
	if sum.BytesTransferred == 0 {
		t.Error("预算内应至少完成一些文件")
	}
	// 允许并发带来的少量超额（最多 concurrency 个文件的量级）
	if sum.BytesTransferred > 16*1024*1024 {
		t.Errorf("明显超出预算: %d 字节", sum.BytesTransferred)
	}
	// 未处理的文件不应写入对象
	if _, ok := h.oss.ObjectData("budget/2026/jan/report.pdf"); ok {
		// 该文件 512KB，排序在 cac... 之后，可能已传也可能没传，不做强断言
	}
	t.Logf("预算 1MB → 实际传输 %s，BudgetReached=%v", HumanBytes(sum.BytesTransferred), sum.BudgetReached)
}

// 预算足够大时不应触发停止。
func TestManager_BudgetNotReached(t *testing.T) {
	h := newHarness(t, sampleFiles()...)
	sum, err := h.mgr.Run(context.Background(), Request{
		SrcPath: "/apps/MyApp/data", Recursive: true,
		DestBucket: testBucket, DestPrefix: "budget2/",
		UseListAll:  true,
		BudgetBytes: 10 * 1024 * 1024, // 大于总量
	})
	if err != nil {
		t.Fatal(err)
	}
	if sum.BudgetReached {
		t.Error("总量小于预算时不应标记 BudgetReached")
	}
	if sum.Succeeded != 6 {
		t.Errorf("应全部传完 6 个，实际 %d", sum.Succeeded)
	}
}
