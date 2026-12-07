package ossx

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

// STS 端点。GetCallerIdentity 用通用端点即可，无需指定 region。
const stsEndpoint = "https://sts.aliyuncs.com"

// CallerIdentity 是通过 STS GetCallerIdentity 拿到的调用者身份。
type CallerIdentity struct {
	AccountID    string `json:"AccountId"`
	UserID       string `json:"UserId"`
	Arn          string `json:"Arn"`
	IdentityType string `json:"IdentityType"`
	RequestID    string `json:"RequestId"`
}

// BucketOwner 返回 bucket 所属的阿里云账号 ID。
//
// 用于诊断跨账号问题：如果 bucket 的 Owner.ID 和当前 AccessKey 的
// AccountId 不一致，说明是跨账号访问 —— 此时给 RAM 用户加策略是没用的，
// 必须在**桶所属账号**上配置 Bucket Policy 授权过来。
func (c *Client) BucketOwner(ctx context.Context) (string, error) {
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
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-ch:
		if r.err != nil {
			return "", describeOSSError(r.err, c.Decision.Resolved)
		}
		return r.info.BucketInfo.Owner.ID, nil
	}
}

// CallerAccount 用当前 AccessKey 调用 STS GetCallerIdentity，返回账号信息。
//
// 为什么自己实现签名：OSS SDK 只签 OSS 请求，STS 属于另一套 RPC 接口。
// 这里按阿里云 RPC 风格的 SignatureVersion=1.0 手写，逻辑很短，
// 避免为了一个诊断功能引入整个阿里云 SDK。
func CallerAccount(ctx context.Context, accessKeyID, accessKeySecret, securityToken string) (*CallerIdentity, error) {
	params := map[string]string{
		"Action":           "GetCallerIdentity",
		"Version":          "2015-04-01",
		"Format":           "JSON",
		"AccessKeyId":      accessKeyID,
		"SignatureMethod":  "HMAC-SHA1",
		"SignatureVersion": "1.0",
		"SignatureNonce":   randomNonce(),
		"Timestamp":        time.Now().UTC().Format("2006-01-02T15:04:05Z"),
	}
	if securityToken != "" {
		params["SecurityToken"] = securityToken
	}

	canonical := canonicalQuery(params)
	stringToSign := "GET&" + percentEncode("/") + "&" + percentEncode(canonical)

	mac := hmac.New(sha1.New, []byte(accessKeySecret+"&"))
	mac.Write([]byte(stringToSign))
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	endpoint := stsEndpoint + "/?Signature=" + percentEncode(signature) + "&" + canonical

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 STS 失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("STS 返回 HTTP %d: %s", resp.StatusCode, truncateStr(string(body), 300))
	}

	var out CallerIdentity
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("解析 STS 响应失败: %w（原始: %s）", err, truncateStr(string(body), 300))
	}
	if out.AccountID == "" {
		return nil, fmt.Errorf("STS 响应缺少 AccountId（原始: %s）", truncateStr(string(body), 300))
	}
	return &out, nil
}

// canonicalQuery 生成阿里云要求的规范化查询串：
// 按参数名排序，每个 k/v 都做 percentEncode，用 & 连接。
func canonicalQuery(params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, percentEncode(k)+"="+percentEncode(params[k]))
	}
	return strings.Join(parts, "&")
}

// percentEncode 是阿里云规定的编码方式：在标准 URL 编码基础上
// 把空格（+）改成 %20，并确保 * 与 ~ 的处理符合要求。
func percentEncode(s string) string {
	e := url.QueryEscape(s)
	e = strings.ReplaceAll(e, "+", "%20")
	e = strings.ReplaceAll(e, "*", "%2A")
	e = strings.ReplaceAll(e, "%7E", "~")
	return e
}

func randomNonce() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
