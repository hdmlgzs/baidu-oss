package transfer

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// OSS 对象键约束：UTF-8 编码，1~1023 字节，不能以 "/" 或 "\" 开头。
const MaxObjectKeyBytes = 1023

// NormalizeNetdiskPath 规范化网盘路径。
func NormalizeNetdiskPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	p = strings.ReplaceAll(p, `\`, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = path.Clean(p)
	if p == "" || p == "." {
		return "/"
	}
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	if p == "" {
		return "/"
	}
	return p
}

// RelativePath 计算 p 相对于 dir 的路径。
//
//	dir=/a/b, p=/a/b/c/d.txt  ->  c/d.txt
//	dir=/a/b, p=/a/b          ->  b        （目录自身，取其 basename）
//	dir=/,    p=/x/y.txt      ->  x/y.txt
func RelativePath(dir, p string) (string, error) {
	dir = NormalizeNetdiskPath(dir)
	p = NormalizeNetdiskPath(p)

	if dir == "/" {
		return strings.TrimPrefix(p, "/"), nil
	}
	if p == dir {
		return path.Base(dir), nil
	}
	if !strings.HasPrefix(p, dir+"/") {
		return "", fmt.Errorf("路径 %s 不在目录 %s 之下", p, dir)
	}
	rel := strings.TrimPrefix(p, dir+"/")
	if rel == "" {
		return path.Base(dir), nil
	}
	return rel, nil
}

// DestMode 描述目标写法决定了对象键如何生成。
type DestMode int

const (
	// DestAsPrefix 目标是"目录"：把源文件名/相对路径拼在后面。
	DestAsPrefix DestMode = iota
	// DestAsKey 目标是"完整对象键"：用于单文件重命名。
	DestAsKey
)

// ParseDest 解析 oss://bucket/key 形式的目标地址。
//
// 返回 bucket 与 key 前缀。允许省略 oss:// 前缀（此时 bucket 取配置值，
// 整个字符串当作 key 前缀），方便 `--bucket` 已配置时少写一点。
func ParseDest(dest string) (bucket, key string, err error) {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return "", "", fmt.Errorf("目标地址不能为空")
	}
	rest := dest
	switch {
	case strings.HasPrefix(rest, "oss://"):
		rest = strings.TrimPrefix(rest, "oss://")
	case strings.HasPrefix(rest, "https://"), strings.HasPrefix(rest, "http://"):
		return "", "", fmt.Errorf("请使用 oss://bucket/prefix 形式，而不是 HTTP URL: %s", dest)
	}

	if i := strings.Index(rest, "/"); i >= 0 {
		bucket, key = rest[:i], rest[i+1:]
	} else {
		bucket, key = rest, ""
	}
	if bucket == "" {
		return "", "", fmt.Errorf("目标地址缺少 bucket: %s", dest)
	}
	return bucket, key, nil
}

// ClassifyDest 判断目标应被当作前缀还是完整对象键。
//
// 规则与 ossutil / aws s3 cp 一致：
//   - 以 "/" 结尾  -> 前缀（目录）
//   - 递归模式     -> 前缀
//   - 空前缀       -> 前缀
//   - 其它单文件   -> 完整对象键（相当于重命名）
func ClassifyDest(key string, recursive bool) DestMode {
	if recursive {
		return DestAsPrefix
	}
	if key == "" {
		return DestAsPrefix
	}
	if strings.HasSuffix(key, "/") {
		return DestAsPrefix
	}
	return DestAsKey
}

// BuildObjectKey 生成最终的 OSS 对象键。
//
//	prefix     目标前缀（来自 oss://bucket/xxx）
//	globalPre  配置里的 oss.prefix，会拼在最前面
//	rel        源文件相对于源目录的路径
//	mode       前缀模式 or 完整键模式
//	baseName   源文件名（完整键模式下用来决定是否需要补文件名）
func BuildObjectKey(globalPrefix, prefix, rel string, mode DestMode, baseName string) (string, error) {
	var parts []string

	if globalPrefix != "" {
		parts = append(parts, strings.Trim(globalPrefix, "/"))
	}

	switch mode {
	case DestAsKey:
		// prefix 本身就是完整对象键
		if prefix != "" {
			parts = append(parts, strings.TrimPrefix(prefix, "/"))
		} else {
			parts = append(parts, baseName)
		}
	default:
		if prefix != "" {
			parts = append(parts, strings.Trim(prefix, "/"))
		}
		if rel != "" {
			parts = append(parts, strings.TrimPrefix(rel, "/"))
		} else {
			parts = append(parts, baseName)
		}
	}

	key := strings.Join(parts, "/")
	key = SanitizeKey(key)
	if key == "" {
		return "", fmt.Errorf("无法生成有效的对象键（prefix=%q rel=%q）", prefix, rel)
	}
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	return key, nil
}

// SanitizeKey 清理对象键：去掉开头的 /、控制字符，压缩重复斜杠。
func SanitizeKey(key string) string {
	key = strings.ReplaceAll(key, "\\", "/")

	// 去掉控制字符与首尾空白
	var b strings.Builder
	b.Grow(len(key))
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	key = b.String()

	// 压缩重复斜杠，但不破坏 // 之外有意义的结构（OSS 键里连续斜杠会产生"空目录名"）
	for strings.Contains(key, "//") {
		key = strings.ReplaceAll(key, "//", "/")
	}
	key = strings.TrimPrefix(key, "/")
	key = strings.TrimSuffix(key, "/")
	return strings.TrimSpace(key)
}

// ValidateKey 校验对象键是否满足 OSS 的硬性约束。
func ValidateKey(key string) error {
	if key == "" {
		return fmt.Errorf("对象键不能为空")
	}
	if strings.HasPrefix(key, "/") || strings.HasPrefix(key, `\`) {
		return fmt.Errorf("对象键不能以 / 或 \\ 开头: %s", key)
	}
	if n := len(key); n > MaxObjectKeyBytes {
		return fmt.Errorf("对象键过长（%d 字节 > %d）: %s", n, MaxObjectKeyBytes, ellipsis(key, 80))
	}
	if !utf8.ValidString(key) {
		return fmt.Errorf("对象键不是合法的 UTF-8 字符串")
	}
	return nil
}

func ellipsis(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// MatchAny 判断路径是否命中任一 glob 模式。
// 同时对"相对路径"和"文件名"做匹配，这样 `--exclude "*.tmp"` 与
// `--exclude "cache/*"` 都能按直觉工作。
func MatchAny(patterns []string, relPath, baseName string) bool {
	// ⚠️ 匹配必须**大小写不敏感**。
	//
	// 实测踩过：排除规则 *.mp4 匹配不到 CLIP0001.MOV、LESSON01.MP4 这类
	// 大写扩展名，导致一批"已排除"的视频照样被传输。
	// 网盘文件的大小写完全不受控（Windows 工具导出常见全大写），
	// 对扩展名过滤而言大小写敏感没有任何合理场景。
	relPath = strings.ToLower(relPath)
	baseName = strings.ToLower(baseName)
	for _, p := range patterns {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if ok, _ := path.Match(p, relPath); ok {
			return true
		}
		if ok, _ := path.Match(p, baseName); ok {
			return true
		}
		// 支持 "**/" 形式的任意层级前缀匹配
		if strings.Contains(p, "/") {
			if ok, _ := path.Match(p, path.Base(relPath)); ok {
				return true
			}
		}
	}
	return false
}
