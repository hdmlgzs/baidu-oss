package ossx

import "testing"

func TestToInternal(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"oss-cn-hangzhou.aliyuncs.com", "oss-cn-hangzhou-internal.aliyuncs.com"},
		{"https://oss-cn-hangzhou.aliyuncs.com", "https://oss-cn-hangzhou-internal.aliyuncs.com"},
		{"http://oss-cn-shanghai.aliyuncs.com", "http://oss-cn-shanghai-internal.aliyuncs.com"},
		// 已经是内网地址：原样返回，不能变成 -internal-internal
		{"oss-cn-hangzhou-internal.aliyuncs.com", "oss-cn-hangzhou-internal.aliyuncs.com"},
		{"https://oss-cn-beijing-internal.aliyuncs.com", "https://oss-cn-beijing-internal.aliyuncs.com"},
		// 自定义域名 / CNAME：不是阿里云官方 endpoint，绝不能改写
		{"oss.example.com", "oss.example.com"},
		{"cdn.mycompany.cn", "cdn.mycompany.cn"},
		{"https://oss.example.com", "https://oss.example.com"},
		// 其它阿里云产品域名不应被误改
		{"ecs.aliyuncs.com", "ecs.aliyuncs.com"},
		// 金融云/政务云等带后缀的 region
		{"oss-cn-hangzhou-finance.aliyuncs.com", "oss-cn-hangzhou-finance-internal.aliyuncs.com"},
	}
	for _, c := range cases {
		if got := ToInternal(c.in); got != c.want {
			t.Errorf("ToInternal(%q)\n  期望 %q\n  实际 %q", c.in, c.want, got)
		}
	}
}

func TestRegionFromEndpoint(t *testing.T) {
	cases := map[string]string{
		"oss-cn-hangzhou.aliyuncs.com":          "cn-hangzhou",
		"oss-cn-hangzhou-internal.aliyuncs.com": "cn-hangzhou",
		"https://oss-cn-beijing.aliyuncs.com":   "cn-beijing",
		"oss-ap-southeast-1.aliyuncs.com":       "ap-southeast-1",
		"oss-accelerate.aliyuncs.com":           "accelerate",
		"oss.example.com":                       "", // 自定义域名无法解析 region
		"":                                      "",
	}
	for in, want := range cases {
		if got := regionFromEndpoint(in); got != want {
			t.Errorf("regionFromEndpoint(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

func TestIsInternal(t *testing.T) {
	if !IsInternal("oss-cn-hangzhou-internal.aliyuncs.com") {
		t.Error("应识别为内网地址")
	}
	if IsInternal("oss-cn-hangzhou.aliyuncs.com") {
		t.Error("公网地址不应被识别为内网")
	}
}

func TestIsAliyunOSSEndpoint(t *testing.T) {
	cases := map[string]bool{
		"oss-cn-hangzhou.aliyuncs.com":          true,
		"https://oss-cn-hangzhou.aliyuncs.com":  true,
		"oss-cn-hangzhou-internal.aliyuncs.com": true,
		"oss.example.com":                       false,
		"ecs.aliyuncs.com":                      false,
		"":                                      false,
	}
	for in, want := range cases {
		if got := isAliyunOSSEndpoint(in); got != want {
			t.Errorf("isAliyunOSSEndpoint(%q) = %v, 期望 %v", in, got, want)
		}
	}
}

// 内网改写必须是幂等的：反复调用不会不断追加 -internal。
func TestToInternal_Idempotent(t *testing.T) {
	ep := "oss-cn-hangzhou.aliyuncs.com"
	once := ToInternal(ep)
	twice := ToInternal(once)
	thrice := ToInternal(twice)
	if once != twice || twice != thrice {
		t.Errorf("内网改写不幂等: %q → %q → %q → %q", ep, once, twice, thrice)
	}
}

func TestStorageClass(t *testing.T) {
	cases := map[string]string{
		"":                  "Standard",
		"Standard":          "Standard",
		"standard":          "Standard",
		"IA":                "IA",
		"ia":                "IA",
		"Archive":           "Archive",
		"ColdArchive":       "ColdArchive",
		"cold_archive":      "ColdArchive",
		"DeepColdArchive":   "DeepColdArchive",
		"deep_cold_archive": "DeepColdArchive",
		"乱填的":               "Standard", // 未知值回退到 Standard，不能报错中断任务
	}
	for in, want := range cases {
		if got := string(StorageClass(in)); got != want {
			t.Errorf("StorageClass(%q) = %q, 期望 %q", in, got, want)
		}
	}
}
