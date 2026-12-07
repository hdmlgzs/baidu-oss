package baidu

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// FlexInt64 兼容百度接口里 request_id 时而返回数字、时而返回字符串的情况。
//
// 这是个真实的坑：/api/quota 返回 `"request_id": 4890482559098510375`（数字），
// 而 xpan/file?method=listall 返回 `"request_id": "<REQUEST_ID>"`（字符串）。
// 直接用 int64 反序列化会在字符串场景下整体失败。
type FlexInt64 int64

// UnmarshalJSON 接受数字或字符串两种形式。
func (f *FlexInt64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		// 解析不出来不应该让整个响应失败，记 0 即可
		*f = 0
		return nil
	}
	*f = FlexInt64(n)
	return nil
}

// MarshalJSON 输出为数字。
func (f FlexInt64) MarshalJSON() ([]byte, error) {
	return []byte(strconv.FormatInt(int64(f), 10)), nil
}

// Int64 返回数值。
func (f FlexInt64) Int64() int64 { return int64(f) }

// String 返回十进制字符串。
func (f FlexInt64) String() string {
	if int64(f) == 0 {
		return ""
	}
	return strconv.FormatInt(int64(f), 10)
}

// FileEntry 是网盘文件/目录的元信息。
//
// 字段名严格对应百度 xpan 接口返回的 JSON key。
// 注意不同接口用的名字不一样：
//   - method=list / listall 返回 `server_filename`
//   - method=filemetas(fsids) 返回 `filename`
//
// 两个都收，再用 FileName() 统一读取。
type FileEntry struct {
	// FSID 云端唯一 ID，文档注明"永不变化"，是续传与增量的可靠锚点。
	FSID int64  `json:"fs_id"`
	Path string `json:"path"`
	// ServerFilename / Filename 见上文说明。
	ServerFilename string `json:"server_filename"`
	Filename       string `json:"filename"`
	Size           int64  `json:"size"`
	IsDir          int    `json:"isdir"`
	// Category 文件分类：1视频 2音频 3图片 4文档 5应用 6其他 7种子
	Category     int    `json:"category"`
	RealCategory string `json:"real_category"`
	// MD5 是百度返回的"云端哈希"。
	//
	// ⚠️ 官方 FAQ 明确说明：接口返回的 md5 与实际下载文件重算的 md5 可能
	// 不一致（分片上传的大文件是各分片 MD5 的再哈希，用于秒传）。
	// 因此本项目**只把它当作变更探测的指纹成分**，绝不用它做完整性校验；
	// 真正的完整性校验用传输过程中本地实算的 CRC64。
	MD5 string `json:"md5"`

	ServerMtime int64 `json:"server_mtime"`
	ServerCtime int64 `json:"server_ctime"`
	LocalMtime  int64 `json:"local_mtime"`
	LocalCtime  int64 `json:"local_ctime"`

	// DLink 仅在 filemetas/meta 且 dlink=1 时返回，有效期 8 小时。
	DLink string `json:"dlink"`

	// DirEmpty 仅在 web=1 或 showempty=1 时返回。
	// ⚠️ 语义与直觉相反：0 表示目录**有**内容，1 表示**没有**内容。
	DirEmpty int `json:"dir_empty"`

	OperID  FlexInt64 `json:"oper_id"`
	Privacy int       `json:"privacy"`
	Share   int       `json:"share"`
	Unlist  int       `json:"unlist"`

	// 媒体信息（needmedia=1 时返回）
	Duration int64 `json:"duration"`
	Width    int   `json:"width"`
	Height   int   `json:"height"`

	// EntryErrno 是 filemetas(target=...) 模式下每条记录自带的错误码。
	EntryErrno int `json:"errno"`
}

// FileName 返回文件名，兼容两种字段命名。
func (f FileEntry) FileName() string {
	if f.ServerFilename != "" {
		return f.ServerFilename
	}
	return f.Filename
}

// IsDirectory 判断是否为目录。
func (f FileEntry) IsDirectory() bool { return f.IsDir == 1 }

// ModifiedTime 返回修改时间，优先 server_mtime。
func (f FileEntry) ModifiedTime() time.Time {
	ts := f.ServerMtime
	if ts == 0 {
		ts = f.LocalMtime
	}
	if ts == 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

// Fingerprint 生成数据源指纹，用于判断续传会话与增量同步是否仍然有效。
//
// 用 fs_id + size + mtime + 云端 md5 组合。fs_id 永不变，size/mtime/md5
// 任一变化都意味着源文件被动过，此时续传会话必须作废。
func (f FileEntry) Fingerprint() string {
	return fmt.Sprintf("fsid=%d;size=%d;mtime=%d;md5=%s",
		f.FSID, f.Size, f.mtimeOrZero(), f.MD5)
}

// MTime 返回修改时间的 Unix 秒，优先 server_mtime。
// 导出给传输层写入 OSS 自定义元数据使用。
func (f FileEntry) MTime() int64 { return f.mtimeOrZero() }

func (f FileEntry) mtimeOrZero() int64 {
	if f.ServerMtime != 0 {
		return f.ServerMtime
	}
	return f.LocalMtime
}

// listResponse 是 method=list / listall 的响应。
//
// list 用 start+limit 偏移翻页；listall 用 cursor+has_more 游标翻页，
// 两者响应结构一致，故共用一个类型。
type listResponse struct {
	Errno     int         `json:"errno"`
	ErrMsg    string      `json:"errmsg"`
	GUIDInfo  string      `json:"guid_info"`
	List      []FileEntry `json:"list"`
	Cursor    FlexInt64   `json:"cursor"`
	HasMore   int         `json:"has_more"`
	DirEmpty  int         `json:"dir_empty"`
	RequestID FlexInt64   `json:"request_id"`
}

// metaResponse 是 filemetas / meta 类接口的响应。
//
// ⚠️ 数组字段名因接口和鉴权方式而异：
//   - xpan filemetas(fsids=...)  → "list"
//   - xpan filemetas(target=...) → "info"
//   - 网页版 /api/filemetas      → "info"
//
// 所以两个字段都收，用 Entries() 统一读取，避免为每种组合写一个结构体。
type metaResponse struct {
	Errno     int         `json:"errno"`
	ErrMsg    string      `json:"errmsg"`
	List      []FileEntry `json:"list"`
	Info      []FileEntry `json:"info"`
	RequestID FlexInt64   `json:"request_id"`
}

// Entries 返回实际承载条目的那个数组。
func (m metaResponse) Entries() []FileEntry {
	if len(m.List) > 0 {
		return m.List
	}
	return m.Info
}

// UserInfo 是 method=uinfo 返回的用户信息。
type UserInfo struct {
	Errno       int    `json:"errno"`
	ErrMsg      string `json:"errmsg"`
	BaiduName   string `json:"baidu_name"`
	NetdiskName string `json:"netdisk_name"`
	AvatarURL   string `json:"avatar_url"`
	// VipType 在 vip_version=v2 下：0 普通用户 / 1 会员 VIP / 2 超级会员 SVIP
	VipType   int       `json:"vip_type"`
	UK        int64     `json:"uk"`
	RequestID FlexInt64 `json:"request_id"`
}

// VipTypeName 返回可读的会员类型。
func (u UserInfo) VipTypeName() string {
	switch u.VipType {
	case 0:
		return "普通用户"
	case 1:
		return "会员(VIP)"
	case 2:
		return "超级会员(SVIP)"
	default:
		return fmt.Sprintf("未知(%d)", u.VipType)
	}
}

// IsSVIP 判断是否为超级会员。
//
// 这一点对下载速度是决定性的：官方 FAQ 明确"下载速度与用户身份有关且与
// 网盘全端保持一致，会员/超级会员可以享受更快的下载速度"。社区实测非会员
// 经开放平台 dlink 下载常被限在几十~几百 KB/s，且多线程无法突破（限速按
// 账号而非按连接）。
func (u UserInfo) IsSVIP() bool { return u.VipType == 2 }

// Quota 是网盘容量信息，来自 GET /api/quota。
type Quota struct {
	Errno  int    `json:"errno"`
	ErrMsg string `json:"errmsg"`
	Total  int64  `json:"total"`
	Used   int64  `json:"used"`
	// Free 文档定义为"免费容量"，不总等于 total-used。
	Free int64 `json:"free"`
	// Expire 表示 7 天内是否有容量到期（注意字段名是 expire，不是 expired）。
	Expire    bool      `json:"expire"`
	RequestID FlexInt64 `json:"request_id"`
}

// genericResponse 用于只关心 errno 的接口。
type genericResponse struct {
	Errno     int       `json:"errno"`
	ErrMsg    string    `json:"errmsg"`
	ShowMsg   string    `json:"show_msg"`
	RequestID FlexInt64 `json:"request_id"`
}

// downloadErrorBody 是下载失败时返回的 JSON 体。
//
// ⚠️ 百度存在**两种字段命名**，必须都认：
//
//	xpan 风格:   {"errno":31360,"show_msg":"download link expired","request_id":123}
//	下载网关风格: {"error_code":31360,"error_msg":"expire ..."}
//
// 只认 errno 会漏掉后者。而漏掉的后果不是报错，而是把这段 JSON
// **当成文件内容写进 OSS** —— 静默的数据损坏，比直接失败危险得多。
type downloadErrorBody struct {
	Errno     int       `json:"errno"`
	ErrorCode int       `json:"error_code"`
	ShowMsg   string    `json:"show_msg"`
	ErrMsg    string    `json:"errmsg"`
	ErrorMsg  string    `json:"error_msg"`
	RequestID FlexInt64 `json:"request_id"`
}

// Code 返回有效的错误码（两种字段取非零者）。
func (d downloadErrorBody) Code() int {
	if d.Errno != 0 {
		return d.Errno
	}
	return d.ErrorCode
}

// Message 返回可读的错误描述。
func (d downloadErrorBody) Message() string {
	return firstNonEmpty(d.ShowMsg, d.ErrMsg, d.ErrorMsg)
}

var _ = json.Marshal // 保留 encoding/json 依赖引用
