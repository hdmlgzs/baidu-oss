// Package ossx 封装阿里云 OSS 的客户端构造与流式分片上传。
//
// 本项目的核心价值就在这一层：从百度网盘下载的数据**不落地**，
// 直接在内存里按分片喂给 OSS 的 UploadPart，且 endpoint 走内网。
package ossx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/hdmlgzs/baidu-oss/internal/config"
)

// Client 是绑定到某个 bucket 的 OSS 客户端。
type Client struct {
	Raw        *oss.Client
	Bucket     *oss.Bucket
	BucketName string
	Decision   EndpointDecision
	Region     string
	Log        *slog.Logger
}

// New 构造 OSS 客户端。它会自动决定使用内网还是公网 endpoint。
func New(ctx context.Context, cfg *config.Config, log *slog.Logger) (*Client, error) {
	if err := cfg.RequireOSS(); err != nil {
		return nil, err
	}

	decision := ResolveEndpoint(ctx, cfg)
	if decision.Resolved == "" {
		return nil, fmt.Errorf("无法确定 OSS endpoint")
	}
	if decision.Resolved != decision.Configured {
		log.Info("OSS endpoint 已改写",
			"configured", decision.Configured,
			"resolved", decision.Resolved,
			"reason", decision.Reason)
	} else {
		log.Debug("OSS endpoint", "resolved", decision.Resolved, "reason", decision.Reason)
	}

	opts := []oss.ClientOption{
		oss.Timeout(
			int64(cfg.OSS.ConnectTimeout/time.Second),
			int64(cfg.OSS.ReadWriteTimeout/time.Second),
		),
		// 打开 SDK 自带的分片 CRC 校验：每个 UploadPart 都会拿本地计算的
		// CRC64 与 OSS 返回的 X-Oss-Hash-Crc64ecma 比对，不一致直接报错。
		// 内网传输本身很可靠，这一层校验的开销可以忽略。
		oss.EnableCRC(true),
	}
	if strings.TrimSpace(cfg.OSS.SecurityToken) != "" {
		opts = append(opts, oss.SecurityToken(cfg.OSS.SecurityToken))
	}

	raw, err := oss.New(decision.Resolved, cfg.OSS.AccessKeyID, cfg.OSS.AccessKeySecret, opts...)
	if err != nil {
		return nil, fmt.Errorf("创建 OSS 客户端失败: %w", err)
	}
	// 内网长连接复用对吞吐影响明显，提高每主机空闲连接数。
	if cfg.OSS.MaxIdleConnsPerHost > 0 && raw.Config != nil {
		raw.Config.HTTPMaxConns.MaxIdleConnsPerHost = cfg.OSS.MaxIdleConnsPerHost
		raw.Config.HTTPMaxConns.MaxIdleConns = cfg.OSS.MaxIdleConnsPerHost * 2
	}

	bucket, err := raw.Bucket(cfg.OSS.Bucket)
	if err != nil {
		return nil, fmt.Errorf("绑定 bucket %s 失败: %w", cfg.OSS.Bucket, err)
	}

	return &Client{
		Raw:        raw,
		Bucket:     bucket,
		BucketName: cfg.OSS.Bucket,
		Decision:   decision,
		Region:     regionFromEndpoint(decision.Resolved),
		Log:        log,
	}, nil
}

// ClientParams 是构造 Client 的显式参数。
//
// 单独抽出来是为了让测试（以及需要绕过内网自动判定的高级用法）
// 能够直接指定 endpoint，而不必去伪造 ECS 元数据服务。
type ClientParams struct {
	Endpoint        string
	Bucket          string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string

	ConnectTimeout      time.Duration
	ReadWriteTimeout    time.Duration
	MaxIdleConnsPerHost int

	// PathStyle 为 true 时使用 path-style 访问（bucket 放在路径里）。
	// 仅用于测试或自定义网关，生产环境用默认的 virtual-hosted style。
	PathStyle bool
	// DisableCRC 关闭 SDK 的分片级 CRC 校验（仅测试用）。
	DisableCRC bool

	Log *slog.Logger
}

// NewWithOptions 按显式参数构造客户端，不做内网自动判定。
func NewWithOptions(p ClientParams) (*Client, error) {
	if strings.TrimSpace(p.Endpoint) == "" {
		return nil, fmt.Errorf("ossx: endpoint 不能为空")
	}
	if strings.TrimSpace(p.Bucket) == "" {
		return nil, fmt.Errorf("ossx: bucket 不能为空")
	}
	log := p.Log
	if log == nil {
		log = slog.Default()
	}
	if p.ConnectTimeout <= 0 {
		p.ConnectTimeout = 15 * time.Second
	}
	if p.ReadWriteTimeout <= 0 {
		p.ReadWriteTimeout = 120 * time.Second
	}

	opts := []oss.ClientOption{
		oss.Timeout(int64(p.ConnectTimeout/time.Second), int64(p.ReadWriteTimeout/time.Second)),
		oss.EnableCRC(!p.DisableCRC),
	}
	if strings.TrimSpace(p.SecurityToken) != "" {
		opts = append(opts, oss.SecurityToken(p.SecurityToken))
	}
	if p.PathStyle {
		opts = append(opts, oss.ForcePathStyle(true))
	}

	raw, err := oss.New(p.Endpoint, p.AccessKeyID, p.AccessKeySecret, opts...)
	if err != nil {
		return nil, fmt.Errorf("创建 OSS 客户端失败: %w", err)
	}
	if p.MaxIdleConnsPerHost > 0 && raw.Config != nil {
		raw.Config.HTTPMaxConns.MaxIdleConnsPerHost = p.MaxIdleConnsPerHost
		raw.Config.HTTPMaxConns.MaxIdleConns = p.MaxIdleConnsPerHost * 2
	}
	bucket, err := raw.Bucket(p.Bucket)
	if err != nil {
		return nil, fmt.Errorf("绑定 bucket %s 失败: %w", p.Bucket, err)
	}

	return &Client{
		Raw:        raw,
		Bucket:     bucket,
		BucketName: p.Bucket,
		Decision: EndpointDecision{
			Configured: p.Endpoint,
			Resolved:   p.Endpoint,
			Internal:   IsInternal(p.Endpoint),
			Reason:     "显式指定 endpoint",
		},
		Region: regionFromEndpoint(p.Endpoint),
		Log:    log,
	}, nil
}

// Ping 校验凭证与 bucket 是否可用，返回可读的诊断信息。
// 这是 `doctor` 命令的核心：在跑几小时的传输任务之前先把配置问题暴露出来。
//
// ⚠️ 这里刻意用 GetBucketInfo 而不是 SDK 的 IsBucketExist：
// 后者内部是 ListBuckets(Prefix=...)，**只列出当前账号所拥有的桶**。
// 当 bucket 属于别的账号（哪怕已配了 Bucket Policy 允许访问），
// IsBucketExist 会返回 (false, nil) —— 只取 error 就会把
// "桶根本不在你这个账号里" 误报成 "可访问"。这正是它曾经撒过的谎。
func (c *Client) Ping(ctx context.Context) error {
	type result struct {
		info oss.GetBucketInfoResult
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		info, err := c.Raw.GetBucketInfo(c.BucketName)
		ch <- result{info, err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			return describeOSSError(r.err, c.Decision.Resolved)
		}
		if r.info.BucketInfo.Name == "" {
			return fmt.Errorf("bucket %s 的响应为空，endpoint 可能不是 OSS", c.BucketName)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(20 * time.Second):
		return fmt.Errorf("连接 %s 超时（20s）：%s",
			c.Decision.Resolved, hintForTimeout(c.Decision))
	}
}

// IsPermissionError 判断错误是否为权限类问题（而非网络连通性问题）。
//
// 用来避免给出误导性建议：权限不足时提示"检查安全组/内网访问范围"
// 只会让人往错误方向排查。
func IsPermissionError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, k := range []string{"AccessDenied", "InvalidAccessKeyId",
		"SignatureDoesNotMatch", "does not belong to you", "Forbidden"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// CrossAccountHint 判断错误是否为"跨账号访问"并返回处置建议。
//
// OSS 在跨账号且没有 Bucket Policy 时会返回 "The bucket you access does not
// belong to you"，这条信息是诊断账号归属问题最可靠的线索。
func CrossAccountHint(err error) string {
	if err == nil {
		return ""
	}
	if !strings.Contains(err.Error(), "does not belong to you") {
		return ""
	}
	return "该 bucket 不属于当前 AccessKey 所在账号。" +
		"跨账号时给 RAM 用户加策略是**无效**的，必须在 bucket 所属账号上配置 Bucket Policy，" +
		"授权本账号的 RAM 用户（acs:ram::<账号ID>:user/<用户名>）访问；" +
		"或直接改用 bucket 所属账号下的 AccessKey"
}

func hintForTimeout(d EndpointDecision) string {
	if d.Internal {
		return "内网 endpoint 只能在**同 region 的 ECS 内部**访问。" +
			"如果你在本地/其它 region 运行，请把 oss.use_internal_endpoint 设为 false"
	}
	return "请检查 endpoint 拼写、网络出口与安全组/防火墙设置"
}

// describeOSSError 把 SDK 错误翻译成可操作的提示。
func describeOSSError(err error, endpoint string) error {
	var se oss.ServiceError
	if isServiceError(err, &se) {
		switch se.Code {
		case "InvalidAccessKeyId":
			return fmt.Errorf("OSS AccessKeyId 无效: %w", err)
		case "SignatureDoesNotMatch":
			return fmt.Errorf("OSS AccessKeySecret 不匹配（签名校验失败）: %w", err)
		case "AccessDenied":
			// 跨账号访问时 OSS 会给出 "The bucket you access does not belong to
			// you"，这条信息比笼统的"权限不足"有用得多 —— 直接指向真正的修法。
			if hint := CrossAccountHint(err); hint != "" {
				return fmt.Errorf("%s: %w", hint, err)
			}
			return fmt.Errorf("OSS 权限不足（AccessDenied），请检查 RAM 策略是否包含该 bucket: %w", err)
		case "NoSuchBucket":
			return fmt.Errorf("bucket 不存在，或它不在 %s 对应的 region: %w", endpoint, err)
		case "SecurityTokenExpired", "InvalidSecurityToken":
			return fmt.Errorf("STS 临时凭证已失效，请重新获取: %w", err)
		}
		return fmt.Errorf("OSS 服务返回错误 [code=%s status=%d requestID=%s]: %w",
			se.Code, se.StatusCode, se.RequestID, err)
	}
	if isConnError(err) {
		return fmt.Errorf("无法连接 OSS endpoint %s: %w（%s）", endpoint, err, hintForTimeout(EndpointDecision{Resolved: endpoint, Internal: IsInternal(endpoint)}))
	}
	return err
}

func isServiceError(err error, out *oss.ServiceError) bool {
	if e, ok := err.(oss.ServiceError); ok {
		*out = e
		return true
	}
	if e, ok := err.(*oss.ServiceError); ok {
		*out = *e
		return true
	}
	// SDK 有时把 ServiceError 包在别的错误里
	s := err.Error()
	return strings.Contains(s, "StatusCode=") || strings.Contains(s, "ErrorCode=")
}

func isConnError(err error) bool {
	s := strings.ToLower(err.Error())
	for _, k := range []string{"connection refused", "no such host", "i/o timeout",
		"network is unreachable", "dial tcp", "eof", "connection reset"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	return false
}

// StorageClass 把配置字符串映射为 SDK 类型。
func StorageClass(s string) oss.StorageClassType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ia", "infrequent":
		return oss.StorageIA
	case "archive":
		return oss.StorageArchive
	case "coldarchive", "cold_archive":
		return oss.StorageColdArchive
	case "deepcoldarchive", "deep_cold_archive":
		return oss.StorageDeepColdArchive
	default:
		return oss.StorageStandard
	}
}

// ObjectMeta 描述写入对象时附带的元信息。
type ObjectMeta struct {
	StorageClass         string
	ServerSideEncryption string
	ContentType          string
	// Extra 是自定义 x-oss-meta-* 头。
	Extra map[string]string
}

// Options 把 ObjectMeta 转成 SDK 的 Option 列表。
func (m ObjectMeta) Options() []oss.Option {
	var opts []oss.Option
	if sc := StorageClass(m.StorageClass); sc != "" {
		opts = append(opts, oss.StorageClass(sc))
	}
	if strings.TrimSpace(m.ServerSideEncryption) != "" {
		opts = append(opts, oss.ServerSideEncryption(m.ServerSideEncryption))
	}
	if strings.TrimSpace(m.ContentType) != "" {
		opts = append(opts, oss.ContentType(m.ContentType))
	}
	for k, v := range m.Extra {
		if k == "" || v == "" {
			continue
		}
		opts = append(opts, oss.Meta(k, v))
	}
	return opts
}

// ObjectInfo 是远端对象的摘要，用于 sync 比对。
type ObjectInfo struct {
	Key          string
	Size         int64
	ETag         string
	CRC64        string
	LastModified time.Time
	StorageClass string
}

// Head 获取对象元信息；对象不存在时返回 (nil, nil)。
func (c *Client) Head(ctx context.Context, key string) (*ObjectInfo, error) {
	var hdr http.Header
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		hdr, err = c.Bucket.GetObjectDetailedMeta(key)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil {
		var se oss.ServiceError
		if isServiceError(err, &se) && (se.StatusCode == http.StatusNotFound || se.Code == "NoSuchKey") {
			return nil, nil
		}
		return nil, describeOSSError(err, c.Decision.Resolved)
	}

	info := &ObjectInfo{
		Key:          key,
		ETag:         strings.Trim(hdr.Get("ETag"), `"`),
		CRC64:        hdr.Get(oss.HTTPHeaderOssCRC64),
		StorageClass: hdr.Get("X-Oss-Storage-Class"),
	}
	if v := hdr.Get("Content-Length"); v != "" {
		fmt.Sscanf(v, "%d", &info.Size)
	}
	if v := hdr.Get("Last-Modified"); v != "" {
		if t, e := http.ParseTime(v); e == nil {
			info.LastModified = t
		}
	}
	return info, nil
}

// Exists 判断对象是否存在。
func (c *Client) Exists(ctx context.Context, key string) (bool, error) {
	info, err := c.Head(ctx, key)
	if err != nil {
		return false, err
	}
	return info != nil, nil
}

// Abort 取消一个进行中的分片上传，释放已占用的存储空间。
//
// 注意：未完成的分片上传在 OSS 里是**照常计费**的，任务失败后如果
// 确定不再续传，一定要调用它清理。
func (c *Client) Abort(ctx context.Context, key, uploadID string) error {
	imur := oss.InitiateMultipartUploadResult{
		Bucket:   c.BucketName,
		Key:      key,
		UploadID: uploadID,
	}
	done := make(chan error, 1)
	go func() { done <- c.Bucket.AbortMultipartUpload(imur) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ListPendingUploads 列出 bucket 中所有未完成的分片上传。
//
// 这些碎片在 OSS 里照常占用存储并计费，是"传了一半就放弃"最常见的账单来源。
func (c *Client) ListPendingUploads(ctx context.Context, prefix string) ([]oss.UncompletedUpload, error) {
	var out []oss.UncompletedUpload
	marker := ""
	for {
		var res oss.ListMultipartUploadResult
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			opts := []oss.Option{oss.Prefix(prefix), oss.MaxUploads(1000)}
			if marker != "" {
				opts = append(opts, oss.KeyMarker(marker))
			}
			res, err = c.Bucket.ListMultipartUploads(opts...)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, describeOSSError(err, c.Decision.Resolved)
		}
		out = append(out, res.Uploads...)
		if !res.IsTruncated {
			break
		}
		marker = res.NextKeyMarker
		if marker == "" {
			break
		}
	}
	return out, nil
}
