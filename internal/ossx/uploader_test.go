package ossx

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"github.com/hdmlgzs/baidu-oss/internal/state"
	"github.com/hdmlgzs/baidu-oss/internal/testkit"
)

// memSource 是一个内存版 PartSource，用于在没有真实网盘的情况下
// 完整测试上传器的分片、并发、续传与校验逻辑。
type memSource struct {
	data     []byte
	canRange bool
	// failReads 记录某个 offset 还需要失败几次，用于测试读失败重试。
	failReads map[int64]int
}

func newMemSource(size int, canRange bool) *memSource {
	data := make([]byte, size)
	// 用随机内容，避免"全 0 数据碰巧也能通过校验"这类假阳性
	if _, err := rand.Read(data); err != nil {
		panic(err)
	}
	return &memSource{data: data, canRange: canRange, failReads: map[int64]int{}}
}

func (m *memSource) CanRandomRead() bool { return m.canRange }

func (m *memSource) ReadPart(ctx context.Context, buf []byte, offset int64) error {
	if n := m.failReads[offset]; n > 0 {
		m.failReads[offset] = n - 1
		return retry.Transient(io.ErrUnexpectedEOF, "故障注入")
	}
	if offset < 0 || offset+int64(len(buf)) > int64(len(m.data)) {
		return io.ErrUnexpectedEOF
	}
	copy(buf, m.data[offset:offset+int64(len(buf))])
	return nil
}

func (m *memSource) OpenStream(ctx context.Context, offset int64) (io.ReadCloser, error) {
	if offset < 0 || offset > int64(len(m.data)) {
		return nil, io.EOF
	}
	return io.NopCloser(bytes.NewReader(m.data[offset:])), nil
}

// --- 测试脚手架 ---

func newTestUploader(t *testing.T, fake *testkit.OSS, partSize int64, concurrency int,
	rc retry.Config, verifyCRC bool) (*Uploader, *state.Store) {
	t.Helper()

	oc, err := NewWithOptions(ClientParams{
		Endpoint:    fake.URL(),
		Bucket:      fake.Bucket,
		AccessKeyID: "test-ak", AccessKeySecret: "test-sk",
		PathStyle: true,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("构造 OSS 客户端失败: %v", err)
	}

	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("构造状态存储失败: %v", err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	up := NewUploader(oc, partSize, concurrency, rc, store, verifyCRC, log)
	return up, store
}

func noRetry() retry.Config { return retry.Default(1, time.Millisecond) }

const testPartSize = 100 * 1024 // = MinPartSize

// ---------------------------------------------------------------------------
// PlanParts
// ---------------------------------------------------------------------------

func TestPlanParts_Basic(t *testing.T) {
	specs, eff := PlanParts(250*1024, 100*1024)
	if eff != 100*1024 {
		t.Fatalf("分片大小被意外调整: %d", eff)
	}
	if len(specs) != 3 {
		t.Fatalf("期望 3 片，实际 %d", len(specs))
	}
	want := []PartSpec{
		{Number: 1, Offset: 0, Size: 100 * 1024},
		{Number: 2, Offset: 100 * 1024, Size: 100 * 1024},
		{Number: 3, Offset: 200 * 1024, Size: 50 * 1024},
	}
	for i, w := range want {
		if specs[i] != w {
			t.Errorf("第 %d 片不符: 期望 %+v，实际 %+v", i+1, w, specs[i])
		}
	}
}

func TestPlanParts_ExactMultiple(t *testing.T) {
	specs, _ := PlanParts(300*1024, 100*1024)
	if len(specs) != 3 {
		t.Fatalf("整除时不应产生多余的空分片，实际 %d 片", len(specs))
	}
	if specs[2].Size != 100*1024 {
		t.Errorf("最后一片大小错误: %d", specs[2].Size)
	}
}

// 超过 10000 片时必须自动放大分片 —— 否则 OSS 会直接拒绝 Complete。
func TestPlanParts_ExceedsMaxPartsAutoEnlarge(t *testing.T) {
	// 需要 20000 片 @200KB，超过 10000 上限，必须自动放大分片
	total := int64(MaxParts*2) * 200 * 1024
	specs, eff := PlanParts(total, 200*1024)

	if len(specs) > MaxParts {
		t.Fatalf("片数 %d 超过上限 %d", len(specs), MaxParts)
	}
	if eff <= 200*1024 {
		t.Fatalf("分片未被放大: %d", eff)
	}
	// 覆盖完整性：所有分片加起来必须正好等于文件大小
	var sum int64
	for _, s := range specs {
		sum += s.Size
	}
	if sum != total {
		t.Fatalf("分片总大小 %d != 文件大小 %d", sum, total)
	}
	// 分片号必须从 1 连续递增
	for i, s := range specs {
		if s.Number != i+1 {
			t.Fatalf("分片号不连续: 位置 %d 的编号是 %d", i, s.Number)
		}
	}
}

func TestPlanParts_ZeroAndNegative(t *testing.T) {
	if specs, _ := PlanParts(0, 100*1024); len(specs) != 0 {
		t.Errorf("0 字节不应产生分片，实际 %d", len(specs))
	}
	if specs, _ := PlanParts(-1, 100*1024); len(specs) != 0 {
		t.Errorf("负数不应产生分片，实际 %d", len(specs))
	}
}

// 分片大小低于 OSS 下限时应被抬到 MinPartSize。
func TestPlanParts_MinPartSizeFloor(t *testing.T) {
	specs, eff := PlanParts(1024, 10)
	if eff < MinPartSize {
		t.Fatalf("分片大小 %d 低于 OSS 下限 %d", eff, MinPartSize)
	}
	if len(specs) != 1 {
		t.Fatalf("期望 1 片，实际 %d", len(specs))
	}
	if specs[0].Size != 1024 {
		t.Errorf("分片大小应为文件全长 1024，实际 %d", specs[0].Size)
	}
}

// ---------------------------------------------------------------------------
// 端到端上传（对着内存版 OSS）
// ---------------------------------------------------------------------------

func TestUpload_ZeroByteFile(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()
	up, _ := newTestUploader(t, fake, testPartSize, 2, noRetry(), true)

	src := &memSource{data: nil, canRange: true, failReads: map[int64]int{}}
	res, err := up.Upload(context.Background(), Params{
		ObjectKey: "empty.txt", Size: 0, Source: src,
	})
	if err != nil {
		t.Fatalf("0 字节文件上传失败: %v", err)
	}
	if res.Method != "put" {
		t.Errorf("0 字节文件应走 PutObject，实际 %s", res.Method)
	}
	data, ok := fake.ObjectData("empty.txt")
	if !ok {
		t.Fatal("对象未写入")
	}
	if len(data) != 0 {
		t.Errorf("对象应为空，实际 %d 字节", len(data))
	}
}

func TestUpload_SmallFileDirectPut(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()
	up, _ := newTestUploader(t, fake, testPartSize, 2, noRetry(), true)

	src := newMemSource(50*1024, true) // 小于分片大小
	res, err := up.Upload(context.Background(), Params{
		ObjectKey: "small.bin", Size: int64(len(src.data)), Source: src,
	})
	if err != nil {
		t.Fatalf("小文件上传失败: %v", err)
	}
	if res.Method != "put" {
		t.Errorf("小于分片的文件应走 PutObject，实际 %s", res.Method)
	}
	data, _ := fake.ObjectData("small.bin")
	if !bytes.Equal(data, src.data) {
		t.Error("小文件内容不一致")
	}
}

// 核心用例：支持 Range 时并发分片上传，结果必须与源数据逐字节一致。
func TestUpload_MultipartParallel(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()
	up, _ := newTestUploader(t, fake, testPartSize, 4, noRetry(), true)

	src := newMemSource(1024*1024, true) // 1MB → 约 11 片
	res, err := up.Upload(context.Background(), Params{
		ObjectKey:   "big.bin",
		Size:        int64(len(src.data)),
		Fingerprint: "fp-1",
		Source:      src,
	})
	if err != nil {
		t.Fatalf("分片上传失败: %v", err)
	}
	if res.Method != "multipart" {
		t.Errorf("应走 multipart，实际 %s", res.Method)
	}
	if res.Parts < 2 {
		t.Errorf("应产生多个分片，实际 %d", res.Parts)
	}

	data, ok := fake.ObjectData("big.bin")
	if !ok {
		t.Fatal("对象未写入")
	}
	if !bytes.Equal(data, src.data) {
		t.Errorf("内容不一致: 期望 %d 字节，实际 %d 字节", len(src.data), len(data))
	}
	if res.CRC64 == 0 {
		t.Error("校验模式下应返回非零 CRC64")
	}
}

// 数据源不支持 Range 时必须自动降级为顺序流式，结果同样正确。
func TestUpload_MultipartSequential(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()
	up, _ := newTestUploader(t, fake, testPartSize, 4, noRetry(), true)

	src := newMemSource(700*1024, false) // 不支持 Range
	res, err := up.Upload(context.Background(), Params{
		ObjectKey: "seq.bin", Size: int64(len(src.data)), Source: src,
	})
	if err != nil {
		t.Fatalf("顺序上传失败: %v", err)
	}
	if res.Method != "multipart" {
		t.Errorf("应走 multipart，实际 %s", res.Method)
	}
	data, _ := fake.ObjectData("seq.bin")
	if !bytes.Equal(data, src.data) {
		t.Error("顺序模式内容不一致")
	}
}

// 断点续传：某分片持续失败 → 任务失败但保留进度；
// 故障解除后重跑 → 只补传缺失的分片，已完成的不重复上传。
func TestUpload_ResumeOnlyMissingParts(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()

	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oc, err := NewWithOptions(ClientParams{
		Endpoint: fake.URL(), Bucket: fake.Bucket,
		AccessKeyID: "ak", AccessKeySecret: "sk",
		PathStyle: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	src := newMemSource(500*1024, true)
	params := Params{
		ObjectKey: "resume.bin", Size: int64(len(src.data)),
		Fingerprint: "fp-resume", Source: src,
	}

	// 第一次：让 3 号分片一直失败（不重试），任务应当报错但留下会话
	fake.FailPartNTimes(3, 99)
	up1 := NewUploader(oc, testPartSize, 3, noRetry(), store, false, log)
	if _, err := up1.Upload(context.Background(), params); err == nil {
		t.Fatal("3 号分片持续失败时上传不应成功")
	}

	sess, err := store.Load("resume.bin")
	if err != nil {
		t.Fatal(err)
	}
	if sess == nil {
		t.Fatal("失败后应保留续传会话，实际没有")
	}
	if sess.HasPart(3) {
		t.Error("3 号分片失败了，不应出现在会话里")
	}
	if len(sess.Parts) == 0 {
		t.Error("其它分片应该已经记录在会话里")
	}
	doneFirst := len(sess.Parts)
	if fake.PendingUploads() != 1 {
		t.Errorf("OSS 侧应保留 1 个未完成的分片上传，实际 %d", fake.PendingUploads())
	}

	// 第二次：故障解除，关键是**不能重传已完成的分片**
	fake.ClearFailures()
	before := map[int]int{}
	for i := 1; i <= 10; i++ {
		before[i] = fake.PartUploadCount(i)
	}

	up2 := NewUploader(oc, testPartSize, 3, retry.Default(3, time.Millisecond), store, false, log)
	res, err := up2.Upload(context.Background(), params)
	if err != nil {
		t.Fatalf("续传失败: %v", err)
	}

	data, _ := fake.ObjectData("resume.bin")
	if !bytes.Equal(data, src.data) {
		t.Fatal("续传后内容不一致")
	}
	if res.Resumed != doneFirst {
		t.Errorf("应报告续传命中 %d 片，实际 %d", doneFirst, res.Resumed)
	}

	// 已完成的分片不应被再次上传
	for partNum, prev := range before {
		now := fake.PartUploadCount(partNum)
		if prev > 0 && now != prev {
			t.Errorf("分片 #%d 已完成却被重传（%d → %d 次）", partNum, prev, now)
		}
	}
	// 失败的那个分片应当被补上
	if fake.PartUploadCount(3) == 0 {
		t.Error("3 号分片未被补传")
	}
	// 成功后会话与 OSS 侧碎片都应清理
	if s, _ := store.Load("resume.bin"); s != nil {
		t.Error("上传成功后应删除本地续传会话")
	}
	if fake.PendingUploads() != 0 {
		t.Errorf("上传成功后 OSS 侧不应留下未完成分片，实际 %d", fake.PendingUploads())
	}
}

// 源文件指纹变化时，旧会话必须作废，不能拿旧分片拼新文件。
func TestUpload_FingerprintChangeInvalidatesSession(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()

	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oc, err := NewWithOptions(ClientParams{
		Endpoint: fake.URL(), Bucket: fake.Bucket,
		AccessKeyID: "ak", AccessKeySecret: "sk",
		PathStyle: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 人为塞一个"陈旧会话"：分片大小与本次不一致
	stale := &state.UploadSession{
		ObjectKey: "changed.bin", Bucket: fake.Bucket, UploadID: "stale-upload",
		TotalSize: 500 * 1024, PartSize: 50 * 1024, Fingerprint: "old-fp",
		Parts: []state.PartRecord{{Number: 1, ETag: `"x"`, Size: 50 * 1024}},
	}
	if err := store.Save(stale); err != nil {
		t.Fatal(err)
	}

	src := newMemSource(500*1024, true)
	up := NewUploader(oc, testPartSize, 2, noRetry(), store, false, log)
	res, err := up.Upload(context.Background(), Params{
		ObjectKey: "changed.bin", Size: int64(len(src.data)),
		Fingerprint: "new-fp", Source: src,
	})
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	if res.Resumed != 0 {
		t.Errorf("会话不匹配时不应复用任何分片，实际复用了 %d 片", res.Resumed)
	}
	data, _ := fake.ObjectData("changed.bin")
	if !bytes.Equal(data, src.data) {
		t.Error("内容不一致")
	}
}

// CRC64 校验必须能发现数据损坏 —— 这是"传输完整性可验证"的最后一道防线。
func TestUpload_CRCVerificationDetectsCorruption(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()
	up, _ := newTestUploader(t, fake, testPartSize, 2, noRetry(), true)

	fake.CorruptCRC(true) // HEAD 返回错误的 CRC

	src := newMemSource(300*1024, true)
	_, err := up.Upload(context.Background(), Params{
		ObjectKey: "corrupt.bin", Size: int64(len(src.data)), Source: src,
	})
	if err == nil {
		t.Fatal("开启 CRC 校验且服务端 CRC 不一致时，上传应当失败")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("CRC64")) {
		t.Errorf("错误信息应指明是 CRC64 校验失败，实际: %v", err)
	}
}

// 上传中途 context 取消应当立即返回，且不把对象写成功。
func TestUpload_ContextCancel(t *testing.T) {
	fake := testkit.NewOSS("test-bucket")
	defer fake.Close()
	up, store := newTestUploader(t, fake, testPartSize, 1, retry.Default(3, time.Millisecond), false)

	ctx, cancel := context.WithCancel(context.Background())
	src := &cancelSource{memSource: newMemSource(500*1024, true), cancel: cancel}

	_, err := up.Upload(ctx, Params{ObjectKey: "cancel.bin", Size: 500 * 1024, Source: src})
	if err == nil {
		t.Fatal("取消后上传不应成功")
	}
	if _, ok := fake.ObjectData("cancel.bin"); ok {
		t.Error("取消后不应产生完整对象")
	}
	// 会话应保留，便于后续续传
	if s, _ := store.Load("cancel.bin"); s == nil {
		t.Log("提示：取消时会话未保留（若分片尚未完成属正常）")
	}
}

// cancelSource 在第一次读取后就取消 context。
type cancelSource struct {
	*memSource
	cancel   context.CancelFunc
	canceled bool
}

func (c *cancelSource) ReadPart(ctx context.Context, buf []byte, offset int64) error {
	if !c.canceled {
		c.canceled = true
		c.cancel()
		return retry.Transient(io.ErrUnexpectedEOF, "模拟中断")
	}
	return c.memSource.ReadPart(ctx, buf, offset)
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
