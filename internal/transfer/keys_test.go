package transfer

import (
	"strings"
	"testing"
)

func TestNormalizeNetdiskPath(t *testing.T) {
	cases := map[string]string{
		"":                 "/",
		"/":                "/",
		"//":               "/",
		"/a/b":             "/a/b",
		"/a/b/":            "/a/b",
		"a/b":              "/a/b",
		`a\b`:              "/a/b",
		"/a//b":            "/a/b",
		"/a/./b":           "/a/b",
		"/a/b/../c":        "/a/c",
		"  /a/b  ":         "/a/b",
		"/apps/我的应用/data":  "/apps/我的应用/data",
		"/apps/我的应用/data/": "/apps/我的应用/data",
	}
	for in, want := range cases {
		if got := NormalizeNetdiskPath(in); got != want {
			t.Errorf("NormalizeNetdiskPath(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestRelativePath(t *testing.T) {
	cases := []struct {
		dir, path, want string
		wantErr         bool
	}{
		{"/a/b", "/a/b/c/d.txt", "c/d.txt", false},
		{"/a/b", "/a/b/c.txt", "c.txt", false},
		{"/a/b", "/a/b", "b", false}, // 目录自身 → 取其 basename
		{"/", "/x/y.txt", "x/y.txt", false},
		{"/", "/x.txt", "x.txt", false},
		{"/apps/App", "/apps/App/v/2026/a.zip", "v/2026/a.zip", false},
		{"/apps/App", "/apps/App2/a.zip", "", true}, // 前缀相似但不是子路径
		{"/a/b", "/x/y", "", true},                  // 完全无关
		{"/apps/App/data", "/apps/App/data", "data", false},
	}
	for _, c := range cases {
		got, err := RelativePath(c.dir, c.path)
		if c.wantErr {
			if err == nil {
				t.Errorf("RelativePath(%q, %q) 应当报错，实际返回 %q", c.dir, c.path, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("RelativePath(%q, %q) 意外报错: %v", c.dir, c.path, err)
			continue
		}
		if got != c.want {
			t.Errorf("RelativePath(%q, %q) = %q, 期望 %q", c.dir, c.path, got, c.want)
		}
	}
}

// 关键回归：/apps/App 与 /apps/App2 有共同前缀，不能用简单 HasPrefix 判断。
func TestRelativePath_PrefixLookalike(t *testing.T) {
	if _, err := RelativePath("/apps/App", "/apps/App2/file.txt"); err == nil {
		t.Error("/apps/App2/file.txt 不在 /apps/App 之下，必须报错而不是算出错误的相对路径")
	}
}

func TestParseDest(t *testing.T) {
	cases := []struct {
		in      string
		bucket  string
		key     string
		wantErr bool
	}{
		{"oss://my-bucket/backup/2026/", "my-bucket", "backup/2026/", false},
		{"oss://my-bucket/", "my-bucket", "", false},
		{"oss://my-bucket", "my-bucket", "", false},
		{"oss://my-bucket/a/b/c.zip", "my-bucket", "a/b/c.zip", false},
		{"my-bucket/prefix/", "my-bucket", "prefix/", false}, // 允许省略 oss://
		{"my-bucket", "my-bucket", "", false},
		{"", "", "", true},
		{"oss:///no-bucket", "", "", true},
		{"https://bucket.oss-cn-hangzhou.aliyuncs.com/x", "", "", true}, // 不接受 HTTP URL
	}
	for _, c := range cases {
		b, k, err := ParseDest(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseDest(%q) 应当报错，实际得到 bucket=%q key=%q", c.in, b, k)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseDest(%q) 意外报错: %v", c.in, err)
			continue
		}
		if b != c.bucket || k != c.key {
			t.Errorf("ParseDest(%q) = (%q, %q), 期望 (%q, %q)", c.in, b, k, c.bucket, c.key)
		}
	}
}

func TestClassifyDest(t *testing.T) {
	cases := []struct {
		key       string
		recursive bool
		want      DestMode
	}{
		{"backup/", false, DestAsPrefix},
		{"backup/", true, DestAsPrefix},
		{"", false, DestAsPrefix},
		{"", true, DestAsPrefix},
		{"backup/a.zip", false, DestAsKey},   // 单文件 + 无尾斜杠 = 重命名
		{"backup/a.zip", true, DestAsPrefix}, // 递归时永远是前缀
		{"backup", false, DestAsKey},
	}
	for _, c := range cases {
		if got := ClassifyDest(c.key, c.recursive); got != c.want {
			t.Errorf("ClassifyDest(%q, recursive=%v) = %v, 期望 %v", c.key, c.recursive, got, c.want)
		}
	}
}

func TestBuildObjectKey(t *testing.T) {
	cases := []struct {
		name         string
		globalPrefix string
		prefix       string
		rel          string
		mode         DestMode
		baseName     string
		want         string
	}{
		{"目录前缀 + 相对路径", "", "backup/", "v1/a.zip", DestAsPrefix, "a.zip", "backup/v1/a.zip"},
		{"单文件重命名", "", "backup/b.zip", "", DestAsKey, "a.zip", "backup/b.zip"},
		{"空前缀", "", "", "a.zip", DestAsPrefix, "a.zip", "a.zip"},
		{"空前缀 + Key 模式回退到文件名", "", "", "", DestAsKey, "a.zip", "a.zip"},
		{"全局前缀", "team-a", "backup/", "v1/a.zip", DestAsPrefix, "a.zip", "team-a/backup/v1/a.zip"},
		{"全局前缀带斜杠会被规整", "/team-a/", "/backup/", "/v1/a.zip", DestAsPrefix, "a.zip", "team-a/backup/v1/a.zip"},
		{"中文路径", "", "备份/", "2026/文件.zip", DestAsPrefix, "文件.zip", "备份/2026/文件.zip"},
		{"空格保留", "", "my backup/", "a file.zip", DestAsPrefix, "a file.zip", "my backup/a file.zip"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := BuildObjectKey(c.globalPrefix, c.prefix, c.rel, c.mode, c.baseName)
			if err != nil {
				t.Fatalf("意外报错: %v", err)
			}
			if got != c.want {
				t.Errorf("BuildObjectKey(...) = %q, 期望 %q", got, c.want)
			}
		})
	}
}

func TestSanitizeKey(t *testing.T) {
	cases := map[string]string{
		"/leading/slash": "leading/slash",
		"a//b":           "a/b",
		"a///b":          "a/b",
		"trailing/":      "trailing",
		`back\slash`:     "back/slash",
		"with\x00null":   "withnull",
		"with\nnewline":  "withnewline",
		"  spaced  ":     "spaced",
		"正常中文/文件.zip":    "正常中文/文件.zip",
	}
	for in, want := range cases {
		if got := SanitizeKey(in); got != want {
			t.Errorf("SanitizeKey(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestValidateKey(t *testing.T) {
	if err := ValidateKey(""); err == nil {
		t.Error("空键应当报错")
	}
	if err := ValidateKey("/leading"); err == nil {
		t.Error("以 / 开头的键应当报错（OSS 硬性约束）")
	}
	if err := ValidateKey(strings.Repeat("a", MaxObjectKeyBytes+1)); err == nil {
		t.Error("超长键应当报错")
	}
	if err := ValidateKey(string([]byte{0xff, 0xfe, 0xfd})); err == nil {
		t.Error("非法 UTF-8 应当报错")
	}
	if err := ValidateKey("backup/2026/文件.zip"); err != nil {
		t.Errorf("合法的中文键不应报错: %v", err)
	}
	if err := ValidateKey(strings.Repeat("a", MaxObjectKeyBytes)); err != nil {
		t.Errorf("刚好 1023 字节应当合法: %v", err)
	}
}

func TestMatchAny(t *testing.T) {
	cases := []struct {
		patterns []string
		rel      string
		base     string
		want     bool
	}{
		{[]string{"*.mp4"}, "v/a.mp4", "a.mp4", true}, // 匹配文件名
		{[]string{"*.mp4"}, "v/a.txt", "a.txt", false},
		{[]string{"cache/*"}, "cache/x.tmp", "x.tmp", true}, // 匹配相对路径
		{[]string{"cache/*"}, "data/x.tmp", "x.tmp", false},
		{[]string{"*.tmp", "*.bak"}, "a.bak", "a.bak", true},
		{nil, "a.txt", "a.txt", false},
		{[]string{""}, "a.txt", "a.txt", false}, // 空模式不应匹配一切
	}
	for _, c := range cases {
		if got := MatchAny(c.patterns, c.rel, c.base); got != c.want {
			t.Errorf("MatchAny(%v, %q, %q) = %v, 期望 %v", c.patterns, c.rel, c.base, got, c.want)
		}
	}
}

// 回归：排除规则必须大小写不敏感。
//
// 实测事故：--exclude "*.mp4" 匹配不到 .MP4/.MOV 大写扩展名，
// 一批"已排除"的视频照样被传输。网盘文件的大小写完全不受控。
func TestMatchAny_CaseInsensitive(t *testing.T) {
	cases := []struct {
		patterns []string
		rel      string
		base     string
		want     bool
	}{
		{[]string{"*.mp4"}, "v/Lesson 01 (Part 2).MP4", "Lesson 01 (Part 2).MP4", true},
		{[]string{"*.mov"}, "v/CLIP0001.MOV", "CLIP0001.MOV", true},
		{[]string{"*.mp4"}, "v/a.Mp4", "a.Mp4", true},
		{[]string{"*.MP4"}, "v/a.mp4", "a.mp4", true}, // 反向也要成立
		{[]string{"cache/*"}, "Cache/X.tmp", "X.tmp", true},
		{[]string{"*.mp4"}, "v/a.mp4.bak", "a.mp4.bak", false}, // 不能过度匹配
	}
	for _, c := range cases {
		if got := MatchAny(c.patterns, c.rel, c.base); got != c.want {
			t.Errorf("MatchAny(%v, %q) = %v, 期望 %v", c.patterns, c.base, got, c.want)
		}
	}
}
