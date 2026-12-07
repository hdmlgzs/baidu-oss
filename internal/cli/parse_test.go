package cli

import (
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", 0},
		{"0", 0},
		{"1024", 1024},
		{"1K", 1024},
		{"1KB", 1024},
		{"1k", 1024},
		{"10MB", 10 * 1024 * 1024},
		{"10mb", 10 * 1024 * 1024},
		{"1.5G", int64(1.5 * 1024 * 1024 * 1024)},
		{"2GB", 2 * 1024 * 1024 * 1024},
		{"1T", 1024 * 1024 * 1024 * 1024},
		{"500 M", 500 * 1024 * 1024},
		{"  10MB  ", 10 * 1024 * 1024},
	}
	for _, c := range cases {
		got, err := parseSize(c.in)
		if err != nil {
			t.Errorf("parseSize(%q) 意外报错: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("parseSize(%q) = %d, 期望 %d", c.in, got, c.want)
		}
	}
}

func TestParseSize_Errors(t *testing.T) {
	for _, in := range []string{"abc", "MB", "10XB", "1.2.3MB"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) 应当报错", in)
		}
	}
}

func TestParseSince(t *testing.T) {
	now := time.Now()

	cases := []struct {
		in     string
		zero   bool
		approx time.Duration
	}{
		{"", true, 0},
		{"0", true, 0},
		{"24h", false, 24 * time.Hour},
		{"7d", false, 7 * 24 * time.Hour},
		{"1.5d", false, 36 * time.Hour},
		{"30m", false, 30 * time.Minute},
		{"90s", false, 90 * time.Second},
	}
	for _, c := range cases {
		got, err := parseSince(c.in)
		if err != nil {
			t.Errorf("parseSince(%q) 意外报错: %v", c.in, err)
			continue
		}
		if c.zero {
			if got != 0 {
				t.Errorf("parseSince(%q) 应为 0（不过滤），实际 %d", c.in, got)
			}
			continue
		}
		want := now.Add(-c.approx).Unix()
		// 允许几秒误差
		if diff := got - want; diff < -5 || diff > 5 {
			t.Errorf("parseSince(%q) = %d, 期望约 %d（差 %ds）", c.in, got, want, diff)
		}
	}
}

func TestParseSince_Errors(t *testing.T) {
	for _, in := range []string{"abc", "-24h", "0h", "yesterday"} {
		if _, err := parseSince(in); err == nil {
			t.Errorf("parseSince(%q) 应当报错", in)
		}
	}
}

// 用户经常直接粘贴整段回调 URL，得能从中把 code 抠出来。
func TestExtractCode(t *testing.T) {
	cases := map[string]string{
		"abc123":     "abc123",
		"  abc123  ": "abc123",
		"http://openapi.baidu.com/oauth/2.0/login_success?code=abc123":                  "abc123",
		"http://openapi.baidu.com/oauth/2.0/login_success?code=abc123&session_secret=x": "abc123",
		"https://x/cb?state=s1&code=abc123":                                             "abc123",
		"":                                                                              "",
	}
	for in, want := range cases {
		if got := extractCode(in); got != want {
			t.Errorf("extractCode(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

// 密钥展示必须打码 —— 体检输出会被贴进工单和群里。
func TestMaskSecret(t *testing.T) {
	cases := map[string]string{
		"":                 "***",
		"abc":              "***",
		"abcdef":           "***",
		"abcdefg":          "abc...efg",
		"ABCDEFGHIJKLMNOP": "ABC...NOP",
	}
	for in, want := range cases {
		if got := maskSecret(in); got != want {
			t.Errorf("maskSecret(%q) = %q, 期望 %q", in, got, want)
		}
	}
	if got := maskSecret("SUPERSECRETKEY123"); got == "SUPERSECRETKEY123" {
		t.Error("不应原样返回密钥")
	}
}

func TestTruncHelpers(t *testing.T) {
	long := "a-very-long-object-key-" + string(make([]byte, 0)) + "padding-padding-padding-padding-padding-padding"
	if got := truncKey(long); len(got) > 64 {
		t.Errorf("truncKey 应截断到 64 字符以内，实际 %d", len(got))
	}
	if got := truncKey("short"); got != "short" {
		t.Errorf("短键不应被改动: %q", got)
	}
	if got := truncID("0123456789ABCDEFGHIJ"); got != "0123456789AB" {
		t.Errorf("truncID = %q", got)
	}
	if got := truncID("short"); got != "short" {
		t.Errorf("短 ID 不应被改动: %q", got)
	}
}

// 时长解析：Go 原生不认 d/w，但"清理 7 天前的碎片"这类场景写 7d 更自然。
func TestParseHumanDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"":        0,
		"30s":     30 * time.Second,
		"30":      30 * time.Second, // 裸数字按秒
		"90m":     90 * time.Minute,
		"24h":     24 * time.Hour,
		"7d":      7 * 24 * time.Hour,
		"1.5d":    36 * time.Hour,
		"2w":      14 * 24 * time.Hour,
		"1h30m":   90 * time.Minute,
		"1w2d3h":  (7+2)*24*time.Hour + 3*time.Hour,
		"500ms":   500 * time.Millisecond,
		"  48H  ": 48 * time.Hour,
		"168h":    7 * 24 * time.Hour, // 与 7d 等价
	}
	for in, want := range cases {
		got, err := parseHumanDuration(in)
		if err != nil {
			t.Errorf("parseHumanDuration(%q) 报错: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("parseHumanDuration(%q) = %v, 期望 %v", in, got, want)
		}
	}
}

func TestParseHumanDuration_Errors(t *testing.T) {
	for _, in := range []string{"abc", "7x", "d", "1d2", "--5h"} {
		if _, err := parseHumanDuration(in); err == nil {
			t.Errorf("parseHumanDuration(%q) 应当报错", in)
		}
	}
}

// --since 与 --older-than 共用解析器，都要支持 d/w。
func TestParseSince_SupportsDaysAndWeeks(t *testing.T) {
	now := time.Now()
	for in, want := range map[string]time.Duration{
		"7d":  7 * 24 * time.Hour,
		"2w":  14 * 24 * time.Hour,
		"36h": 36 * time.Hour,
	} {
		got, err := parseSince(in)
		if err != nil {
			t.Fatalf("parseSince(%q) 报错: %v", in, err)
		}
		wantTS := now.Add(-want).Unix()
		if diff := got - wantTS; diff < -5 || diff > 5 {
			t.Errorf("parseSince(%q) = %d, 期望约 %d", in, got, wantTS)
		}
	}
}
