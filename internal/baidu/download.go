package baidu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"golang.org/x/time/rate"
)

// Downloader 负责按 dlink 拉取文件字节，实现 ossx.PartSource 所需的能力。
//
// 鉴权细节（access_token 拼接 / Cookie 头）全部委托给 Client 的 Credential，
// 所以下载层对 OAuth 与 BDUSS 两种模式是无感的。
type Downloader struct {
	client  *Client
	limiter *rate.Limiter // 全局下载限速，可为 nil
	log     *slog.Logger

	// refresh 由上层注入，用于在 dlink 过期时重新获取。
	// path 在 BDUSS 模式下是必需的（网页版接口只认路径，不认 fs_id）。
	refresh func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error)
}

// DownloaderOptions 是构造 Downloader 的参数。
type DownloaderOptions struct {
	SpeedLimitKB int // 0 表示不限速
	Refresh      func(ctx context.Context, fsid int64, filePath string) (*FileEntry, error)
	Log          *slog.Logger
}

// NewDownloader 构造下载器。
func NewDownloader(c *Client, o DownloaderOptions) *Downloader {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	d := &Downloader{
		client:  c,
		log:     o.Log,
		refresh: o.Refresh,
	}
	if o.SpeedLimitKB > 0 {
		// burst 设为 256KB，配合分块读取实现平滑限速
		d.limiter = rate.NewLimiter(rate.Limit(o.SpeedLimitKB*1024), rateChunk)
	}
	return d
}

// FileSource 是绑定到单个网盘文件的字节源。
type FileSource struct {
	d *Downloader

	mu    sync.Mutex
	entry FileEntry // 含 dlink，可能因过期而被刷新
	size  int64

	canRange   bool
	rangeProbe bool
	probeErr   error
}

// NewFileSource 为某个文件创建字节源。entry 必须已经带有 dlink。
func NewFileSource(d *Downloader, entry FileEntry) *FileSource {
	return &FileSource{d: d, entry: entry, size: entry.Size}
}

// CanRandomRead 报告是否支持 Range 随机读。
//
// 探测结果决定上传策略：支持 Range 就能并发抓多个分片；
// 不支持则退化为单流顺序上传。
//
// 文档明确支持 Range 请求头（用途就是断点续传），但没有承诺一定返回
// 206，所以这里实测一次而不是想当然。
func (f *FileSource) CanRandomRead() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.canRange
}

// Probe 主动探测 dlink 是否可用、是否支持 Range。
//
// 这一步很关键：它能在真正开始搬运几 GB 数据之前，把"令牌无效 / 路径不在
// /apps 下 / 文件已删除 / UA 被防盗链拦截"等问题一次性暴露出来。
//
// ⚠️ dlink 会过期（errno=31360）。批量预取的链接在长时间传输后必然失效，
// 所以这里必须和 ReadPart/OpenStream 一样做"刷新后重试"。否则过期链接
// 会让文件在探测阶段就直接判失败，连重试的机会都没有 ——
// 实测踩过：81,906 个文件的目录预取了 1h40m，传输到后半程时
// 1,566 个文件因 dlink 过期在 Probe 阶段失败且未被重试。
func (f *FileSource) Probe(ctx context.Context) error {
	f.mu.Lock()
	if f.rangeProbe {
		err := f.probeErr
		f.mu.Unlock()
		return err
	}
	f.mu.Unlock()

	const maxDLinkRetry = 3
	var lastErr error
	for attempt := 1; attempt <= maxDLinkRetry; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := f.probeOnce(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isDLinkStale(err) || f.d.refresh == nil {
			return err
		}
		f.d.log.Warn("探测时 dlink 已失效，重新获取后重试",
			"path", f.path(), "attempt", attempt, "err", err)
		if rerr := f.refreshDLink(ctx); rerr != nil {
			return rerr
		}
		// 刷新后需要清除探测标记，让 probeOnce 真正重新探测
		f.mu.Lock()
		f.rangeProbe = false
		f.probeErr = nil
		f.mu.Unlock()
	}
	return lastErr
}

// probeOnce 执行一次探测。失败时写入 cached 的探测结果。
func (f *FileSource) probeOnce(ctx context.Context) error {

	probeLen := int64(1024)
	if f.size > 0 && f.size < probeLen {
		probeLen = f.size
	}

	req, err := f.newRequest(ctx, 0, probeLen-1)
	if err != nil {
		f.setProbe(false, err)
		return err
	}
	resp, err := f.d.client.http.Do(req)
	if err != nil {
		e := retry.Transient(err, "无法连接百度下载服务器")
		f.setProbe(false, e)
		return e
	}
	defer resp.Body.Close()

	canRange := false
	switch resp.StatusCode {
	case http.StatusPartialContent:
		canRange = true
	case http.StatusOK:
		// 服务器忽略了 Range，返回整个文件 —— 只能顺序流式。
		canRange = false
	case http.StatusRequestedRangeNotSatisfiable:
		// 0 字节文件或探测区间越界会落到这里，视为不支持 Range
		canRange = false
	case http.StatusForbidden, http.StatusUnauthorized:
		e := f.dlinkRejectedError(resp)
		f.setProbe(false, e)
		return e
	case http.StatusNotFound:
		e := retry.Permanent(fmt.Errorf("文件不存在或已被删除（HTTP 404）: %s", f.path()),
			"用 baidu-oss ls 确认文件是否还在网盘里")
		f.setProbe(false, e)
		return e
	default:
		e := classifyStatus(resp.StatusCode, f.path())
		f.setProbe(false, e)
		return e
	}

	// 状态码正常也要确认 body 不是 JSON 错误（百度失败时返回 HTTP 200 + JSON）。
	// inspectBody 只 peek 不消费，探测阶段直接丢弃即可。
	if _, jerr := inspectBody(resp); jerr != nil {
		f.setProbe(false, jerr)
		return jerr
	}

	// 校验 Content-Range / Content-Length 是否真的对应我们请求的区间。
	// 有些节点会返回 206 但实际给的是整个文件。
	if canRange {
		if cl := resp.Header.Get("Content-Length"); cl != "" {
			n, _ := strconv.ParseInt(cl, 10, 64)
			if n > 0 && n != probeLen && n != f.size {
				f.d.log.Debug("206 响应的 Content-Length 与请求区间不符，降级为顺序模式",
					"path", f.path(), "want", probeLen, "got", n)
				canRange = false
			}
		}
	}

	f.setProbe(canRange, nil)
	f.d.log.Debug("dlink 探测完成",
		"path", f.path(), "size", f.size, "can_range", canRange, "status", resp.StatusCode)
	return nil
}

func (f *FileSource) setProbe(canRange bool, err error) {
	f.mu.Lock()
	f.canRange = canRange
	f.rangeProbe = true
	f.probeErr = err
	f.mu.Unlock()
}

// dlinkRejectedError 把 401/403 翻译成带处置建议的错误。
func (f *FileSource) dlinkRejectedError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	detail := truncate(string(body), 256)

	// ⚠️ 必须**解析 JSON 取错误码字段**，绝不能用 strings.Contains 找数字。
	//
	// 实测踩过：响应体是
	//   {"error_code":31360,"error_msg":"expire time out error",
	//    "request_id":8753268313266012795}
	// 其中 request_id 恰好含子串 "31326"，于是子串匹配把「链接过期(31360)」
	// 误判成「防盗链(31326)」这一永久错误，本该重试的文件直接失败。
	// request_id 是长数字串，撞上任何 5 位错误码的概率并不低。
	var e downloadErrorBody
	code := 0
	if json.Unmarshal(body, &e) == nil {
		code = e.Code()
	}

	switch code {
	case ErrnoAntiLeech: // 31326 命中防盗链，通常是 User-Agent 不对
		return retry.Permanent(fmt.Errorf("命中百度防盗链（errno=31326）: %s", detail),
			"确认 baidu.user_agent 与当前鉴权模式匹配（oauth 用 pan.baidu.com，bduss 用 netdisk）")
	case ErrnoDLinkBadSign: // 31362 签名错误，dlink 被截断或改写
		return retry.Permanent(fmt.Errorf("dlink 签名错误（errno=31362）: %s", detail),
			"不要截断或改写 dlink 查询串；确认 baidu.append_token_to_dlink 设置正确")
	case ErrnoDLinkExpired: // 31360 过期，必须刷新后重试
		return &errDLinkStale{err: retry.Transient(
			fmt.Errorf("dlink 已过期（error_code=31360）: %s", detail),
			"将重新获取下载链接后重试")}
	}

	// 解析不出错误码时按可重试处理：长任务里过期是最常见原因，
	// 误判为永久失败会直接丢文件，代价远大于多试一次。
	return &errDLinkStale{err: retry.Transient(
		fmt.Errorf("dlink 被拒绝（HTTP %d）: %s", resp.StatusCode, detail),
		"dlink 可能已过期（有效期 8 小时）或缺少鉴权信息")}
}

func (f *FileSource) path() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entry.Path
}

// ReadPart 读取 [offset, offset+len(buf))，必须读满。
func (f *FileSource) ReadPart(ctx context.Context, buf []byte, offset int64) error {
	if len(buf) == 0 {
		return nil
	}
	if offset < 0 {
		return retry.Permanent(errors.New("baidu: 负的读取偏移"), "")
	}
	if offset+int64(len(buf)) > f.size {
		return retry.Permanent(fmt.Errorf(
			"baidu: 读取区间 [%d,%d) 超出文件大小 %d", offset, offset+int64(len(buf)), f.size), "")
	}

	// dlink 有时效（8 小时，且可能因风控提前失效），过期后需重新获取。
	// 这一层重试独立于上层的网络重试。
	const maxDLinkRetry = 3
	var lastErr error
	for attempt := 1; attempt <= maxDLinkRetry; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := f.readOnce(ctx, buf, offset)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isDLinkStale(err) || f.d.refresh == nil {
			return err
		}
		f.d.log.Warn("dlink 已失效，重新获取后重试",
			"path", f.path(), "attempt", attempt, "err", err)
		if rerr := f.refreshDLink(ctx); rerr != nil {
			return rerr
		}
	}
	return lastErr
}

// readOnce 执行一次 Range 读取。
func (f *FileSource) readOnce(ctx context.Context, buf []byte, offset int64) error {
	req, err := f.newRequest(ctx, offset, offset+int64(len(buf))-1)
	if err != nil {
		return err
	}
	resp, err := f.d.client.http.Do(req)
	if err != nil {
		return retry.Transient(err, "网络连接失败")
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		// 正常
	case http.StatusOK:
		// 服务器忽略了 Range。只有"从头读且刚好读完整个文件"时才可用。
		if offset != 0 || int64(len(buf)) != f.size {
			return retry.Permanent(fmt.Errorf(
				"百度下载服务器不支持 Range 分段（返回 200 而非 206），offset=%d", offset),
				"该文件只能顺序上传，程序会自动降级")
		}
	case http.StatusForbidden, http.StatusUnauthorized:
		return f.dlinkRejectedError(resp)
	case http.StatusRequestedRangeNotSatisfiable:
		return retry.Permanent(fmt.Errorf(
			"Range 请求被拒绝(416)：offset=%d len=%d size=%d，文件可能已被修改",
			offset, len(buf), f.size), "重新执行任务以获取最新的文件元信息")
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return classifyStatusWithBody(resp.StatusCode, f.path(), body)
	}

	// 状态码正常，但 body 仍可能是 JSON 错误（HTTP 200 + {"errno":...}）。
	// inspectBody 只 peek，正常文件数据不会被消费掉。
	reader, jerr := inspectBody(resp)
	if jerr != nil {
		return jerr
	}

	var body io.Reader = reader
	if f.d.limiter != nil {
		body = &limitedReader{ctx: ctx, r: body, limiter: f.d.limiter}
	}

	n, err := io.ReadFull(body, buf)
	if err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return retry.Transient(fmt.Errorf(
				"下载被提前中断：期望 %d 字节，实际读到 %d 字节", len(buf), n),
				"百度侧可能限速或断连，将重试")
		}
		if retry.IsCanceled(err) {
			return err
		}
		return retry.Transient(err, "读取下载流失败")
	}
	return nil
}

// OpenStream 打开从 offset 开始的顺序流（不支持 Range 时的降级路径）。
func (f *FileSource) OpenStream(ctx context.Context, offset int64) (io.ReadCloser, error) {
	const maxDLinkRetry = 3
	var lastErr error
	for attempt := 1; attempt <= maxDLinkRetry; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rc, err := f.openOnce(ctx, offset)
		if err == nil {
			return rc, nil
		}
		lastErr = err
		if !isDLinkStale(err) || f.d.refresh == nil {
			return nil, err
		}
		f.d.log.Warn("dlink 已失效，重新获取后重试",
			"path", f.path(), "attempt", attempt, "err", err)
		if rerr := f.refreshDLink(ctx); rerr != nil {
			return nil, rerr
		}
	}
	return nil, lastErr
}

func (f *FileSource) openOnce(ctx context.Context, offset int64) (io.ReadCloser, error) {
	var (
		req *http.Request
		err error
	)
	if offset > 0 {
		req, err = f.newRequest(ctx, offset, -1) // 开区间读到文件末尾
	} else {
		req, err = f.newRequestNoRange(ctx)
	}
	if err != nil {
		return nil, err
	}

	resp, err := f.d.client.http.Do(req)
	if err != nil {
		return nil, retry.Transient(err, "网络连接失败")
	}

	switch resp.StatusCode {
	case http.StatusOK, http.StatusPartialContent:
		// ok
	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, classifyStatusWithBody(resp.StatusCode, f.path(), body)
	}

	reader, jerr := inspectBody(resp)
	if jerr != nil {
		resp.Body.Close()
		return nil, jerr
	}
	if f.d.limiter != nil {
		reader = &limitedReader{ctx: ctx, r: reader, limiter: f.d.limiter}
	}
	// Close 时关闭原始响应体，释放底层连接
	return &readCloserWrapper{Reader: reader, Closer: resp.Body}, nil
}

// refreshDLink 重新获取 dlink。
func (f *FileSource) refreshDLink(ctx context.Context) error {
	f.mu.Lock()
	fsid, p := f.entry.FSID, f.entry.Path
	f.mu.Unlock()

	e, err := f.d.refresh(ctx, fsid, p)
	if err != nil {
		return retry.Permanent(err, "无法重新获取下载链接")
	}
	f.mu.Lock()
	oldSize := f.size
	f.entry = *e
	if e.Size > 0 {
		f.size = e.Size
	}
	f.mu.Unlock()

	if oldSize != f.size {
		return retry.Permanent(fmt.Errorf(
			"文件大小已变化（%d → %d），续传会话不再有效", oldSize, f.size),
			"请用 baidu-oss resume --clean 清理该对象的续传状态后重新开始")
	}
	return nil
}

// newRequest 构造带 Range 的请求。endInclusive < 0 表示读到文件末尾。
func (f *FileSource) newRequest(ctx context.Context, start, endInclusive int64) (*http.Request, error) {
	req, err := f.newBaseRequest(ctx)
	if err != nil {
		return nil, err
	}
	if endInclusive >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, endInclusive))
	} else {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	return req, nil
}

// newRequestNoRange 构造不带 Range 的请求。
func (f *FileSource) newRequestNoRange(ctx context.Context) (*http.Request, error) {
	return f.newBaseRequest(ctx)
}

// newBaseRequest 构造一个已加签的 GET 请求。
//
// 加签由 Client.SignDownload 统一完成：OAuth 模式把 access_token 拼到 dlink
// 的 query 上（文档明确要求），BDUSS 模式设置 Cookie 头。两种模式都会设置
// 该模式对应的 User-Agent，否则命中防盗链（errno=31326）。
func (f *FileSource) newBaseRequest(ctx context.Context) (*http.Request, error) {
	dlink := f.dlink()
	if strings.TrimSpace(dlink) == "" {
		return nil, retry.Permanent(ErrNoDLink, "请先调用 DLink 获取下载地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlink, nil)
	if err != nil {
		return nil, retry.Permanent(fmt.Errorf("dlink 不是合法 URL: %w", err),
			"不要手工截断或改写 dlink（errno=31362 签名错误）")
	}
	if err := f.d.client.SignDownload(ctx, req); err != nil {
		return nil, retry.Permanent(err, "")
	}
	return req, nil
}

func (f *FileSource) dlink() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entry.DLink
}

// setDownloadHeaders 设置百度下载必需的请求头。
//
// User-Agent 必须是当前凭证模式要求的值：OAuth 模式是 pan.baidu.com
// （错误码 31326"命中防盗链"的官方排查项就是它），Cookie 模式是网盘客户端 UA。
// 用默认的 Go-http-client UA 会直接被拒。
func setDownloadHeaders(req *http.Request, ua string) {
	if ua == "" {
		ua = "pan.baidu.com"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Referer", "https://pan.baidu.com/disk/home")
}

// ---------------------------------------------------------------------------
// 错误响应识别
// ---------------------------------------------------------------------------

// inspectBody 检查响应体是否是"HTTP 状态码正常、内容是 JSON 错误"的情况。
//
// 这是百度下载接口的一个重要特性：失败时返回 HTTP 200 加
//
//	{"errno":31360,"show_msg":"download link expired","request_id":123}
//
// 如果不识别，就会把这段 JSON 当成文件内容写进 OSS —— 静默的数据损坏。
//
// ⚠️ 实现上必须用 bufio.Peek 而**不能**直接 ReadAll：Content-Type 缺失或
// 不规范时（百度并不总是返回 application/octet-stream），把 body 读走
// 会让调用方少读到开头那一段字节，而且不会有任何报错。
//
// 返回的 io.Reader 已经包含了被 peek 过的字节，调用方必须从它继续读。
func inspectBody(resp *http.Response) (io.Reader, error) {
	// 明确的二进制类型直接放行，省掉一次 peek
	if looksLikeBinaryContent(resp.Header.Get("Content-Type")) {
		return resp.Body, nil
	}

	br := bufio.NewReaderSize(resp.Body, 8192)
	head, err := br.Peek(1)
	if err != nil || len(head) == 0 {
		// 空 body 或读不到：交给上层按长度校验发现问题
		return br, nil
	}
	if head[0] != '{' {
		return br, nil
	}
	// 只有真的像 JSON 错误时才把内容读出来解析。
	// 两种字段命名都要认：xpan 用 errno，下载网关用 error_code。
	more, _ := br.Peek(256)
	peeked := string(more)
	if !strings.Contains(peeked, `"errno"`) && !strings.Contains(peeked, `"error_code"`) {
		return br, nil
	}
	body, _ := io.ReadAll(io.LimitReader(br, 8192))
	return nil, parseDownloadError(body, resp.StatusCode)
}

// parseDownloadError 把下载失败的 JSON 体翻译成带分类的错误。
func parseDownloadError(body []byte, status int) error {
	var e downloadErrorBody
	if err := json.Unmarshal(body, &e); err != nil || e.Code() == 0 {
		return retry.Permanent(fmt.Errorf(
			"下载返回了非文件内容（HTTP %d）: %s", status, truncate(string(body), 256)),
			"确认该路径在应用可访问范围内，且 dlink 未过期")
	}

	ae := &APIError{
		Errno:     e.Code(),
		Method:    "download",
		ErrMsg:    e.Message(),
		RequestID: e.RequestID.String(),
		Raw:       truncate(string(body), 512),
	}
	switch {
	case ae.IsDLinkStale():
		return &errDLinkStale{err: retry.Transient(ae, "dlink 已过期，将自动重新获取")}
	case ae.IsTokenExpired():
		return retry.Transient(ae, "令牌失效，刷新后重试")
	case ae.IsRateLimited():
		return retry.Transient(ae, "触发限流，退避后重试")
	case ae.Errno == ErrnoAccountRiskCtrl:
		return retry.Permanent(ae, "")
	default:
		return retry.Permanent(ae, "")
	}
}

// looksLikeBinaryContent 判断 Content-Type 是否明确表示二进制文件内容。
func looksLikeBinaryContent(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct == "" {
		return false
	}
	if strings.HasPrefix(ct, "application/json") {
		return false
	}
	if strings.HasPrefix(ct, "text/") {
		return false
	}
	// 常见的文件类型都直接信任
	for _, p := range []string{
		"application/octet-stream", "application/zip", "application/x-",
		"application/pdf", "application/msword", "application/vnd.",
		"video/", "audio/", "image/",
	} {
		if strings.HasPrefix(ct, p) {
			return true
		}
	}
	return false
}

func bytesLookLikeJSON(b []byte) bool {
	s := strings.TrimSpace(string(b))
	return strings.HasPrefix(s, "{") && strings.Contains(s, `"errno"`)
}

// ---------------------------------------------------------------------------
// 限速与工具
// ---------------------------------------------------------------------------

// limitedReader 是全局限速包装器。
type limitedReader struct {
	ctx     context.Context
	r       io.Reader
	limiter *rate.Limiter
}

// rateChunk 必须 <= limiter 的 burst，否则 WaitN 会直接报错。
const rateChunk = 256 * 1024

func (l *limitedReader) Read(p []byte) (int, error) {
	if len(p) > rateChunk {
		p = p[:rateChunk]
	}
	// 防御性判空：limiter 缺失时退化为不限速，而不是 panic
	if l.limiter == nil {
		return l.r.Read(p)
	}
	if err := l.limiter.WaitN(l.ctx, len(p)); err != nil {
		return 0, err
	}
	return l.r.Read(p)
}

// Close 透传给底层 Reader（若其可关闭）。
func (l *limitedReader) Close() error {
	if c, ok := l.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// readCloserWrapper 把 Reader 与另一个 Closer 组合起来。
type readCloserWrapper struct {
	io.Reader
	io.Closer
}

// errDLinkStale 标记"dlink 已过期，刷新后可能恢复"。
type errDLinkStale struct{ err error }

func (e *errDLinkStale) Error() string { return e.err.Error() }
func (e *errDLinkStale) Unwrap() error { return e.err }

func isDLinkStale(err error) bool {
	var s *errDLinkStale
	return errors.As(err, &s)
}

func classifyStatus(status int, p string) error {
	return classifyStatusWithBody(status, p, nil)
}

// classifyStatusWithBody 把 HTTP 状态码翻译成带处置建议的错误。
func classifyStatusWithBody(status int, p string, body []byte) error {
	detail := ""
	if len(body) > 0 {
		detail = ": " + truncate(string(body), 200)
	}
	loc := ""
	if p != "" {
		loc = " path=" + p
	}
	switch {
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		return &errDLinkStale{err: retry.Transient(
			fmt.Errorf("下载被拒绝（HTTP %d）%s%s", status, loc, detail),
			"dlink 过期（有效期 8 小时）或缺少 access_token")}
	case status == http.StatusNotFound:
		return retry.Permanent(fmt.Errorf("文件不存在（HTTP 404）%s%s", loc, detail),
			"用 baidu-oss ls 确认文件是否还在")
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		return retry.Transient(fmt.Errorf("百度侧限流（HTTP %d）%s%s", status, loc, detail),
			"降低并发或稍后重试")
	case status >= 500:
		return retry.Transient(fmt.Errorf("百度服务器错误（HTTP %d）%s%s", status, loc, detail), "")
	case status >= 400:
		return retry.Permanent(fmt.Errorf("下载请求被拒绝（HTTP %d）%s%s", status, loc, detail), "")
	}
	return nil
}
