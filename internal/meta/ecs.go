// Package meta 探测阿里云 ECS 实例元数据，用于自动选择 OSS 内网 endpoint。
//
// ECS 元数据服务固定地址为 http://100.100.100.200/latest/meta-data/，
// 只有实例本身能访问。支持两种模式：
//   - 普通模式：直接 GET
//   - 加固模式（IMDSv2 风格）：先 PUT /latest/api/token 换取临时 token，
//     再带 X-aliyun-ecs-metadata-token 头访问
//
// 探测失败不是错误 —— 说明我们不在 ECS 上（或元数据服务被禁用），
// 调用方应当回退到用户显式配置的 endpoint。
package meta

import (
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	metadataBase    = "http://100.100.100.200"
	tokenPath       = "/latest/api/token"
	tokenHeader     = "X-aliyun-ecs-metadata-token"
	tokenTTLHeader  = "X-aliyun-ecs-metadata-token-ttl-seconds"
	defaultProbeTTL = 2 * time.Second
)

// Info 是探测到的实例信息。
type Info struct {
	Available  bool
	RegionID   string
	ZoneID     string
	InstanceID string
	// Hardened 表示元数据服务处于加固模式（需要 token）。
	Hardened bool
}

// Client 是元数据探测客户端。
type Client struct {
	HTTPClient *http.Client
	Timeout    time.Duration
}

// NewClient 返回一个带短超时的探测客户端。
func NewClient() *Client {
	t := defaultProbeTTL
	return &Client{
		HTTPClient: &http.Client{Timeout: t + time.Second},
		Timeout:    t,
	}
}

// Probe 探测当前实例信息。任何失败都返回 Available=false，不返回 error，
// 因为"不在 ECS 上"是完全正常的情况。
func (c *Client) Probe(ctx context.Context) Info {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout+2*time.Second)
	defer cancel()

	token, hardened := c.fetchToken(ctx)

	info := Info{Hardened: hardened}
	get := func(path string) string {
		return c.get(ctx, path, token)
	}

	info.RegionID = get("/latest/meta-data/region-id")
	info.ZoneID = get("/latest/meta-data/zone-id")
	info.InstanceID = get("/latest/meta-data/instance-id")
	info.Available = info.RegionID != "" || info.InstanceID != ""
	return info
}

func (c *Client) fetchToken(ctx context.Context) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, metadataBase+tokenPath, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set(tokenTTLHeader, "300")
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	return strings.TrimSpace(string(body)), true
}

func (c *Client) get(ctx context.Context, path, token string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataBase+path, nil)
	if err != nil {
		return ""
	}
	if token != "" {
		req.Header.Set(tokenHeader, token)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

// OSSEndpointForRegion 由 region-id 推导 OSS endpoint。
// internal=true 时返回内网地址（ECS 内访问免流量费、延迟更低）。
func OSSEndpointForRegion(regionID string, internal bool) string {
	regionID = strings.TrimSpace(regionID)
	if regionID == "" {
		return ""
	}
	if internal {
		return "oss-" + regionID + "-internal.aliyuncs.com"
	}
	return "oss-" + regionID + ".aliyuncs.com"
}
