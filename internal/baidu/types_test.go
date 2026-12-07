package baidu

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// request_id 在不同接口里时而返回数字、时而返回字符串 —— 用 int64 直接
// 反序列化会在字符串场景下整体失败，这是个真实的坑。
func TestFlexInt64_AcceptsNumberAndString(t *testing.T) {
	var n FlexInt64
	if err := json.Unmarshal([]byte(`4890482559098510375`), &n); err != nil {
		t.Fatalf("数字形式解析失败: %v", err)
	}
	if n.Int64() != 4890482559098510375 {
		t.Errorf("数字形式取值错误: %d", n.Int64())
	}

	var s FlexInt64
	if err := json.Unmarshal([]byte(`"674030589892501935"`), &s); err != nil {
		t.Fatalf("字符串形式解析失败: %v", err)
	}
	if s.Int64() != 674030589892501935 {
		t.Errorf("字符串形式取值错误: %d", s.Int64())
	}
	if s.String() != "674030589892501935" {
		t.Errorf("String() 错误: %q", s.String())
	}

	// 0 应输出空串，避免日志里出现无意义的 request_id=0
	var zero FlexInt64
	if zero.String() != "" {
		t.Errorf("0 应输出空串，实际 %q", zero.String())
	}

	// 垃圾输入不应让整条响应解析失败
	var bad FlexInt64
	if err := json.Unmarshal([]byte(`"not-a-number"`), &bad); err != nil {
		t.Errorf("非法值不应返回错误（避免整个响应失败），实际: %v", err)
	}
	if bad.Int64() != 0 {
		t.Errorf("非法值应记 0，实际 %d", bad.Int64())
	}
}

// 用文档里的真实响应片段验证反序列化，确保字段名对得上。
func TestUnmarshal_ListResponseFromDocExample(t *testing.T) {
	raw := `{
	  "errno": 0, "guid_info": "", "request_id": 1234567890,
	  "list": [
	    {"server_filename":"folder","privacy":0,"category":4,"unlist":0,
	     "fs_id":123456789012345,"dir_empty":1,"server_atime":0,"isdir":1,
	     "path":"/apps/APP/folder","size":0,
	     "server_ctime":1596078019,"server_mtime":1596078019,
	     "local_ctime":1596078019,"local_mtime":1596078019,
	     "share":0,"empty":0,"oper_id":1234567890},
	    {"server_filename":"img.jpg","privacy":0,"category":3,"unlist":0,
	     "fs_id":123456789012346,"isdir":0,
	     "path":"/apps/APP/img.jpg","size":233999,"md5":"abc123",
	     "share":0,"server_atime":0,"oper_id":1234567890}
	  ],
	  "guid": 0
	}`
	var resp listResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if resp.Errno != 0 {
		t.Errorf("errno = %d", resp.Errno)
	}
	if len(resp.List) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(resp.List))
	}

	dir, file := resp.List[0], resp.List[1]
	if !dir.IsDirectory() {
		t.Error("第一条应识别为目录")
	}
	if dir.FileName() != "folder" {
		t.Errorf("目录名 = %q", dir.FileName())
	}
	if file.IsDirectory() {
		t.Error("第二条应识别为文件")
	}
	if file.Size != 233999 {
		t.Errorf("size = %d", file.Size)
	}
	if file.FileName() != "img.jpg" {
		t.Errorf("文件名 = %q", file.FileName())
	}
	// 注意：文档示例里 server_mtime 出现在目录条目上，文件条目没带
	if !dir.ModifiedTime().Equal(time.Unix(1596078019, 0)) {
		t.Errorf("目录 mtime 解析错误: %v", dir.ModifiedTime())
	}
	if file.ModifiedTime().Equal(time.Unix(1596078019, 0)) {
		t.Log("提示：文件条目也带了相同的 mtime")
	}
	if resp.RequestID.Int64() != 1234567890 {
		t.Errorf("request_id = %d", resp.RequestID.Int64())
	}
}

// listall 的 request_id 是字符串，必须也能解析。
func TestUnmarshal_ListAllResponseWithStringRequestID(t *testing.T) {
	raw := `{
	  "cursor": 5, "errmsg": "succ", "errno": 0, "has_more": 1,
	  "list": [{"category":4,"fs_id":123456789012345,"isdir":0,
	           "local_ctime":1547097900,"local_mtime":1547097900,
	           "md5":"M","path":"/apps/APP/a.txt","server_ctime":1578310087,
	           "server_filename":"a.txt","server_mtime":1596078161,"size":1120}],
	  "request_id": "1234567890"
	}`
	var resp listResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("字符串 request_id 解析失败: %v", err)
	}
	if resp.HasMore != 1 {
		t.Error("has_more 应为 1")
	}
	if resp.Cursor.Int64() != 5 {
		t.Errorf("cursor = %d", resp.Cursor.Int64())
	}
	if resp.RequestID.String() != "1234567890" {
		t.Errorf("request_id = %q", resp.RequestID.String())
	}
	if len(resp.List) != 1 || resp.List[0].FileName() != "a.txt" {
		t.Errorf("list 解析错误: %+v", resp.List)
	}
}

// filemetas(fsids=...) 返回的文件名字段是 filename 而不是 server_filename。
func TestUnmarshal_FileMetasUsesFilenameField(t *testing.T) {
	raw := `{"errmsg":"succ","errno":0,"list":[
	  {"category":3,"dlink":"https://d.pcs.baidu.com/file/xxx?fid=1",
	   "filename":"photo.jpg","fs_id":123456789012345,"height":1379,"width":1600,
	   "isdir":0,"md5":"M","path":"/apps/APP/photo.jpg",
	   "server_ctime":1475996301,"server_mtime":1596077947,"size":642374}
	],"names":{},"request_id":"1234567890"}`

	var resp metaResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(resp.List) != 1 {
		t.Fatalf("应有 1 条，实际 %d", len(resp.List))
	}
	e := resp.List[0]
	if e.FileName() != "photo.jpg" {
		t.Errorf("FileName() 应回退到 filename 字段，实际 %q", e.FileName())
	}
	if !strings.HasPrefix(e.DLink, "https://d.pcs.baidu.com/") {
		t.Errorf("dlink 解析错误: %q", e.DLink)
	}
	if e.Size != 642374 {
		t.Errorf("size = %d", e.Size)
	}
}

// dlink 在 JSON 里可能以 \u0026 转义 &，标准反序列化必须能正确还原。
func TestDLinkUnicodeEscaping(t *testing.T) {
	raw := `{"errno":0,"list":[{"fs_id":1,"filename":"a.bin","size":10,
	  "dlink":"https://d.pcs.baidu.com/file/abc?fid=1\u0026dstime=123\u0026sign=XYZ"}]}`
	var resp metaResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	want := "https://d.pcs.baidu.com/file/abc?fid=1&dstime=123&sign=XYZ"
	if resp.List[0].DLink != want {
		t.Errorf("dlink 的 \\u0026 未正确还原:\n期望 %s\n实际 %s", want, resp.List[0].DLink)
	}
}

func TestNormalizePath(t *testing.T) {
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
		"/apps/MyApp/data": "/apps/MyApp/data",
		"  /a/b  ":         "/a/b",
	}
	for in, want := range cases {
		if got := NormalizePath(in); got != want {
			t.Errorf("NormalizePath(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

// 指纹必须在源文件变化时改变，否则续传会拿旧分片拼新文件。
func TestFingerprint_ChangesWithSource(t *testing.T) {
	base := FileEntry{FSID: 1, Size: 100, ServerMtime: 1000, MD5: "aaa"}
	changedSize := base
	changedSize.Size = 101
	changedMtime := base
	changedMtime.ServerMtime = 1001
	changedMD5 := base
	changedMD5.MD5 = "bbb"
	same := base

	if base.Fingerprint() != same.Fingerprint() {
		t.Error("相同的元信息应产生相同的指纹")
	}
	for name, e := range map[string]FileEntry{
		"size": changedSize, "mtime": changedMtime, "md5": changedMD5,
	} {
		if e.Fingerprint() == base.Fingerprint() {
			t.Errorf("%s 变化后指纹应当改变", name)
		}
	}
}

// server_mtime 缺失时应回退到 local_mtime。
func TestModifiedTime_FallbackToLocalMtime(t *testing.T) {
	e := FileEntry{LocalMtime: 1596078019}
	if e.MTime() != 1596078019 {
		t.Errorf("MTime() = %d", e.MTime())
	}
	if e.ModifiedTime().IsZero() {
		t.Error("有 local_mtime 时不应返回零值")
	}
	if (FileEntry{}).ModifiedTime().IsZero() != true {
		t.Error("完全没有时间信息时应返回零值")
	}
}

func TestQuota_ExpireField(t *testing.T) {
	// 文档里的字段名是 expire，不是 expired —— 拼错就永远读不到
	raw := `{"errno":0,"total":2205465706496,"free":1518811817586,
	        "request_id":4890482559098510375,"expire":true,"used":686653888910}`
	var q Quota
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		t.Fatal(err)
	}
	if !q.Expire {
		t.Error("expire 字段未正确解析")
	}
	if q.Total != 2205465706496 || q.Used != 686653888910 {
		t.Errorf("容量字段解析错误: %+v", q)
	}
}

func TestUserInfo_VipType(t *testing.T) {
	raw := `{"avatar_url":"https://x/a.jpg","baidu_name":"用户A",
	        "errmsg":"succ","errno":0,"netdisk_name":"nd-user",
	        "request_id":"674030589892501935","uk":208281036,"vip_type":2}`
	var u UserInfo
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		t.Fatal(err)
	}
	if u.BaiduName != "用户A" || u.NetdiskName != "nd-user" {
		t.Errorf("用户名字段解析错误: %+v", u)
	}
	if !u.IsSVIP() {
		t.Error("vip_type=2 应识别为 SVIP")
	}
	if u.VipTypeName() != "超级会员(SVIP)" {
		t.Errorf("VipTypeName() = %q", u.VipTypeName())
	}
	if (UserInfo{VipType: 0}).IsSVIP() {
		t.Error("vip_type=0 不应是 SVIP")
	}
}

// ---------------------------------------------------------------------------
// 错误码分类
// ---------------------------------------------------------------------------

func TestAPIError_Classification(t *testing.T) {
	cases := []struct {
		errno     int
		token     bool
		rate      bool
		notFound  bool
		perm      bool
		retryable bool
		revoked   bool
	}{
		{ErrnoTokenExpired, true, false, false, false, true, false},
		{ErrnoTokenInvalid, true, false, false, false, true, false},
		{ErrnoAuthFailed, true, false, false, false, true, false},
		// 20017 是用户主动撤销授权：刷新也没用，必须重新登录
		{ErrnoTokenRevoked, false, false, false, false, false, true},
		{ErrnoRateLimited, false, true, false, false, true, false},
		{ErrnoCallLimit, false, true, false, false, true, false},
		{ErrnoFileNotExist, false, false, true, false, false, false},
		// 20020 是权限/作用域问题，不是"文件不存在"
		{ErrnoPathNotAllowed, false, false, false, true, false, false},
		{ErrnoNoAPIPermission, false, false, false, true, false, false},
		{ErrnoAppNotApproved, false, false, false, true, false, false},
		{ErrnoParamInvalid, false, false, false, false, false, false},
	}
	for _, c := range cases {
		e := &APIError{Errno: c.errno}
		if e.IsTokenExpired() != c.token {
			t.Errorf("errno=%d IsTokenExpired = %v, 期望 %v", c.errno, e.IsTokenExpired(), c.token)
		}
		if e.IsRateLimited() != c.rate {
			t.Errorf("errno=%d IsRateLimited = %v", c.errno, e.IsRateLimited())
		}
		if e.IsNotFound() != c.notFound {
			t.Errorf("errno=%d IsNotFound = %v", c.errno, e.IsNotFound())
		}
		if e.IsPermissionDenied() != c.perm {
			t.Errorf("errno=%d IsPermissionDenied = %v", c.errno, e.IsPermissionDenied())
		}
		if e.IsRetryable() != c.retryable {
			t.Errorf("errno=%d IsRetryable = %v, 期望 %v", c.errno, e.IsRetryable(), c.retryable)
		}
		if e.IsTokenRevoked() != c.revoked {
			t.Errorf("errno=%d IsTokenRevoked = %v", c.errno, e.IsTokenRevoked())
		}
	}
}

// 错误信息必须带上可操作的处置建议，否则用户只能对着 errno 发懵。
func TestAPIError_MessageIncludesHint(t *testing.T) {
	e := &APIError{Errno: ErrnoPathNotAllowed}
	msg := e.Error()
	if !strings.Contains(msg, "20020") {
		t.Errorf("应包含 errno: %s", msg)
	}
	if !strings.Contains(msg, "/apps/") {
		t.Errorf("应包含 /apps/<应用名>/ 的范围提示: %s", msg)
	}

	e2 := &APIError{Errno: ErrnoTokenRevoked}
	if !strings.Contains(e2.Error(), "auth login") {
		t.Errorf("令牌被撤销时应提示重新登录: %s", e2.Error())
	}

	e3 := &APIError{Errno: ErrnoAntiLeech}
	if !strings.Contains(e3.Error(), "pan.baidu.com") {
		t.Errorf("防盗链错误应提示 UA: %s", e3.Error())
	}
}

func TestToken_Expiry(t *testing.T) {
	tok := &Token{AccessToken: "x", ExpiresIn: 3600}
	tok.finalize()
	if tok.Expired() {
		t.Error("1 小时有效期的新令牌不应被判为过期")
	}
	// 应预留安全余量，避免请求途中刚好失效
	if got := tok.Remaining(); got > 56*time.Minute || got < 50*time.Minute {
		t.Errorf("剩余有效期 %v 不在预期的 55 分钟左右（应扣除 5 分钟安全余量）", got)
	}

	expired := &Token{AccessToken: "x", ExpiresAt: time.Now().Add(-time.Hour)}
	if !expired.Expired() {
		t.Error("过期时间在过去应判为已过期")
	}
	if expired.Remaining() != 0 {
		t.Error("已过期时 Remaining 应为 0 而不是负数")
	}

	var nilTok *Token
	if !nilTok.Expired() {
		t.Error("nil 令牌应视为已过期")
	}
	if (&Token{}).Expired() != true {
		t.Error("空令牌应视为已过期")
	}
}

func TestExtractCodeEquivalentBehaviour(t *testing.T) {
	// 覆盖 sanitizeURL 不会泄漏密钥
	leaked := sanitizeURL("https://openapi.baidu.com/oauth/2.0/token?grant_type=device_token&code=SECRET&client_secret=TOPSECRET")
	if strings.Contains(leaked, "SECRET") {
		t.Errorf("日志用的 URL 不应包含明文密钥: %s", leaked)
	}
	if !strings.Contains(leaked, "REDACTED") {
		t.Errorf("密钥应被替换为 REDACTED: %s", leaked)
	}
}
