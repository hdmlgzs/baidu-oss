package ossx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash"
	"hash/crc64"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"github.com/hdmlgzs/baidu-oss/internal/state"
	"golang.org/x/sync/errgroup"
)

// OSS 分片上传的硬性约束。
const (
	// MaxParts 单个分片上传最多 10000 片。
	MaxParts = 10000
	// MinPartSize 除最后一片外，每片至少 100KB。
	MinPartSize = 100 * 1024
	// MaxPartSize 单片最大 5GB。
	MaxPartSize = 5 * 1024 * 1024 * 1024
)

// PartSource 抽象"能按需提供文件字节"的数据源。
//
// 把数据源抽象成接口有两个好处：
//  1. 上传器不需要知道字节来自百度网盘还是本地文件；
//  2. 单元测试可以用内存假数据源，完整覆盖分片/续传/CRC 逻辑，
//     不需要真实凭证。
type PartSource interface {
	// CanRandomRead 报告是否支持 Range 随机读。
	// 支持时可并发抓取多个分片；不支持时只能顺序流式。
	CanRandomRead() bool
	// ReadPart 把 [offset, offset+len(buf)) 完整读入 buf。
	// 实现方必须保证读满 len(buf) 字节，否则返回错误。
	ReadPart(ctx context.Context, buf []byte, offset int64) error
	// OpenStream 打开从 offset 开始的顺序字节流，调用方负责 Close。
	OpenStream(ctx context.Context, offset int64) (io.ReadCloser, error)
}

// PartSpec 是一个分片的位置描述。
type PartSpec struct {
	Number int
	Offset int64
	Size   int64
}

// PlanParts 规划分片，并在文件过大时自动放大分片以满足 10000 片上限。
// 返回分片列表与实际生效的分片大小。
func PlanParts(total, partSize int64) ([]PartSpec, int64) {
	if total <= 0 {
		return nil, partSize
	}
	if partSize < MinPartSize {
		partSize = MinPartSize
	}
	if partSize > MaxPartSize {
		partSize = MaxPartSize
	}

	// 片数超限则放大分片，并向上取整到 1MB 边界，避免产生大量碎片请求。
	if (total+partSize-1)/partSize > MaxParts {
		needed := (total + MaxParts - 1) / MaxParts
		const mb = 1024 * 1024
		needed = ((needed + mb - 1) / mb) * mb
		if needed > partSize {
			partSize = needed
		}
	}

	n := int((total + partSize - 1) / partSize)
	specs := make([]PartSpec, 0, n)
	for i := 0; i < n; i++ {
		off := int64(i) * partSize
		sz := partSize
		if off+sz > total {
			sz = total - off
		}
		if sz <= 0 {
			break
		}
		specs = append(specs, PartSpec{Number: i + 1, Offset: off, Size: sz})
	}
	return specs, partSize
}

// Params 描述一次上传任务。
type Params struct {
	ObjectKey string
	Size      int64
	// Fingerprint 标识数据源版本，变化时废弃续传会话。
	Fingerprint string
	Source      PartSource
	Meta        ObjectMeta
	// OnProgress 在每完成一片（或直接 Put 完成）时回调累计字节数。
	OnProgress func(doneBytes, totalBytes int64)
}

// Result 是上传结果。
type Result struct {
	Key     string
	Size    int64
	ETag    string
	CRC64   uint64
	Parts   int
	Method  string // "put" | "multipart"
	Resumed int    // 续传命中的已完成分片数
	Elapsed time.Duration
	// Uploaded 是本次实际传输的字节数（续传时小于 Size）。
	Uploaded int64
}

// Uploader 把 PartSource 的数据流式上传为 OSS 对象。
type Uploader struct {
	client      *Client
	partSize    int64
	concurrency int
	retryCfg    retry.Config
	store       *state.Store
	verifyCRC   bool
	log         *slog.Logger

	crcTable *crc64.Table
}

// NewUploader 构造上传器。
func NewUploader(client *Client, partSize int64, concurrency int, rc retry.Config,
	store *state.Store, verifyCRC bool, log *slog.Logger) *Uploader {
	if concurrency < 1 {
		concurrency = 1
	}
	if partSize < MinPartSize {
		partSize = MinPartSize
	}
	return &Uploader{
		client:      client,
		partSize:    partSize,
		concurrency: concurrency,
		retryCfg:    rc,
		store:       store,
		verifyCRC:   verifyCRC,
		log:         log,
		crcTable:    crc64.MakeTable(crc64.ECMA),
	}
}

// Upload 是入口：小文件直接 PutObject，大文件走分片上传（支持断点续传）。
func (u *Uploader) Upload(ctx context.Context, p Params) (*Result, error) {
	if p.ObjectKey == "" {
		return nil, errors.New("ossx: object key 不能为空")
	}
	if p.Source == nil && p.Size > 0 {
		return nil, errors.New("ossx: 未提供数据源")
	}
	start := time.Now()

	// 小文件不值得走"init + upload + complete"三次请求。
	if p.Size <= u.partSize {
		res, err := u.putDirect(ctx, p)
		if err != nil {
			return nil, err
		}
		res.Elapsed = time.Since(start)
		return res, nil
	}
	res, err := u.uploadMultipart(ctx, p)
	if err != nil {
		return nil, err
	}
	res.Elapsed = time.Since(start)
	return res, nil
}

// crcReader 在读取时顺带计算 CRC64。
type crcReader struct {
	r io.Reader
	h hash.Hash64
	n int64
}

func (c *crcReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.h.Write(p[:n])
		c.n += int64(n)
	}
	return n, err
}

// putDirect 用单次 PutObject 上传（含 0 字节文件）。
func (u *Uploader) putDirect(ctx context.Context, p Params) (*Result, error) {
	opts := p.Meta.Options()
	if p.Size >= 0 {
		opts = append(opts, oss.ContentLength(p.Size))
	}

	var (
		resultCRC uint64
		etag      string
		sent      int64
	)

	what := fmt.Sprintf("PutObject %s", p.ObjectKey)
	err := retry.Do(ctx, u.retryCfg, u.log, what, func(attempt int) error {
		var body io.Reader
		if p.Size == 0 {
			body = bytes.NewReader(nil)
		} else {
			rc, err := p.Source.OpenStream(ctx, 0)
			if err != nil {
				return err
			}
			// PutObject 内部会读完 body；用 defer 兜底关闭。
			defer rc.Close()
			h := crc64.New(u.crcTable)
			cr := &crcReader{r: rc, h: h}
			body = cr
			defer func() {
				resultCRC = h.Sum64()
				sent = cr.n
			}()
		}

		if err := u.client.Bucket.PutObject(p.ObjectKey, body, opts...); err != nil {
			return ClassifyOSSError(err)
		}
		if p.OnProgress != nil {
			p.OnProgress(p.Size, p.Size)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// PutObject 不直接返回 ETag，校验模式下补一次 HEAD。
	if u.verifyCRC && p.Size > 0 {
		info, herr := u.client.Head(ctx, p.ObjectKey)
		if herr == nil && info != nil {
			etag = info.ETag
			if info.CRC64 != "" {
				if want := strconv.FormatUint(resultCRC, 10); info.CRC64 != want {
					return nil, fmt.Errorf("ossx: CRC64 校验失败 %s: 本地=%s OSS=%s",
						p.ObjectKey, want, info.CRC64)
				}
			}
		}
	}

	return &Result{
		Key:      p.ObjectKey,
		Size:     p.Size,
		ETag:     etag,
		CRC64:    resultCRC,
		Parts:    1,
		Method:   "put",
		Uploaded: sent,
	}, nil
}

// uploadMultipart 走分片上传，支持并发与断点续传。
func (u *Uploader) uploadMultipart(ctx context.Context, p Params) (*Result, error) {
	specs, effPart := PlanParts(p.Size, u.partSize)
	if len(specs) == 0 {
		return nil, fmt.Errorf("ossx: 无法为 %d 字节规划分片", p.Size)
	}
	if effPart != u.partSize {
		u.log.Warn("文件过大，已自动放大分片以满足 OSS 10000 片上限",
			"key", p.ObjectKey, "size", p.Size,
			"part_size", formatBytes(effPart), "parts", len(specs))
	}

	imur, sess, resumed, err := u.beginSession(ctx, p, specs, effPart)
	if err != nil {
		return nil, err
	}
	if resumed > 0 {
		u.log.Info("检测到断点，续传中",
			"key", p.ObjectKey, "upload_id", sess.UploadID,
			"done_parts", resumed, "total_parts", len(specs),
			"done_bytes", formatBytes(sess.BytesUploaded()))
		if p.OnProgress != nil {
			p.OnProgress(sess.BytesUploaded(), p.Size)
		}
	}

	var uploaded int64
	if p.Source.CanRandomRead() {
		uploaded, err = u.runParallel(ctx, p, imur, sess, specs)
	} else {
		u.log.Info("数据源不支持 Range 随机读，降级为顺序流式上传", "key", p.ObjectKey)
		uploaded, err = u.runSequential(ctx, p, imur, sess, specs)
	}
	if err != nil {
		// 保留会话文件，下次可续传；不要 Abort，否则前功尽弃。
		return nil, err
	}

	res, err := u.complete(ctx, p, imur, sess, specs, resumed)
	if err != nil {
		return nil, err
	}
	res.Uploaded = uploaded
	return res, nil
}

// beginSession 恢复既有会话或新建一个，并与 OSS 侧对账。
func (u *Uploader) beginSession(ctx context.Context, p Params, specs []PartSpec, effPart int64) (
	oss.InitiateMultipartUploadResult, *state.UploadSession, int, error) {

	zero := oss.InitiateMultipartUploadResult{}

	sess, err := u.store.Load(p.ObjectKey)
	if err != nil {
		return zero, nil, 0, err
	}

	if sess != nil && !u.sessionUsable(sess, p, effPart) {
		u.log.Info("已有续传会话与当前任务不匹配（源文件已变化或分片大小不同），重新开始",
			"key", p.ObjectKey, "old_upload_id", sess.UploadID)
		_ = u.client.Abort(ctx, sess.ObjectKey, sess.UploadID)
		_ = u.store.Delete(p.ObjectKey)
		sess = nil
	}

	if sess != nil {
		// 会话存在，但 uploadID 可能已被 OSS 回收（默认 7 天）或人工清理。
		// 用 ListUploadedParts 验证并与远端对账。
		imur := oss.InitiateMultipartUploadResult{
			Bucket: u.client.BucketName, Key: p.ObjectKey, UploadID: sess.UploadID,
		}
		remote, lerr := u.client.Bucket.ListUploadedParts(imur)
		if lerr != nil {
			if isNoSuchUpload(lerr) {
				u.log.Warn("续传会话在 OSS 侧已不存在，重新开始", "upload_id", sess.UploadID)
				_ = u.store.Delete(p.ObjectKey)
				sess = nil
			} else {
				return zero, nil, 0, ClassifyOSSError(lerr)
			}
		} else {
			resumed := reconcile(sess, remote)
			return imur, sess, resumed, nil
		}
	}

	// 新建
	var imur oss.InitiateMultipartUploadResult
	err = retry.Do(ctx, u.retryCfg, u.log, "InitiateMultipartUpload "+p.ObjectKey,
		func(attempt int) error {
			r, e := u.client.Bucket.InitiateMultipartUpload(p.ObjectKey, p.Meta.Options()...)
			if e != nil {
				return ClassifyOSSError(e)
			}
			imur = r
			return nil
		})
	if err != nil {
		return zero, nil, 0, err
	}

	sess = &state.UploadSession{
		ObjectKey:   p.ObjectKey,
		Bucket:      u.client.BucketName,
		UploadID:    imur.UploadID,
		TotalSize:   p.Size,
		PartSize:    effPart,
		Fingerprint: p.Fingerprint,
		CreatedAt:   time.Now(),
	}
	if err := u.store.Save(sess); err != nil {
		// 状态写不进去就放弃这次上传，避免产生无人认领的 OSS 碎片。
		_ = u.client.Abort(ctx, p.ObjectKey, imur.UploadID)
		return zero, nil, 0, err
	}
	return imur, sess, 0, nil
}

// sessionUsable 判断既有会话能否用于当前任务。
func (u *Uploader) sessionUsable(sess *state.UploadSession, p Params, effPart int64) bool {
	if sess.Bucket != u.client.BucketName {
		return false
	}
	if sess.TotalSize != p.Size {
		return false
	}
	if sess.PartSize != effPart {
		return false
	}
	if p.Fingerprint != "" && sess.Fingerprint != "" && sess.Fingerprint != p.Fingerprint {
		return false
	}
	return sess.UploadID != ""
}

// reconcile 用 OSS 的分片清单校正本地会话，返回可信的已完成分片数。
//
// 只有"本地有记录 且 OSS 也确认存在 且 大小一致"的分片才算完成 —— 这样
// 我们才拿得到该分片的 CRC64 用于整体校验。OSS 侧多出来的分片（本地记录
// 丢失）会被重新上传覆盖，同 partNumber 重传是 OSS 允许的。
func reconcile(sess *state.UploadSession, remote oss.ListUploadedPartsResult) int {
	remoteByNum := make(map[int]int, len(remote.UploadedParts))
	for _, rp := range remote.UploadedParts {
		remoteByNum[rp.PartNumber] = rp.Size
	}

	kept := make([]state.PartRecord, 0, len(sess.Parts))
	for _, lp := range sess.Parts {
		if sz, ok := remoteByNum[lp.Number]; ok && int64(sz) == lp.Size {
			kept = append(kept, lp)
		}
	}
	sess.Parts = kept
	return len(kept)
}

// recordPart 线程安全地记录一个已完成分片并落盘。
func (u *Uploader) recordPart(sess *state.UploadSession, mu *sync.Mutex, rec state.PartRecord) error {
	mu.Lock()
	sess.AddPart(rec)
	// 拷贝一份再落盘，避免写文件期间被其它 goroutine 修改。
	snapshot := *sess
	snapshot.Parts = make([]state.PartRecord, len(sess.Parts))
	copy(snapshot.Parts, sess.Parts)
	mu.Unlock()
	return u.store.Save(&snapshot)
}

// runParallel 并发上传缺失分片（要求数据源支持 Range）。
func (u *Uploader) runParallel(ctx context.Context, p Params,
	imur oss.InitiateMultipartUploadResult, sess *state.UploadSession, specs []PartSpec) (int64, error) {

	mu := &sync.Mutex{}
	done := make(map[int]bool, len(sess.Parts))
	for _, r := range sess.Parts {
		done[r.Number] = true
	}

	var todo []PartSpec
	for _, sp := range specs {
		if !done[sp.Number] {
			todo = append(todo, sp)
		}
	}
	if len(todo) == 0 {
		return 0, nil
	}

	var uploaded atomic.Int64

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(u.concurrency)

	for _, sp := range todo {
		sp := sp
		g.Go(func() error {
			buf := make([]byte, sp.Size)
			var crcVal uint64

			what := fmt.Sprintf("part#%d %s", sp.Number, p.ObjectKey)
			err := retry.Do(gctx, u.retryCfg, u.log, what, func(attempt int) error {
				// 每次尝试都重新拉取，避免上次失败的半个缓冲区污染数据。
				if err := p.Source.ReadPart(gctx, buf, sp.Offset); err != nil {
					return err
				}
				h := crc64.New(u.crcTable)
				h.Write(buf)
				crcVal = h.Sum64()

				up, uerr := u.client.Bucket.UploadPart(imur, bytes.NewReader(buf),
					sp.Size, sp.Number)
				if uerr != nil {
					return ClassifyOSSError(uerr)
				}
				if rerr := u.recordPart(sess, mu, state.PartRecord{
					Number: sp.Number,
					ETag:   up.ETag,
					Size:   sp.Size,
					CRC64:  strconv.FormatUint(crcVal, 10),
				}); rerr != nil {
					// 状态落盘失败不致命：本次进程内仍然记得，只是崩溃后无法续传。
					u.log.Warn("写入续传状态失败", "key", p.ObjectKey, "err", rerr)
				}
				return nil
			})
			if err != nil {
				return err
			}
			done := uploaded.Add(sp.Size)
			if p.OnProgress != nil {
				p.OnProgress(done, p.Size)
			}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return uploaded.Load(), err
	}
	return uploaded.Load(), nil
}

// runSequential 顺序上传（数据源不支持 Range 时的降级路径）。
//
// 从第一个缺失分片的偏移处打开流，之后严格按序读取并上传。
// 该路径下"中间缺失、后面已完成"的情况无法跳过，只能重新上传后续分片 ——
// 同 partNumber 覆盖是 OSS 允许的，结果依然正确。
func (u *Uploader) runSequential(ctx context.Context, p Params,
	imur oss.InitiateMultipartUploadResult, sess *state.UploadSession, specs []PartSpec) (int64, error) {

	mu := &sync.Mutex{}
	first := -1
	for i, sp := range specs {
		if !sess.HasPart(sp.Number) {
			first = i
			break
		}
	}
	if first < 0 {
		return 0, nil
	}

	var (
		stream   io.ReadCloser
		offset   = specs[first].Offset
		uploaded int64
	)

	openStream := func(off int64) error {
		if stream != nil {
			stream.Close()
			stream = nil
		}
		rc, err := p.Source.OpenStream(ctx, off)
		if err != nil {
			return err
		}
		stream = rc
		return nil
	}
	defer func() {
		if stream != nil {
			stream.Close()
		}
	}()

	for i := first; i < len(specs); i++ {
		sp := specs[i]
		buf := make([]byte, sp.Size)
		var crcVal uint64

		what := fmt.Sprintf("part#%d(seq) %s", sp.Number, p.ObjectKey)
		err := retry.Do(ctx, u.retryCfg, u.log, what, func(attempt int) error {
			// 重试时必须重开流到正确位置：上次可能已经读走了一部分。
			if stream == nil || attempt > 1 {
				if err := openStream(offset); err != nil {
					return err
				}
			}
			n, rerr := io.ReadFull(stream, buf)
			if rerr != nil {
				if errors.Is(rerr, io.ErrUnexpectedEOF) || errors.Is(rerr, io.EOF) {
					return retry.Transient(rerr,
						"数据源提前结束（读到 %d/%d 字节），可能是下载被中断", n, sp.Size)
				}
				return rerr
			}
			h := crc64.New(u.crcTable)
			h.Write(buf)
			crcVal = h.Sum64()

			up, uerr := u.client.Bucket.UploadPart(imur, bytes.NewReader(buf), sp.Size, sp.Number)
			if uerr != nil {
				return ClassifyOSSError(uerr)
			}
			if rerr := u.recordPart(sess, mu, state.PartRecord{
				Number: sp.Number, ETag: up.ETag, Size: sp.Size,
				CRC64: strconv.FormatUint(crcVal, 10),
			}); rerr != nil {
				u.log.Warn("写入续传状态失败", "key", p.ObjectKey, "err", rerr)
			}
			return nil
		})
		if err != nil {
			return uploaded, err
		}

		offset += sp.Size
		uploaded += sp.Size
		if p.OnProgress != nil {
			mu.Lock()
			total := sess.BytesUploaded()
			mu.Unlock()
			p.OnProgress(total, p.Size)
		}
	}
	return uploaded, nil
}

// complete 提交分片并做可选的 CRC64 整体校验。
func (u *Uploader) complete(ctx context.Context, p Params,
	imur oss.InitiateMultipartUploadResult, sess *state.UploadSession,
	specs []PartSpec, resumed int) (*Result, error) {

	byNum := make(map[int]state.PartRecord, len(sess.Parts))
	for _, r := range sess.Parts {
		byNum[r.Number] = r
	}

	parts := make([]oss.UploadPart, 0, len(specs))
	var combined uint64
	for i, sp := range specs {
		rec, ok := byNum[sp.Number]
		if !ok {
			return nil, fmt.Errorf("ossx: 分片 #%d 未上传完成，无法提交 %s", sp.Number, p.ObjectKey)
		}
		parts = append(parts, oss.UploadPart{PartNumber: sp.Number, ETag: rec.ETag})

		if u.verifyCRC && rec.CRC64 != "" {
			crc, err := strconv.ParseUint(rec.CRC64, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("ossx: 分片 #%d 的 CRC64 记录损坏: %w", sp.Number, err)
			}
			if i == 0 {
				combined = crc
			} else {
				// CRC64Combine 按"前缀 CRC + 后缀 CRC + 后缀长度"合并，
				// 与把整个对象一次算完的结果一致。
				combined = oss.CRC64Combine(combined, crc, uint64(sp.Size))
			}
		}
	}

	var res oss.CompleteMultipartUploadResult
	err := retry.Do(ctx, u.retryCfg, u.log, "CompleteMultipartUpload "+p.ObjectKey,
		func(attempt int) error {
			r, e := u.client.Bucket.CompleteMultipartUpload(imur, parts)
			if e != nil {
				return ClassifyOSSError(e)
			}
			res = r
			return nil
		})
	if err != nil {
		return nil, err
	}

	out := &Result{
		Key:     p.ObjectKey,
		Size:    p.Size,
		ETag:    strings.Trim(res.ETag, `"`),
		CRC64:   combined,
		Parts:   len(parts),
		Method:  "multipart",
		Resumed: resumed,
	}

	if u.verifyCRC && combined != 0 {
		info, herr := u.client.Head(ctx, p.ObjectKey)
		if herr != nil {
			u.log.Warn("CRC64 校验时读取对象元信息失败", "key", p.ObjectKey, "err", herr)
		} else if info != nil && info.Size != p.Size {
			return nil, fmt.Errorf("ossx: 对象大小校验失败 %s: 期望 %d，实际 %d",
				p.ObjectKey, p.Size, info.Size)
		} else if info != nil && info.CRC64 != "" {
			want := strconv.FormatUint(combined, 10)
			if info.CRC64 != want {
				return nil, fmt.Errorf("ossx: CRC64 校验失败 %s: 本地=%s OSS=%s",
					p.ObjectKey, want, info.CRC64)
			}
			u.log.Debug("CRC64 校验通过", "key", p.ObjectKey, "crc64", want)
		}
	}

	// 成功后清理续传状态
	if derr := u.store.Delete(p.ObjectKey); derr != nil {
		u.log.Warn("清理续传状态失败", "key", p.ObjectKey, "err", derr)
	}
	return out, nil
}

// isNoSuchUpload 判断错误是否表示分片上传会话已不存在。
func isNoSuchUpload(err error) bool {
	var se oss.ServiceError
	if isServiceError(err, &se) {
		return se.Code == "NoSuchUpload" || se.StatusCode == 404
	}
	return false
}

// ClassifyOSSError 把 OSS SDK 错误标注为可重试/不可重试。
//
// 判定原则：只有明确的 4xx 客户端错误（且不是 408/429）才认定为不可重试，
// 其余一律按瞬时错误处理。长时间传输任务里，网络抖动的表现形式很多，
// 宁可多试几次也不要因为一个没预料到的错误形态就放弃几 GB 的进度。
func ClassifyOSSError(err error) error {
	if err == nil {
		return nil
	}
	if retry.IsCanceled(err) {
		return err
	}

	var se oss.ServiceError
	if isServiceError(err, &se) {
		switch {
		case se.StatusCode == 408 || se.StatusCode == 429:
			return retry.Transient(err, "OSS 限流或请求超时")
		case se.StatusCode >= 500:
			return retry.Transient(err, "OSS 服务端错误 %s", se.Code)
		case se.Code == "SecurityTokenExpired" || se.Code == "InvalidSecurityToken":
			return retry.Transient(err, "STS 凭证过期，需要刷新后重试")
		case se.Code == "NoSuchUpload":
			return retry.Permanent(err, "分片上传会话已失效，需重新开始")
		case se.StatusCode == 403:
			return retry.Permanent(err, "OSS 权限不足(%s)，请检查 RAM 策略与 bucket 授权", se.Code)
		case se.StatusCode == 404:
			return retry.Permanent(err, "bucket 或对象不存在(%s)", se.Code)
		case se.Code == "EntityTooSmall":
			return retry.Permanent(err, "分片小于 100KB，请增大 transfer.part_size_mb")
		case se.StatusCode >= 400 && se.StatusCode < 500:
			return retry.Permanent(err, "OSS 拒绝该请求(%s)", se.Code)
		}
		return retry.Transient(err, "OSS 返回异常状态 %d", se.StatusCode)
	}

	if isConnError(err) {
		return retry.Transient(err, "网络连接异常")
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return retry.Transient(err, "连接被提前关闭")
	}
	// 未知错误按瞬时处理（见上文判定原则）。
	return retry.Transient(err, "未分类错误，按可重试处理")
}

func formatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// FormatBytes 导出字节数格式化，供 CLI 展示使用。
func FormatBytes(n int64) string { return formatBytes(n) }
