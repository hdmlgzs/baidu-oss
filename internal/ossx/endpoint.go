package ossx

import (
	"context"
	"fmt"
	"strings"

	"github.com/hdmlgzs/baidu-oss/internal/config"
	"github.com/hdmlgzs/baidu-oss/internal/meta"
)

// EndpointDecision 描述 endpoint 的最终选择过程，便于向用户解释。
type EndpointDecision struct {
	Configured string // 用户配置里写的
	Resolved   string // 实际使用的
	Internal   bool   // 是否内网地址
	Reason     string // 为什么这样选
}

// ResolveEndpoint 根据 use_internal_endpoint 策略决定最终 endpoint。
//
// 策略：
//   - "true"  : 公网地址强制改写为 -internal
//   - "false" : 原样使用
//   - "auto"  : 探测 ECS 元数据；在 ECS 上且 bucket region 与实例 region
//     一致时改写为内网地址，否则保持公网
//
// 注意：只有 bucket 与 ECS 处于同一 region 时内网 endpoint 才可用，
// 跨 region 访问内网地址会直接连接失败。auto 模式会据此做判断。
func ResolveEndpoint(ctx context.Context, cfg *config.Config) EndpointDecision {
	configured := normalizeEndpoint(cfg.OSS.Endpoint)
	d := EndpointDecision{Configured: configured, Resolved: configured}

	if configured == "" {
		d.Reason = "未配置 endpoint"
		return d
	}

	if !isAliyunOSSEndpoint(configured) {
		d.Resolved = configured
		d.Internal = strings.Contains(configured, "-internal.")
		d.Reason = fmt.Sprintf("%s 是自定义域名/CNAME，保持不变", configured)
		return d
	}

	d.Internal = strings.Contains(configured, "-internal.")

	switch cfg.OSS.UseInternalEndpoint {
	case "true":
		if d.Internal {
			d.Reason = "已是内网 endpoint"
			return d
		}
		d.Resolved = ToInternal(configured)
		d.Internal = true
		d.Reason = "use_internal_endpoint=true，强制改写为内网 endpoint"
		return d

	case "false":
		d.Reason = "use_internal_endpoint=false，使用配置的 endpoint"
		return d
	}

	// auto
	if d.Internal {
		d.Reason = "已是内网 endpoint"
		return d
	}

	info := meta.NewClient().Probe(ctx)
	if !info.Available || info.RegionID == "" {
		d.Reason = "未探测到 ECS 元数据（可能不在 ECS 上），使用公网 endpoint"
		return d
	}

	epRegion := regionFromEndpoint(configured)
	if epRegion == "" {
		d.Reason = fmt.Sprintf("无法从 %s 解析 region，使用公网 endpoint", configured)
		return d
	}
	if epRegion != info.RegionID {
		d.Reason = fmt.Sprintf("实例 region=%s 与 endpoint region=%s 不一致，"+
			"跨 region 无法走内网，使用公网 endpoint", info.RegionID, epRegion)
		return d
	}

	d.Resolved = ToInternal(configured)
	d.Internal = true
	d.Reason = fmt.Sprintf("探测到 ECS 实例 %s 位于 %s，与 bucket region 一致，自动切换内网 endpoint",
		info.InstanceID, info.RegionID)
	return d
}

// normalizeEndpoint 去掉协议前缀和结尾斜杠。SDK 接受带或不带 scheme 的形式，
// 但内网改写逻辑需要统一处理，这里保留 scheme 以便区分 http/https。
func normalizeEndpoint(ep string) string {
	ep = strings.TrimSpace(ep)
	ep = strings.TrimRight(ep, "/")
	return ep
}

// hostOf 取出 endpoint 的主机名部分（去掉 scheme）。
func hostOf(ep string) string {
	s := ep
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.Index(s, "/"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}

// isAliyunOSSEndpoint 判断是否为阿里云官方 OSS endpoint（而非自定义域名）。
func isAliyunOSSEndpoint(ep string) bool {
	h := hostOf(ep)
	return strings.HasSuffix(h, ".aliyuncs.com") && strings.HasPrefix(h, "oss-")
}

// ToInternal 把公网 endpoint 改写为内网 endpoint，保留原有 scheme。
// 已经是内网地址或无法识别时原样返回。
func ToInternal(ep string) string {
	scheme := ""
	rest := ep
	if i := strings.Index(rest, "://"); i >= 0 {
		scheme = rest[:i+3]
		rest = rest[i+3:]
	}
	host := rest
	suffix := ""
	if i := strings.Index(host, "/"); i >= 0 {
		suffix = host[i:]
		host = host[:i]
	}
	lower := strings.ToLower(host)
	// 必须同时满足"oss- 前缀"和".aliyuncs.com 后缀"才是 OSS 官方 endpoint。
	// 只检查后缀会把 ecs.aliyuncs.com 之类的其它产品域名错误地改写成
	// ecs-internal.aliyuncs.com。
	if !strings.HasPrefix(lower, "oss-") || !strings.HasSuffix(lower, ".aliyuncs.com") {
		return ep
	}
	if strings.Contains(lower, "-internal.") {
		return ep
	}
	// oss-cn-hangzhou.aliyuncs.com -> oss-cn-hangzhou-internal.aliyuncs.com
	idx := strings.LastIndex(lower, ".aliyuncs.com")
	internalHost := host[:idx] + "-internal" + host[idx:]
	return scheme + internalHost + suffix
}

// regionFromEndpoint 从 endpoint 提取 region-id。
// oss-cn-hangzhou.aliyuncs.com            -> cn-hangzhou
// oss-cn-hangzhou-internal.aliyuncs.com   -> cn-hangzhou
// oss-accelerate.aliyuncs.com              -> accelerate
func regionFromEndpoint(ep string) string {
	h := hostOf(ep)
	if !strings.HasPrefix(h, "oss-") {
		return ""
	}
	body := strings.TrimPrefix(h, "oss-")
	body = strings.TrimSuffix(body, ".aliyuncs.com")
	body = strings.TrimSuffix(body, "-internal")
	if body == "" {
		return ""
	}
	return body
}

// IsInternal 判断 endpoint 是否为内网地址。
func IsInternal(ep string) bool {
	return strings.Contains(hostOf(ep), "-internal.")
}
