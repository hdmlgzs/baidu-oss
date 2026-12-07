package baidu

import (
	"net/url"
)

// apiProfile 描述两套不同的网盘 API 方言。
//
// 百度实际上有两套并存的接口：
//
//  1. 开放平台 xpan（/rest/2.0/xpan/...）—— 用 access_token 鉴权，
//     有正式文档、有 SLA，但未过审应用限制极严（只能访问 /apps/<应用名>/、
//     10 次/小时）。
//  2. 网页版（/api/...）—— 用浏览器 Cookie(BDUSS) 鉴权，就是 pan.baidu.com
//     自己前端在调的接口。没有文档、没有 SLA、随时可能变，但**没有上述限制**。
//
// 两者的路径、参数名、分页方式、响应字段名都不一样，所以把这些差异集中
// 描述在一个结构体里，业务代码只依赖这个抽象。
type apiProfile struct {
	Name string

	// --- 列单层目录 ---
	ListPath   string
	ListMethod string // 空表示不传 method 参数（网页版就是空）
	// ListPaging 分页方式："start"（偏移量）或 "page"（页码）
	ListPaging string
	// ListDirParam 目录参数名，两套都是 "dir"
	ListDirParam string

	// --- 递归列表 ---
	// ListAllPath 为空表示该方言不支持递归接口，只能用 BFS 逐层遍历。
	ListAllPath     string
	ListAllMethod   string
	ListAllDirParam string // xpan 用 "path"

	// --- 单路径元信息 ---
	MetaPath      string
	MetaMethod    string
	MetaPathParam string

	// --- 批量元信息 + dlink ---
	MetasPath   string
	MetasMethod string
	// MetasByFSIDs 为 true 时用 fsids=[1,2]（xpan），
	// 为 false 时用 target=["/a/b"]（网页版只认路径）。
	MetasByFSIDs bool

	// --- 容量与用户 ---
	QuotaPath  string
	UserPath   string
	UserMethod string

	// ExtraQuery 是每个请求都要附加的固定参数。
	ExtraQuery url.Values
}

const (
	pagingStart = "start"
	pagingPage  = "page"
)

// OpenAPIProfile 返回官方开放平台（xpan）的接口描述。
func OpenAPIProfile() apiProfile { return openAPIProfile() }

// WebAPIProfile 返回网页版（BDUSS Cookie）的接口描述。
func WebAPIProfile() apiProfile { return webAPIProfile() }

// openAPIProfile 返回官方开放平台（xpan）的接口描述。
//
// 各 method 挂在不同路径下，容易搞混：
//   - /rest/2.0/xpan/file        method=list（单层）、method=meta（单路径）
//   - /rest/2.0/xpan/multimedia  method=filemetas（fsids）、method=listall（递归）
//   - /rest/2.0/xpan/nas         method=uinfo（用户信息）
//   - /api/quota                 容量（无 method 参数）
func openAPIProfile() apiProfile {
	return apiProfile{
		Name:            "开放平台 xpan（access_token）",
		ListPath:        "/rest/2.0/xpan/file",
		ListMethod:      "list",
		ListPaging:      pagingStart,
		ListDirParam:    "dir",
		ListAllPath:     "/rest/2.0/xpan/multimedia",
		ListAllMethod:   "listall",
		ListAllDirParam: "path",
		MetaPath:        "/rest/2.0/xpan/file",
		MetaMethod:      "meta",
		MetaPathParam:   "path",
		MetasPath:       "/rest/2.0/xpan/multimedia",
		MetasMethod:     "filemetas",
		MetasByFSIDs:    true,
		QuotaPath:       "/api/quota",
		UserPath:        "/rest/2.0/xpan/nas",
		UserMethod:      "uinfo",
	}
}

// webAPIProfile 返回网页版（BDUSS Cookie）的接口描述。
//
// ⚠️ 这些路径与参数来自社区逆向（BaiduPCS-Go / bypy / alist 等），
// **没有官方文档**，百度随时可能调整。全部做成可配置，
// 遇到 errno 异常时可先用 baidu.debug_requests 抓真实请求对照。
func webAPIProfile() apiProfile {
	q := url.Values{}
	// 网页版前端固定携带的参数，缺了可能被拒或返回异常结构
	q.Set("app_id", "250528")
	q.Set("channel", "chunlei")
	q.Set("web", "1")
	q.Set("clienttype", "0")

	return apiProfile{
		Name:       "网页版 /api（BDUSS Cookie，非官方）",
		ListPath:   "/api/list",
		ListMethod: "", // 网页版靠路径区分接口，不用 method
		// ⚠️ 网页版用 start 偏移分页，**不是** page 页码。
		//
		// 实测（2026-11-21，目录 /2023公共建筑/7-建筑效果图/2023分类效果图/公建）：
		//   page=1 / page=2 / page=3  → 三次都返回同一批前 1000 条
		//   num=1000                  → 同样只有前 1000 条
		//   start=0 / 1000 / 2000     → 返回不同批次，文件名递增
		// 用 page 会导致**任何超过 1000 个文件的目录被静默截断**，
		// 表现为"服务端重复返回同一页"后提前终止翻页。
		ListPaging:   pagingStart,
		ListDirParam: "dir",
		// 网页版没有递归列表接口，只能用 BFS 逐层遍历
		ListAllPath:   "",
		MetaPath:      "/api/filemetas",
		MetaMethod:    "",
		MetaPathParam: "target", // 注意：网页版传的是 JSON 数组字符串，不是裸路径
		MetasPath:     "/api/filemetas",
		MetasMethod:   "",
		MetasByFSIDs:  false,
		QuotaPath:     "/api/quota",
		UserPath:      "/api/gettemplatevariable",
		UserMethod:    "",
		ExtraQuery:    q,
	}
}

// supportsListAll 报告该方言是否有递归列表接口。
func (p apiProfile) supportsListAll() bool { return p.ListAllPath != "" }
