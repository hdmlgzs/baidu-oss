package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
)

// parseHumanDuration 解析人类友好的时长字符串。
//
// 在 time.ParseDuration 的基础上额外支持 d（天）与 w（周）—— Go 原生
// 解析器不认这两个单位，但对"清理 7 天前的碎片""同步近 7 天变更"这类
// 场景，写 7d 远比 168h 自然，也不容易算错。
func parseHumanDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0, nil
	}

	// 拆出数字与单位，逐段累加，支持 "1w2d3h" 这种混合写法
	var (
		total    time.Duration
		rest     = s
		segments int
	)
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == '.') {
			i++
		}
		if i == 0 {
			// 没有数字前缀，整体交给 time.ParseDuration（可能是 "1h30m" 这种原生写法）
			d, err := time.ParseDuration(rest)
			if err != nil {
				return 0, fmt.Errorf("无法解析时长 %q（示例: 24h / 7d / 2w / 30m / 1w2d）", s)
			}
			return total + d, nil
		}
		numStr := rest[:i]
		rest = rest[i:]

		j := 0
		for j < len(rest) && !(rest[j] >= '0' && rest[j] <= '9') {
			j++
		}
		unit := rest[:j]
		rest = rest[j:]

		n, err := strconv.ParseFloat(numStr, 64)
		if err != nil {
			return 0, fmt.Errorf("无法解析时长 %q 中的数字 %q", s, numStr)
		}
		// 无单位的裸数字只允许单独出现（"30" → 30s）。
		// 像 "1d2" 这种尾巴上多一个数字的，几乎必然是输入错误，
		// 静默当成 24h2s 会把"清理 7 天前的碎片"变成完全不同的行为。
		if unit == "" && segments > 0 {
			return 0, fmt.Errorf("无法解析时长 %q：单位缺失（示例: 24h / 7d / 1w2d）", s)
		}
		mult, ok := unitMultipliers[unit]
		if !ok {
			return 0, fmt.Errorf("未知的时长单位 %q（支持 s/m/h/d/w）", unit)
		}
		total += time.Duration(n * float64(mult))
		segments++
	}
	return total, nil
}

var unitMultipliers = map[string]time.Duration{
	"":   time.Second, // 裸数字按秒解释，与配置文件保持一致
	"s":  time.Second,
	"m":  time.Minute,
	"h":  time.Hour,
	"d":  24 * time.Hour,
	"w":  7 * 24 * time.Hour,
	"ms": time.Millisecond,
}

// durationValue 让 pflag 接受带 d/w 单位的时长。
type durationValue struct{ target *time.Duration }

func (v durationValue) String() string {
	if v.target == nil {
		return ""
	}
	return v.target.String()
}

func (v durationValue) Set(s string) error {
	d, err := parseHumanDuration(s)
	if err != nil {
		return err
	}
	*v.target = d
	return nil
}

func (v durationValue) Type() string { return "duration" }

// durationFlag 注册一个支持 d/w 单位的时长 flag。
func durationFlag(fs *pflag.FlagSet, p *time.Duration, name, usage string) {
	fs.Var(durationValue{target: p}, name, usage)
}
