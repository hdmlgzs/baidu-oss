package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/retry"
	"golang.org/x/time/rate"
)

// ListPageSize 是单次列表请求的条目数。
//
// xpan 的 list 默认 1000、文档建议不超过 1000；
// listall 默认 1000、上限 10000，同样建议不超过 1000。
const ListPageSize = 1000

// maxFSIDsPerRequest 是 xpan filemetas 单次可查询的 fs_id 上限（文档明确 100）。
const maxFSIDsPerRequest = 100

// listAllRate 是 listall 的调用频率上限。
//
// 文档明确提示"listall 接口请求频率建议不超过每分钟 8~10 次"，
// 命中频控返回 errno=31034。这里取保守的 8 次/分钟。
var listAllRate = rate.Every(time.Minute / 8)

// Client 是百度网盘 API 客户端。
//
// 它同时支持两种鉴权方式（由注入的 Credential 决定）：
//   - ModeOAuth：官方开放平台 access_token，走 xpan 接口
//   - ModeBDUSS：浏览器 Cookie，走网页版 /api 接口
//
// 调用方不需要关心差异，凭证过期时也会自动处理（OAuth 刷新 / BDUSS 报错）。
type Client struct {
	baseURL string
	cred    Credential
	api     apiProfile

	http *http.Client

	limiter    *rate.Limiter // 通用 API 限速
	listAllLim *rate.Limiter // listall 专用限速（仅 xpan 支持）
	retryCfg   retry.Config
	log        *slog.Logger

	// bdstoken 是部分网页版接口需要的令牌；只读操作通常不需要。
	bdstoken string
}

// Options 是构造 Client 的参数。
type Options struct {
	BaseURL    string
	UserAgent  string
	QPS        float64
	Retry      retry.Config
	DownloadTO time.Duration
	Log        *slog.Logger
	// Bdstoken 仅 BDUSS 模式可能需要。
	Bdstoken string
}

// NewClient 用官方开放平台凭证构造客户端（OAuth 模式）。
//
// 保留这个签名是为了让调用方与既有测试不必改动；内部转成 Credential。
func NewClient(oauth *OAuther, initial *Token, o Options) *Client {
	appendToken := true
	if o.UserAgent == "pan.baidu.com" || o.UserAgent == "" {
		appendToken = true
	}
	cred := NewOAuthCredential(oauth, initial, appendToken, o.UserAgent, o.Log)
	return NewClientWithCredential(cred, openAPIProfile(), o)
}

// NewClientWithCredential 用显式凭证构造客户端，可自由选择 API 方言。
func NewClientWithCredential(cred Credential, api apiProfile, o Options) *Client {
	if o.BaseURL == "" {
		o.BaseURL = "https://pan.baidu.com"
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.DownloadTO <= 0 {
		o.DownloadTO = 60 * time.Second
	}

	c := &Client{
		baseURL:    strings.TrimRight(o.BaseURL, "/"),
		cred:       cred,
		api:        api,
		retryCfg:   o.Retry,
		log:        o.Log,
		bdstoken:   o.Bdstoken,
		listAllLim: rate.NewLimiter(listAllRate, 1),
	}
	if o.QPS > 0 {
		burst := int(o.QPS)
		if burst < 1 {
			burst = 1
		}
		c.limiter = rate.NewLimiter(rate.Limit(o.QPS), burst)
	}

	c.http = &http.Client{
		// Timeout 留空：只由 ResponseHeaderTimeout 控制"建立连接+拿到响应头"，
		// Body 读取时长交给调用方的 context。否则几 GB 的下载会被整体超时掐断。
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          128,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   20 * time.Second,
			ExpectContinueTimeout: 2 * time.Second,
			ResponseHeaderTimeout: o.DownloadTO,
		},
		// dlink 会发生 302 跳转（文档：属于风控策略，需跟随并保留鉴权参数）。
		//
		// Go 的默认行为在跨主机跳转时会丢掉 Cookie 等敏感头，这对 BDUSS 模式
		// 是致命的；OAuth 模式下 Location 也可能不带 access_token。
		// 所以这里统一用凭证重新加签一次。
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("重定向次数超过 10 次，已中止")
			}
			if c.cred != nil {
				if err := c.cred.SignDownload(req.Context(), req.URL, req.Header); err != nil {
					return err
				}
				req.Header.Set("User-Agent", c.cred.UserAgent())
			}
			req.Header.Set("Referer", "https://pan.baidu.com/disk/home")
			return nil
		},
	}
	return c
}

// Credential 返回当前使用的凭证（供 CLI 展示状态）。
func (c *Client) Credential() Credential { return c.cred }

// Profile 返回当前 API 方言名称。
func (c *Client) Profile() string { return c.api.Name }

// HTTPClient 返回底层 HTTP 客户端，下载层需要用它直接发 Range 请求。
//
// dlink 返回的是文件二进制流而不是 JSON，不能走 do() 那套 errno 解析；
// 但它必须复用这里配置好的 CheckRedirect（302 时重新加签）与连接池。
func (c *Client) HTTPClient() *http.Client { return c.http }

// SignDownload 给下载请求加签（Cookie 或 access_token）并设置必需的请求头。
func (c *Client) SignDownload(ctx context.Context, req *http.Request) error {
	if err := c.cred.SignDownload(ctx, req.URL, req.Header); err != nil {
		return err
	}
	setDownloadHeaders(req, c.cred.UserAgent())
	return nil
}

// userAgent 返回下载/API 请求应使用的 UA。
func (c *Client) userAgent() string {
	if c.cred != nil {
		return c.cred.UserAgent()
	}
	return "pan.baidu.com"
}

// ---------------------------------------------------------------------------
// 文件列表
// ---------------------------------------------------------------------------

// ListOrder 是排序字段。
type ListOrder string

const (
	OrderName ListOrder = "name"
	OrderTime ListOrder = "time"
	OrderSize ListOrder = "size"
)

// ListDir 列出单层目录下的全部条目（自动翻页）。
//
// 两套 API 的分页方式不同：xpan 用 start 偏移量，网页版用 page 页码。
// 由 apiProfile.ListPaging 决定，调用方无需关心。
func (c *Client) ListDir(ctx context.Context, dir string, order ListOrder, desc bool) ([]FileEntry, error) {
	dir = NormalizePath(dir)
	if order == "" {
		order = OrderName
	}

	var (
		all = make([]FileEntry, 0, ListPageSize)
		// seen 用于识别"服务端重复返回同一页"。
		//
		// ⚠️ 网页版 /api/list 在页码超过某个值后会**忽略 page 参数、重复返回
		// 同一批数据**。原实现只看"本页是否满 1000 条"来决定是否继续，
		// 于是会无限翻页（实测在某个目录上翻到 page=628、62.8 万条仍未结束，
		// 直接把命令挂死）。必须靠内容去重来判定终止。
		seen = make(map[string]struct{}, ListPageSize*2)
	)

	// maxPages 是单个目录的翻页上限（100 页 × 1000 条 = 10 万条）。
	// 单个目录超过 10 万个条目在网盘里极罕见；真遇到了应当提示而不是静默吞掉。
	const maxPages = 100

	for page := 1; page <= maxPages; page++ {
		q := url.Values{}
		q.Set(c.api.ListDirParam, dir)
		q.Set("order", string(order))
		if desc {
			q.Set("desc", "1")
		} else {
			q.Set("desc", "0")
		}
		q.Set("limit", strconv.Itoa(ListPageSize))
		switch c.api.ListPaging {
		case pagingPage:
			q.Set("page", strconv.Itoa(page))
		default:
			q.Set("start", strconv.Itoa((page-1)*ListPageSize))
		}

		var resp listResponse
		if err := c.do(ctx, c.api.ListPath, c.api.ListMethod, http.MethodGet, q, nil, &resp); err != nil {
			return nil, fmt.Errorf("列出目录 %s 失败: %w", dir, err)
		}

		added := 0
		for _, e := range resp.List {
			k := entryKey(e)
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			all = append(all, e)
			added++
		}

		if len(resp.List) < ListPageSize {
			return all, nil // 不满一页，说明到底了
		}
		if added == 0 {
			// 整页都是重复内容 —— 服务端在忽略 page 参数，继续翻也不会有新数据
			c.log.Warn("服务端重复返回同一页，提前结束翻页",
				"dir", dir, "page", page, "已收集", len(all))
			return all, nil
		}
	}

	c.log.Warn("目录条目数达到翻页上限，可能未列全",
		"dir", dir, "collected", len(all), "max_pages", maxPages,
		"hint", "该目录条目极多，建议用 --dry-run 先确认清单或分批处理")
	return all, nil
}

// entryKey 生成条目去重用的稳定标识。
func entryKey(e FileEntry) string {
	if e.FSID != 0 {
		return "fsid:" + strconv.FormatInt(e.FSID, 10)
	}
	return "path:" + e.Path
}

// Stat 查询单个路径的元信息（文件或目录）。
func (c *Client) Stat(ctx context.Context, p string) (*FileEntry, error) {
	p = NormalizePath(p)

	e, err := c.metaByPath(ctx, p, false)
	if err == nil && e != nil {
		return e, nil
	}
	if err != nil {
		c.log.Debug("按路径查询元信息失败，回退为列父目录匹配", "path", p, "err", err)
	}
	return c.statByListing(ctx, p)
}

// StatWithDLink 查询单个路径的元信息并同时取得 dlink。
func (c *Client) StatWithDLink(ctx context.Context, p string) (*FileEntry, error) {
	p = NormalizePath(p)
	e, err := c.metaByPath(ctx, p, true)
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, &APIError{Errno: ErrnoFileNotExist, Method: c.api.MetaMethod, Raw: "路径不存在: " + p}
	}
	return e, nil
}

// metaByPath 按路径查询单个条目的元信息。
//
// xpan 用 method=meta&path=<裸路径>；网页版用 /api/filemetas&target=["<路径>"]。
// 两者响应字段名也不同（list vs info），统一由 metaResponse.Entries() 处理。
func (c *Client) metaByPath(ctx context.Context, p string, wantDLink bool) (*FileEntry, error) {
	q := url.Values{}
	if c.api.MetasByFSIDs {
		// xpan 的 method=meta 接受裸路径
		q.Set(c.api.MetaPathParam, p)
	} else {
		// 网页版接受 JSON 数组字符串
		raw, err := json.Marshal([]string{p})
		if err != nil {
			return nil, err
		}
		q.Set(c.api.MetaPathParam, string(raw))
	}
	if wantDLink {
		q.Set("dlink", "1")
	} else {
		q.Set("dlink", "0")
	}

	apiPath, apiMethod := c.api.MetaPath, c.api.MetaMethod
	if !c.api.MetasByFSIDs {
		// 网页版没有独立的 meta 接口，统一用 filemetas
		apiPath, apiMethod = c.api.MetasPath, c.api.MetasMethod
	}

	var resp metaResponse
	if err := c.do(ctx, apiPath, apiMethod, http.MethodGet, q, nil, &resp); err != nil {
		return nil, err
	}
	entries := resp.Entries()
	if len(entries) == 0 {
		return nil, nil
	}
	e := entries[0]
	if e.Path == "" {
		e.Path = p
	}
	if e.EntryErrno != 0 {
		return nil, &APIError{Errno: e.EntryErrno, Method: apiMethod, Raw: "单条记录返回错误"}
	}
	return &e, nil
}

// statByListing 通过列父目录来定位条目，兼容性最好的兜底方式。
func (c *Client) statByListing(ctx context.Context, p string) (*FileEntry, error) {
	p = NormalizePath(p)
	if p == "/" {
		return &FileEntry{Path: "/", IsDir: 1, ServerFilename: "/"}, nil
	}
	dir, name := path.Split(p)
	if dir == "" {
		dir = "/"
	}
	dir = strings.TrimSuffix(dir, "/")
	if dir == "" {
		dir = "/"
	}

	entries, err := c.ListDir(ctx, dir, OrderName, false)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].FileName() == name || entries[i].Path == p {
			return &entries[i], nil
		}
	}
	return nil, &APIError{
		Errno:  ErrnoFileNotExist,
		Method: c.api.ListMethod,
		Raw:    "在 " + dir + " 下未找到 " + name,
	}
}

// WalkOptions 控制递归遍历行为。
type WalkOptions struct {
	// UseListAll 为 true 且当前 API 方言支持时，优先用 listall 递归接口
	//（翻页次数少得多）；不支持或调用失败时自动回退为逐层 list。
	UseListAll bool
	// IncludeDirs 为 true 时回调也会收到目录条目。
	IncludeDirs bool
	// MinMtime 只遍历修改时间晚于该 Unix 秒的文件（0 表示不过滤）。
	MinMtime int64
	Order    ListOrder
	Desc     bool
}

// Walk 递归遍历 dir 下的所有文件，对每个条目调用 fn。fn 返回错误会中止遍历。
func (c *Client) Walk(ctx context.Context, dir string, opt WalkOptions, fn func(FileEntry) error) error {
	if opt.UseListAll && c.api.supportsListAll() {
		err := c.walkListAll(ctx, dir, opt, fn)
		if err == nil {
			return nil
		}
		var ae *APIError
		if errors.As(err, &ae) && (ae.Errno == ErrnoUnsupported || ae.Errno == ErrnoNoAPIPermission) {
			c.log.Info("listall 接口不可用，回退为逐层遍历", "errno", ae.Errno)
		} else {
			return err
		}
	} else if opt.UseListAll && !c.api.supportsListAll() {
		c.log.Debug("当前 API 方言不支持 listall，使用逐层遍历", "profile", c.api.Name)
	}
	return c.walkBFS(ctx, dir, opt, fn)
}

// walkListAll 使用 method=listall 递归遍历，按 cursor 游标翻页。
//
// 文档明确要求："当 has_more=1 时，必须使用响应中的 cursor 作为下一次请求
// 的 start，不要自行累加固定步长。"
func (c *Client) walkListAll(ctx context.Context, dir string, opt WalkOptions, fn func(FileEntry) error) error {
	dir = NormalizePath(dir)
	if opt.Order == "" {
		opt.Order = OrderName
	}

	start := int64(0)
	for {
		if c.listAllLim != nil {
			if err := c.listAllLim.Wait(ctx); err != nil {
				return err
			}
		}

		q := url.Values{}
		q.Set(c.api.ListAllDirParam, dir)
		q.Set("recursion", "1")
		q.Set("order", string(opt.Order))
		if opt.Desc {
			q.Set("desc", "1")
		} else {
			q.Set("desc", "0")
		}
		q.Set("limit", strconv.Itoa(ListPageSize))
		q.Set("start", strconv.FormatInt(start, 10))
		if opt.MinMtime > 0 {
			q.Set("mtime", strconv.FormatInt(opt.MinMtime, 10))
		}

		var resp listResponse
		if err := c.do(ctx, c.api.ListAllPath, c.api.ListAllMethod, http.MethodGet, q, nil, &resp); err != nil {
			return fmt.Errorf("递归列出 %s 失败: %w", dir, err)
		}

		for _, e := range resp.List {
			if e.IsDirectory() && !opt.IncludeDirs {
				continue
			}
			// mtime 已作为参数传给服务端，但这里再做一次客户端过滤兜底：
			// 服务端过滤语义不完全可控，漏掉一个旧文件就意味着白传几 GB。
			if opt.MinMtime > 0 && e.mtimeOrZero() < opt.MinMtime {
				continue
			}
			if err := fn(e); err != nil {
				return err
			}
		}

		if resp.HasMore == 0 {
			return nil
		}
		next := resp.Cursor.Int64()
		if next <= start {
			// 游标没有前进，用返回条数兜底推进，避免死循环
			next = start + int64(len(resp.List))
		}
		if len(resp.List) == 0 {
			return nil
		}
		start = next
	}
}

// walkBFS 逐层遍历，兼容性最好但请求次数多。
//
// BDUSS 模式只能走这条路径 —— 网页版没有递归列表接口。
//
// 容错策略：单个子目录列举失败不中止整体遍历，而是记录后继续处理其余目录，
// 最后把失败清单作为错误返回。理由是没有 listall 时一棵大树可能要几百次
// 请求，任何一次偶发失败就让整棵树扫描作废，代价太高。
func (c *Client) walkBFS(ctx context.Context, dir string, opt WalkOptions, fn func(FileEntry) error) error {
	queue := []string{NormalizePath(dir)}
	var failed []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		entries, err := c.ListDir(ctx, cur, opt.Order, opt.Desc)
		if err != nil {
			if retry.IsCanceled(err) {
				return err
			}
			c.log.Warn("列举子目录失败，跳过该目录继续",
				"dir", cur, "err", err.Error())
			failed = append(failed, cur)
			continue
		}
		for _, e := range entries {
			if e.IsDirectory() {
				queue = append(queue, e.Path)
				if opt.IncludeDirs {
					if err := fn(e); err != nil {
						return err
					}
				}
				continue
			}
			if opt.MinMtime > 0 && e.mtimeOrZero() < opt.MinMtime {
				continue
			}
			if err := fn(e); err != nil {
				return err
			}
		}
	}
	if len(failed) > 0 {
		// 返回非 nil 让上层知晓"这次扫描不完整"，但已经枚举到的文件仍会被使用
		return fmt.Errorf("有 %d 个子目录列举失败（已跳过，其余已处理）: %s",
			len(failed), strings.Join(failed[:min(len(failed), 3)], "; "))
	}
	return nil
}

// ---------------------------------------------------------------------------
// 下载链接
// ---------------------------------------------------------------------------

// DLinkTarget 标识一个待取 dlink 的文件。
//
// 两套 API 定位文件的方式不同：xpan 用 fs_id，网页版只认路径。
// 因此调用方两个都要给，由 apiProfile 决定用哪个。
type DLinkTarget struct {
	FSID int64
	Path string
}

// DLinks 批量获取下载地址。
//
// xpan 的 fsids 单次上限 100（文档明确）；网页版的 target 没有明确上限，
// 这里统一按 100 分批，避免 URL 过长。
//
// 返回的 dlink 有效期：xpan 为 8 小时（文档明确），网页版通常更短且不稳定。
// 都应当"即取即用"，下载层会在遇到失效错误时自动重新获取。
func (c *Client) DLinks(ctx context.Context, targets []DLinkTarget) ([]FileEntry, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	var out []FileEntry

	// ⚠️ 分批不能按固定条数，必须按**编码后的 URL 长度**。
	//
	// 网页版接口用 target=[路径...] 定位文件，而这里的路径动辄 60~120 个中文字符，
	// 每个编码后占 200~350 字节。按 100 条一批会拼出几十 KB 的 URL，
	// 百度直接返回 errno=414（Request-URI Too Large），整批预取全废。
	// 实测踩过：121 个文件的批次预取成功 0 个，白等 99 秒。
	const maxQueryBytes = 3500

	type batch struct {
		items []DLinkTarget
		bytes int
	}
	batches := []batch{}
	cur := batch{}
	for _, t := range targets {
		size := len(url.QueryEscape(t.Path))
		if t.Path == "" {
			size = 12 // 只有 fsid 的情况
		}
		size += 10 // 分隔符与引号等开销
		if len(cur.items) > 0 &&
			(cur.bytes+size > maxQueryBytes || len(cur.items) >= maxFSIDsPerRequest) {
			batches = append(batches, cur)
			cur = batch{}
		}
		cur.items = append(cur.items, t)
		cur.bytes += size
	}
	if len(cur.items) > 0 {
		batches = append(batches, cur)
	}

	for _, b := range batches {
		chunk := b.items
		q := url.Values{}
		q.Set("dlink", "1")

		if c.api.MetasByFSIDs {
			ids := make([]int64, 0, len(chunk))
			for _, t := range chunk {
				ids = append(ids, t.FSID)
			}
			raw, err := json.Marshal(ids)
			if err != nil {
				return nil, err
			}
			// fsids 必须是 JSON 数组字符串，例如 [123,456]
			q.Set("fsids", string(raw))
		} else {
			paths := make([]string, 0, len(chunk))
			for _, t := range chunk {
				if t.Path == "" {
					return nil, fmt.Errorf("网页版接口需要文件路径，但 fs_id=%d 没有路径", t.FSID)
				}
				paths = append(paths, t.Path)
			}
			raw, err := json.Marshal(paths)
			if err != nil {
				return nil, err
			}
			q.Set("target", string(raw))
		}

		var resp metaResponse
		if err := c.do(ctx, c.api.MetasPath, c.api.MetasMethod, http.MethodGet, q, nil, &resp); err != nil {
			return nil, fmt.Errorf("获取 dlink 失败: %w", err)
		}
		out = append(out, resp.Entries()...)
	}
	return out, nil
}

// DLink 获取单个文件的下载地址与最新元信息。
//
// path 在 BDUSS 模式下是必需的（网页版接口只认路径），OAuth 模式下可为空。
func (c *Client) DLink(ctx context.Context, fsid int64, filePath string) (*FileEntry, error) {
	list, err := c.DLinks(ctx, []DLinkTarget{{FSID: fsid, Path: filePath}})
	if err != nil {
		return nil, err
	}
	// 优先按 fs_id 匹配，匹配不到就取第一条（网页版有时会改写 fs_id 字段）
	for i := range list {
		if list[i].FSID == fsid && strings.TrimSpace(list[i].DLink) != "" {
			return &list[i], nil
		}
	}
	for i := range list {
		if strings.TrimSpace(list[i].DLink) != "" {
			return &list[i], nil
		}
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("%w: fs_id=%d path=%s（接口未返回该文件，可能已删除或无权限）",
			ErrNoDLink, fsid, filePath)
	}
	return nil, fmt.Errorf("%w: fs_id=%d path=%s（可能是目录，或该凭证没有下载权限）",
		ErrNoDLink, fsid, filePath)
}

// ---------------------------------------------------------------------------
// 账号信息
// ---------------------------------------------------------------------------

// AccountInfo 是两种模式下都能填充的账号摘要。
type AccountInfo struct {
	Name string
	// VipType: 0 普通 / 1 VIP / 2 SVIP / -1 未知
	VipType int
	VipDesc string
	UK      int64
	Mode    CredentialMode
}

// IsSVIP 判断是否为超级会员。
//
// 这一点对下载速度是决定性的：百度官方明确 API 下载速度与网盘客户端一致、
// 按账号身份限速。社区实测普通账号常被限在几十~几百 KB/s，且多线程无法突破。
func (a AccountInfo) IsSVIP() bool { return a.VipType == 2 }

// Account 返回当前凭证对应的账号摘要（自动适配两种模式）。
func (c *Client) Account(ctx context.Context) (*AccountInfo, error) {
	if c.cred.Mode() == ModeBDUSS {
		return c.accountBDUSS(ctx)
	}
	u, err := c.UserInfo(ctx)
	if err != nil {
		return nil, err
	}
	return &AccountInfo{
		Name:    firstNonEmpty(u.NetdiskName, u.BaiduName),
		VipType: u.VipType,
		VipDesc: u.VipTypeName(),
		UK:      u.UK,
		Mode:    ModeOAuth,
	}, nil
}

// UserInfo 获取授权用户信息（仅 OAuth 模式；这也是官方推荐的令牌探活方式）。
func (c *Client) UserInfo(ctx context.Context) (*UserInfo, error) {
	q := url.Values{}
	// vip_version=v2 才返回准确的身份类型（0普通/1VIP/2SVIP）
	q.Set("vip_version", "v2")

	var u UserInfo
	if err := c.do(ctx, c.api.UserPath, c.api.UserMethod, http.MethodGet, q, nil, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// accountBDUSS 在 Cookie 模式下拼出账号摘要。
//
// 关键发现：xpan 的 `nas?method=uinfo` **同样接受 Cookie 鉴权**，
// 返回结构稳定且直接带 vip_type（0 普通 / 1 VIP / 2 SVIP）。
// 这比社区逆向出来的 membership 系列接口可靠得多 —— 后者的路径
// /rest/2.0/membership/user/info 已经失效（返回 HTTP 200 但 body 为空），
// 会导致 SVIP 账号被误判成普通用户，进而错误评估下载速度。
//
// 所以这里以 uinfo 为主，gettemplatevariable 作为只取用户名的回退。
func (c *Client) accountBDUSS(ctx context.Context) (*AccountInfo, error) {
	out := &AccountInfo{Mode: ModeBDUSS, VipType: -1, VipDesc: "未知"}

	// 首选：xpan uinfo（虽然有 app_id/channel/web 等网页版参数，但 xpan 会忽略它们）
	var u UserInfo
	if err := c.do(ctx, "/rest/2.0/xpan/nas", "uinfo", http.MethodGet,
		url.Values{"vip_version": {"v2"}}, nil, &u); err == nil {
		out.Name = firstNonEmpty(u.NetdiskName, u.BaiduName)
		out.VipType = u.VipType
		out.VipDesc = u.VipTypeName()
		out.UK = u.UK
		return out, nil
	} else {
		c.log.Debug("uinfo 调用失败，回退到 gettemplatevariable", "err", err)
	}

	// 回退：只取用户名，会员类型标注为未知
	var vars struct {
		Errno  int `json:"errno"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := c.do(ctx, "/api/gettemplatevariable", "", http.MethodGet,
		url.Values{"fields": {`["username"]`}, "clienttype": {"25"}}, nil, &vars); err != nil {
		return nil, fmt.Errorf("无法获取账号信息（Cookie 可能已失效）: %w", err)
	}
	out.Name = vars.Result.Username
	if out.VipType == -1 {
		out.VipDesc = "未知（uinfo 接口调用失败）"
	}
	return out, nil
}

// Quota 获取网盘容量信息。两套 API 的路径与响应结构一致。
func (c *Client) Quota(ctx context.Context) (*Quota, error) {
	q := url.Values{}
	q.Set("checkfree", "1")
	q.Set("checkexpire", "1")

	var quota Quota
	// /api/quota 没有 method 参数
	if err := c.do(ctx, c.api.QuotaPath, "", http.MethodGet, q, nil, &quota); err != nil {
		return nil, err
	}
	return &quota, nil
}

// ---------------------------------------------------------------------------
// 底层请求
// ---------------------------------------------------------------------------

// do 执行一次 API 调用，统一处理限流、凭证加签与业务错误码。
func (c *Client) do(ctx context.Context, apiPath, method, httpMethod string,
	query url.Values, form url.Values, out any) error {

	what := apiPath
	if method != "" {
		what += "?method=" + method
	}
	if httpMethod == "" {
		httpMethod = http.MethodGet
	}

	return retry.Do(ctx, c.retryCfg, c.log, what, func(attempt int) error {
		if c.limiter != nil {
			if err := c.limiter.Wait(ctx); err != nil {
				return err
			}
		}

		q := url.Values{}
		for k, v := range query {
			q[k] = append([]string(nil), v...)
		}
		if method != "" {
			q.Set("method", method)
		}
		// API 方言的固定参数（网页版需要 app_id/channel/web/clienttype）。
		//
		// 只在调用方**没有**指定时才填，绝不能覆盖：某些接口需要不同的
		// clienttype（例如会员信息要 clienttype=25），被方言默认值 0 覆盖后
		// 接口行为会变，返回的结构也对不上。
		for k, vs := range c.api.ExtraQuery {
			if q.Get(k) != "" {
				continue
			}
			for _, v := range vs {
				q.Set(k, v)
			}
		}
		if c.bdstoken != "" {
			q.Set("bdstoken", c.bdstoken)
		}

		h := http.Header{}
		h.Set("Accept", "application/json")
		if err := c.cred.SignAPI(ctx, q, h); err != nil {
			// 凭证问题靠重试解决不了
			return retry.Permanent(err, "")
		}

		endpoint := c.baseURL + apiPath + "?" + q.Encode()

		var bodyEnc io.Reader
		if form != nil {
			bodyEnc = strings.NewReader(form.Encode())
			h.Set("Content-Type", "application/x-www-form-urlencoded")
		}

		body, err := c.httpDo(ctx, httpMethod, endpoint, h, bodyEnc)
		if err != nil {
			return retry.Transient(err, "网络错误")
		}

		var base genericResponse
		if jerr := json.Unmarshal(body, &base); jerr != nil {
			return retry.Permanent(fmt.Errorf("解析响应失败: %w（原始响应: %s）",
				jerr, truncate(string(body), 300)), "")
		}

		if base.Errno != ErrnoOK {
			ae := &APIError{
				Errno:     base.Errno,
				Method:    method,
				ErrMsg:    firstNonEmpty(base.ErrMsg, base.ShowMsg),
				RequestID: base.RequestID.String(),
				Raw:       truncate(string(body), 512),
			}
			return c.classifyAPIError(ae)
		}

		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				return retry.Permanent(fmt.Errorf("反序列化响应失败: %w（原始响应: %s）",
					err, truncate(string(body), 300)), "")
			}
		}
		return nil
	})
}

// classifyAPIError 把业务错误码翻译成带重试语义的错误。
func (c *Client) classifyAPIError(ae *APIError) error {
	if ae.IsTokenRevoked() {
		return retry.Permanent(ae, "")
	}
	if ae.IsTokenExpired() {
		if c.cred.Mode() == ModeBDUSS {
			// Cookie 失效无法自动恢复，只能让用户重新去浏览器拷一次
			return retry.Permanent(fmt.Errorf("%w（%v）", ErrCredentialInvalid, ae),
				"BDUSS 已失效：重新登录 pan.baidu.com 并从浏览器复制新的 Cookie")
		}
		if inv, ok := c.cred.(interface{ Invalidate() }); ok {
			inv.Invalidate()
		}
		return retry.Transient(ae, "令牌失效，将自动刷新后重试")
	}
	if ae.IsRateLimited() {
		return retry.Transient(ae, "触发限流，退避后重试")
	}
	return retry.Permanent(ae, "")
}

func (c *Client) httpDo(ctx context.Context, method, endpoint string, h http.Header, body io.Reader) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	for k, vs := range h {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("User-Agent", c.userAgent())
	req.Header.Set("Referer", "https://pan.baidu.com/disk/home")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}

	// Cookie 失效时百度常常返回 302 到 passport 登录页，而不是错误码。
	// http.Client 已跟随跳转，这里通过最终 URL 判断。
	if resp.Request != nil && resp.Request.URL != nil &&
		strings.Contains(resp.Request.URL.Host, "passport.baidu.com") {
		return nil, fmt.Errorf("%w：请求被重定向到登录页，凭证可能已失效", ErrCredentialInvalid)
	}

	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("百度返回 HTTP %d: %s", resp.StatusCode, truncate(string(raw), 256))
	}
	if resp.StatusCode >= 400 {
		// 不要把完整 endpoint 放进错误信息：分批请求的 URL 可能长达几十 KB，
		// 一旦整个打到日志里会把正常输出彻底淹没。
		return nil, &APIError{
			Errno:  httpStatusToErrno(resp.StatusCode),
			Method: truncate(endpoint, 120),
			Raw:    truncate(string(raw), 300),
		}
	}
	return raw, nil
}

func httpStatusToErrno(status int) int {
	switch status {
	case http.StatusNotFound:
		return ErrnoFileNotExist
	case http.StatusForbidden:
		return ErrnoNoPermission
	case http.StatusUnauthorized:
		return ErrnoTokenInvalid
	case http.StatusTooManyRequests:
		return ErrnoRateLimited
	default:
		return status
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// NormalizePath 规范化网盘路径：以 / 开头、不以 / 结尾（根目录除外）。
func NormalizePath(p string) string {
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

// DLinkTTL 是 dlink 的官方有效期（xpan 文档明确：8 小时）。
// 网页版通常更短，这里仅作日志提示用。
const DLinkTTL = 8 * time.Hour
