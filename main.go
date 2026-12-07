// baidu-oss 把百度网盘的文件通过 ECS 内网直传阿里云 OSS。
//
// 数据路径：百度网盘 ──公网下行──▶ ECS 内存分片 ──OSS 内网上行──▶ OSS Bucket
// 全程不落地，上传侧走内网 endpoint 因而不产生公网流量费。
package main

import (
	"os"

	"github.com/hdmlgzs/baidu-oss/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		os.Exit(1)
	}
}
