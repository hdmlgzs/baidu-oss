package ossx

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"hash/crc64"
	"strconv"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

// SelfTest 在目标 bucket 上做一次完整的分片上传往返，验证写路径真的可用。
//
// 为什么需要它：TransferAccelerate / IsBucketExist 这类只读探活无法证明
// 分片上传（InitiateMultipartUpload / UploadPart / CompleteMultipartUpload /
// AbortMultipartUpload）的权限是否齐备。而这些恰恰是传输主流程必需的。
// 很多 RAM 策略只给了 oss:PutObject，缺 oss:AbortMultipartUpload，
// 结果就是任务失败后碎片既清不掉、也删不了，持续计费。
//
// 它会写入一个临时对象并立即删除，正常情况不会留下任何痕迹。
func (c *Client) SelfTest(ctx context.Context, keyPrefix string) error {
	if keyPrefix == "" {
		keyPrefix = "baidu-oss-selftest"
	}
	key := fmt.Sprintf("%s/%d.bin", keyPrefix, time.Now().UnixNano())

	// 用 200KB 触发真正的分片路径（OSS 分片下限 100KB）
	payload := make([]byte, 200*1024)
	if _, err := rand.Read(payload); err != nil {
		return err
	}
	wantCRC := crc64.Checksum(payload, crc64.MakeTable(crc64.ECMA))

	// 1. 初始化分片上传
	imur, err := c.Bucket.InitiateMultipartUpload(key)
	if err != nil {
		if isAccessDenied(err) {
			return fmt.Errorf("InitiateMultipartUpload 被拒绝：当前 AccessKey 对该 bucket 没有写权限。\n"+
				"    所需 RAM 策略（把 <bucket> 换成实际桶名，并确认该桶属于此 AK 所在的阿里云账号）：\n"+
				"%s\n"+
				"    原始错误: %w", requiredPolicy(c.BucketName), err)
		}
		return fmt.Errorf("InitiateMultipartUpload 失败: %w", err)
	}

	// 失败时一定要 Abort，否则会留下计费的碎片
	completed := false
	defer func() {
		if !completed {
			if aerr := c.Bucket.AbortMultipartUpload(imur); aerr == nil {
				fmt.Printf("  · 已清理自检产生的分片碎片: %s\n", key)
			}
			_ = c.Bucket.DeleteObject(key)
		}
	}()

	// 2. 上传分片
	part, err := c.Bucket.UploadPart(imur, bytes.NewReader(payload), int64(len(payload)), 1)
	if err != nil {
		return fmt.Errorf("UploadPart 失败（需要 oss:PutObject）: %w", err)
	}

	// 3. 合并分片
	res, err := c.Bucket.CompleteMultipartUpload(imur, []oss.UploadPart{part})
	if err != nil {
		return fmt.Errorf("CompleteMultipartUpload 失败: %w", err)
	}
	completed = true

	// 4. 回读元信息，校验大小与 CRC64
	info, herr := c.Head(ctx, key)
	if herr != nil {
		return fmt.Errorf("HeadObject 失败（需要 oss:GetObject）: %w", herr)
	}
	if info != nil {
		if info.Size != int64(len(payload)) {
			return fmt.Errorf("自检对象大小不符：期望 %d，实际 %d", len(payload), info.Size)
		}
		if info.CRC64 != "" {
			if want := strconv.FormatUint(wantCRC, 10); info.CRC64 != want {
				return fmt.Errorf("自检 CRC64 不符：本地=%s OSS=%s", want, info.CRC64)
			}
		}
	}

	// 5. 清理
	if err := c.Bucket.DeleteObject(key); err != nil {
		return fmt.Errorf("DeleteObject 失败（需要 oss:DeleteObject），"+
			"自检对象 %s 可能残留，请手动删除: %w", key, err)
	}

	_ = res
	return nil
}

// isAccessDenied 判断错误是否为权限不足。
func isAccessDenied(err error) bool {
	var se oss.ServiceError
	if errors.As(err, &se) {
		return se.StatusCode == 403 || se.Code == "AccessDenied"
	}
	return strings.Contains(err.Error(), "AccessDenied")
}

// requiredPolicy 返回本工具所需的完整 RAM 策略，便于用户直接复制。
func requiredPolicy(bucket string) string {
	return fmt.Sprintf(`    {
      "Version": "1",
      "Statement": [{
        "Effect": "Allow",
        "Action": [
          "oss:PutObject",
          "oss:GetObject",
          "oss:DeleteObject",
          "oss:AbortMultipartUpload",
          "oss:ListParts",
          "oss:ListMultipartUploads",
          "oss:GetBucketInfo"
        ],
        "Resource": [
          "acs:oss:*:*:%s",
          "acs:oss:*:*:%s/*"
        ]
      }]
    }`, bucket, bucket)
}
