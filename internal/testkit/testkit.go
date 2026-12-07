// Package testkit 提供内存版的假 OSS / 假百度网盘服务器。
//
// 存在的意义：让"分片上传 → 断点续传 → CRC 校验 → 目录遍历 → 对象键映射"
// 这条完整链路可以在**没有任何真实凭证**的情况下被端到端测试。
//
// 放在非 _test.go 文件里，是为了让 internal/ossx 与 internal/transfer
// 两个包的测试都能复用同一套假服务器，避免各写一份、行为漂移。
package testkit

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"hash/crc64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// 假 OSS
// ---------------------------------------------------------------------------

// OSS 是跑在 httptest 上的极简内存版 OSS，只实现本项目用到的操作，
// 且**不校验签名**。
type OSS struct {
	Bucket string

	mu           sync.Mutex
	objects      map[string]*ossObject
	uploads      map[string]*ossUpload
	nextUploadID int

	failParts    map[int]int
	corruptCRC   bool
	requests     []string
	uploadedPart []int

	srv *httptest.Server
}

type ossObject struct {
	data []byte
	etag string
	crc  uint64
}

type ossUpload struct {
	key   string
	parts map[int][]byte
}

// NewOSS 创建假 OSS。调用方负责 Close。
func NewOSS(bucket string) *OSS {
	return &OSS{
		Bucket:    bucket,
		objects:   map[string]*ossObject{},
		uploads:   map[string]*ossUpload{},
		failParts: map[int]int{},
	}
}

// URL 启动服务并返回地址。
func (o *OSS) URL() string {
	if o.srv == nil {
		o.srv = httptest.NewServer(o)
	}
	return o.srv.URL
}

// Close 关闭服务。
func (o *OSS) Close() {
	if o.srv != nil {
		o.srv.Close()
		o.srv = nil
	}
}

// FailPartNTimes 让指定分片号接下来 n 次上传失败（故障注入）。
func (o *OSS) FailPartNTimes(partNum, n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failParts[partNum] = n
}

// ClearFailures 清除故障注入。
func (o *OSS) ClearFailures() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.failParts = map[int]int{}
}

// CorruptCRC 让 HEAD 返回错误的 CRC64，用于验证校验逻辑真的能发现问题。
func (o *OSS) CorruptCRC(v bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.corruptCRC = v
}

// ObjectData 返回已存储对象的内容。
func (o *OSS) ObjectData(key string) ([]byte, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	obj, ok := o.objects[key]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(obj.data))
	copy(cp, obj.data)
	return cp, true
}

// PendingUploads 返回未完成的分片上传数量。
func (o *OSS) PendingUploads() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.uploads)
}

// PartUploadCount 返回某分片号被真正上传的次数（用于断言续传没有重传）。
func (o *OSS) PartUploadCount(partNum int) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, p := range o.uploadedPart {
		if p == partNum {
			n++
		}
	}
	return n
}

// RequestCount 返回收到的请求总数。
func (o *OSS) RequestCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.requests)
}

func (o *OSS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.requests = append(o.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	o.mu.Unlock()

	q := r.URL.Query()
	key := strings.TrimPrefix(r.URL.Path, "/"+o.Bucket+"/")

	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		o.initiate(w, key)
	case r.Method == http.MethodPut && q.Has("partNumber"):
		o.uploadPart(w, r, q.Get("uploadId"), q.Get("partNumber"))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		o.complete(w, r, key, q.Get("uploadId"))
	case r.Method == http.MethodGet && q.Has("uploadId"):
		o.listParts(w, key, q.Get("uploadId"))
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		o.abort(w, q.Get("uploadId"))
	case r.Method == http.MethodPut:
		o.putObject(w, r, key)
	case r.Method == http.MethodHead:
		o.headObject(w, key)
	case r.Method == http.MethodGet && q.Has("bucketInfo"):
		o.bucketInfo(w)
	default:
		o.err(w, http.StatusNotImplemented, "NotImplemented",
			"假 OSS 未实现 "+r.Method+" "+r.URL.Path)
	}
}

func (o *OSS) initiate(w http.ResponseWriter, key string) {
	o.mu.Lock()
	o.nextUploadID++
	id := fmt.Sprintf("upload-%d", o.nextUploadID)
	o.uploads[id] = &ossUpload{key: key, parts: map[int][]byte{}}
	bucket := o.Bucket
	o.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`,
		esc(bucket), esc(key), id)
}

func (o *OSS) uploadPart(w http.ResponseWriter, r *http.Request, uploadID, partNumStr string) {
	partNum, err := strconv.Atoi(partNumStr)
	if err != nil {
		o.err(w, http.StatusBadRequest, "InvalidArgument", "partNumber 非法")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		o.err(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}

	o.mu.Lock()
	fail := o.failParts[partNum] > 0
	if fail {
		o.failParts[partNum]--
	}
	o.mu.Unlock()
	if fail {
		o.err(w, http.StatusServiceUnavailable, "ServiceUnavailable",
			"故障注入：分片 "+partNumStr+" 本次失败")
		return
	}

	o.mu.Lock()
	up, ok := o.uploads[uploadID]
	if !ok {
		o.mu.Unlock()
		o.err(w, http.StatusNotFound, "NoSuchUpload", "uploadID 不存在: "+uploadID)
		return
	}
	up.parts[partNum] = body
	o.uploadedPart = append(o.uploadedPart, partNum)
	o.mu.Unlock()

	etag := `"` + strings.ToUpper(hex.EncodeToString(sumMD5(body))) + `"`
	// 返回正确的分片 CRC64 —— 这同时验证了"我们算的 CRC 与 OSS 一致"
	crc := crc64.Checksum(body, crc64.MakeTable(crc64.ECMA))
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Oss-Hash-Crc64ecma", strconv.FormatUint(crc, 10))
	w.WriteHeader(http.StatusOK)
}

func (o *OSS) complete(w http.ResponseWriter, r *http.Request, key, uploadID string) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(body, &req); err != nil {
		o.err(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	up, ok := o.uploads[uploadID]
	if !ok {
		o.err(w, http.StatusNotFound, "NoSuchUpload", "uploadID 不存在")
		return
	}
	var assembled []byte
	for _, p := range req.Parts {
		data, exists := up.parts[p.PartNumber]
		if !exists {
			// 与真实 OSS 一致：声明了但没传的分片直接报错
			o.err(w, http.StatusBadRequest, "InvalidPart",
				fmt.Sprintf("分片 %d 未上传", p.PartNumber))
			return
		}
		assembled = append(assembled, data...)
	}

	etag := `"` + strings.ToUpper(hex.EncodeToString(sumMD5(assembled))) + `-` +
		strconv.Itoa(len(req.Parts)) + `"`
	obj := &ossObject{
		data: assembled, etag: etag,
		crc: crc64.Checksum(assembled, crc64.MakeTable(crc64.ECMA)),
	}
	o.objects[key] = obj
	delete(o.uploads, uploadID)

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Oss-Hash-Crc64ecma", strconv.FormatUint(obj.crc, 10))
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<CompleteMultipartUploadResult><Location>http://fake/%s/%s</Location><Bucket>%s</Bucket><ETag>%s</ETag><Key>%s</Key></CompleteMultipartUploadResult>`,
		esc(o.Bucket), esc(key), esc(o.Bucket), etag, esc(key))
}

func (o *OSS) listParts(w http.ResponseWriter, key, uploadID string) {
	o.mu.Lock()
	up, ok := o.uploads[uploadID]
	if !ok {
		o.mu.Unlock()
		o.err(w, http.StatusNotFound, "NoSuchUpload", "uploadID 不存在")
		return
	}
	nums := make([]int, 0, len(up.parts))
	for n := range up.parts {
		nums = append(nums, n)
	}
	partsXML := ""
	for _, n := range nums {
		data := up.parts[n]
		etag := `"` + strings.ToUpper(hex.EncodeToString(sumMD5(data))) + `"`
		partsXML += fmt.Sprintf(
			"<Part><PartNumber>%d</PartNumber><LastModified>%s</LastModified><ETag>%s</ETag><Size>%d</Size></Part>",
			n, time.Now().UTC().Format(time.RFC3339), esc(etag), len(data))
	}
	bucket := o.Bucket
	o.mu.Unlock()

	w.Header().Set("Content-Type", "application/xml")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<ListPartsResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId><MaxParts>1000</MaxParts><IsTruncated>false</IsTruncated>%s</ListPartsResult>`,
		esc(bucket), esc(key), esc(uploadID), partsXML)
}

func (o *OSS) abort(w http.ResponseWriter, uploadID string) {
	o.mu.Lock()
	delete(o.uploads, uploadID)
	o.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (o *OSS) putObject(w http.ResponseWriter, r *http.Request, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		o.err(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	etag := `"` + strings.ToUpper(hex.EncodeToString(sumMD5(body))) + `"`
	crc := crc64.Checksum(body, crc64.MakeTable(crc64.ECMA))
	o.mu.Lock()
	o.objects[key] = &ossObject{data: body, etag: etag, crc: crc}
	o.mu.Unlock()

	w.Header().Set("ETag", etag)
	w.Header().Set("X-Oss-Hash-Crc64ecma", strconv.FormatUint(crc, 10))
	w.WriteHeader(http.StatusOK)
}

func (o *OSS) headObject(w http.ResponseWriter, key string) {
	o.mu.Lock()
	obj, ok := o.objects[key]
	corrupt := o.corruptCRC
	o.mu.Unlock()
	if !ok {
		o.err(w, http.StatusNotFound, "NoSuchKey", "对象不存在")
		return
	}
	crc := obj.crc
	if corrupt {
		crc++
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("X-Oss-Hash-Crc64ecma", strconv.FormatUint(crc, 10))
	w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
}

func (o *OSS) bucketInfo(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/xml")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<BucketInfo><Bucket><Name>%s</Name><CreationDate>2020-01-01T00:00:00.000Z</CreationDate></Bucket></BucketInfo>`,
		esc(o.Bucket))
}

func (o *OSS) err(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("X-Oss-Request-Id", "fake-request-id")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>%s</Code><Message>%s</Message><RequestId>fake-request-id</RequestId><HostId>fake</HostId></Error>`,
		esc(code), esc(msg))
}

// ---------------------------------------------------------------------------
// 假百度网盘
// ---------------------------------------------------------------------------

// BaiduFile 是假网盘里的一个文件。
type BaiduFile struct {
	FSID  int64
	Path  string
	Size  int64
	Mtime int64
	Data  []byte
}

// Baidu 是跑在 httptest 上的假百度网盘开放平台。
//
// 复刻了文档与社区反馈里的真实行为：
//   - xpan/file?method=meta        单路径查询
//   - xpan/file?method=list        单层目录列表（start+limit 分页）
//   - xpan/multimedia?method=listall   递归列表（cursor 分页）
//   - xpan/multimedia?method=filemetas 取 dlink
//   - xpan/nas?method=uinfo        用户信息
//   - /api/quota                   容量
//   - /dlink                       下载（强校验 UA、要求 access_token、支持 Range）
type Baidu struct {
	Files []BaiduFile

	// 行为开关
	SupportRange bool
	RequireUA    bool
	RequireToken bool
	// WebAPI 为 true 时切换成网页版 /api 方言（BDUSS Cookie 鉴权）：
	//   - 路径变成 /api/list、/api/filemetas
	//   - 列表分页用 page 而不是 start
	//   - filemetas 用 target（路径数组）而不是 fsids，响应字段是 info 而不是 list
	//   - 鉴权看 Cookie 头里的 BDUSS，而不是 query 里的 access_token
	//   - 没有 listall 递归接口
	WebAPI bool
	// ExpectUA 指定下载时期望的 User-Agent（空则按模式取默认值）。
	ExpectUA string
	// RepeatLastPage 模拟真实网页版 API 的行为：页码超过 maxPage 后
	// 忽略 page 参数、重复返回第 maxPage 页的内容。
	// 用于验证客户端不会因此无限翻页。
	RepeatLastPage int
	// ListPageCap 单页返回的最大条目数（模拟服务端对 limit 的截断）。
	ListPageCap int
	// MaxTargetLen 模拟真实接口对超长 URL 的处理：
	// target 参数解码后长度超过该值时返回 errno=414（Request-URI Too Large）。
	MaxTargetLen int
	// DLinkExpireOnce 让第一次下载返回 errno=31360，用于测试自动重取 dlink
	DLinkExpireOnce bool
	// ListAllUnsupported 让 listall 返回 errno=3，用于测试回退到逐层遍历
	ListAllUnsupported bool
	// VipType 控制 uinfo 返回的会员类型
	VipType int

	mu             sync.Mutex
	requests       []string
	dlinkServed    int
	refreshedLinks int
	// lastCookie / lastUA 记录最近一次下载请求的鉴权头，供断言使用。
	lastCookie string
	lastUA     string

	srv *httptest.Server
}

// LastCookie 返回最近一次请求携带的 Cookie 头。
func (b *Baidu) LastCookie() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastCookie
}

// LastUserAgent 返回最近一次请求携带的 User-Agent。
func (b *Baidu) LastUserAgent() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastUA
}

// CountRequestsMatching 统计同时匹配路径与查询串片段的请求数。
// 用于区分"预取 dlink"（dlink=1）与"查询元信息"（dlink=0）。
func (b *Baidu) CountRequestsMatching(path, querySubstr string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, r := range b.requests {
		if strings.Contains(r, path) && strings.Contains(r, querySubstr) {
			n++
		}
	}
	return n
}

// CountRequestsTo 统计请求过某个路径的次数（用于验证批量预取效果）。
func (b *Baidu) CountRequestsTo(path string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, r := range b.requests {
		if strings.Contains(r, path) {
			n++
		}
	}
	return n
}

// HasRequestTo 判断是否请求过某个路径。
func (b *Baidu) HasRequestTo(path string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.requests {
		if strings.Contains(r, path) {
			return true
		}
	}
	return false
}

// NewBaidu 创建假网盘。files 里的 Data 为空时会按 Size 生成随机内容。
func NewBaidu(files ...BaiduFile) *Baidu {
	for i := range files {
		if files[i].Data == nil && files[i].Size > 0 {
			files[i].Data = RandomBytes(int(files[i].Size))
		}
		if files[i].Size == 0 && len(files[i].Data) > 0 {
			files[i].Size = int64(len(files[i].Data))
		}
		if files[i].Mtime == 0 {
			files[i].Mtime = 1700000000
		}
	}
	return &Baidu{
		Files:        files,
		SupportRange: true,
		RequireUA:    true,
		RequireToken: true,
		VipType:      0,
	}
}

// URL 启动服务并返回地址。
func (b *Baidu) URL() string {
	if b.srv == nil {
		b.srv = httptest.NewServer(b)
	}
	return b.srv.URL
}

// Close 关闭服务。
func (b *Baidu) Close() {
	if b.srv != nil {
		b.srv.Close()
		b.srv = nil
	}
}

// Requests 返回收到的请求流水。
func (b *Baidu) Requests() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.requests...)
}

// DLinkServeCount 返回 dlink 下载次数。
func (b *Baidu) DLinkServeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dlinkServed
}

// RandomBytes 生成指定长度的随机字节。
func RandomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func (b *Baidu) find(path string) *BaiduFile {
	for i := range b.Files {
		if b.Files[i].Path == path {
			return &b.Files[i]
		}
	}
	return nil
}

func (b *Baidu) findByFSID(fsid int64) *BaiduFile {
	for i := range b.Files {
		if b.Files[i].FSID == fsid {
			return &b.Files[i]
		}
	}
	return nil
}

func (b *Baidu) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	b.requests = append(b.requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
	b.mu.Unlock()

	q := r.URL.Query()
	method := q.Get("method")

	if b.WebAPI {
		b.serveWebAPI(w, r)
		return
	}

	switch {
	case r.URL.Path == "/dlink":
		b.serveDownload(w, r, q)
	case r.URL.Path == "/api/quota":
		b.json(w, `{"errno":0,"total":2205465706496,"used":686653888910,"free":1518811817586,"expire":false,"request_id":12345}`)
	case r.URL.Path == "/rest/2.0/xpan/nas" && method == "uinfo":
		b.json(w, fmt.Sprintf(
			`{"errno":0,"baidu_name":"测试用户","netdisk_name":"test-nd","uk":208281036,"vip_type":%d,"request_id":"999"}`,
			b.VipType))
	case r.URL.Path == "/rest/2.0/xpan/file" && method == "meta":
		b.handleMeta(w, q)
	case r.URL.Path == "/rest/2.0/xpan/file" && method == "list":
		b.handleList(w, q)
	case r.URL.Path == "/rest/2.0/xpan/multimedia" && method == "listall":
		b.handleListAll(w, q)
	case r.URL.Path == "/rest/2.0/xpan/multimedia" && method == "filemetas":
		b.handleFileMetas(w, r, q)
	default:
		b.json(w, fmt.Sprintf(`{"errno":3,"errmsg":"unsupported %s %s"}`, r.URL.Path, method))
	}
}

func (b *Baidu) json(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, body)
}

func (b *Baidu) handleMeta(w http.ResponseWriter, q map[string][]string) {
	p := first(q["path"])
	f := b.find(p)
	if f == nil {
		// 目录：只要存在以它为前缀的文件就算存在
		if !b.isDir(p) {
			b.json(w, `{"errno":-9,"errmsg":"file not exists","request_id":1}`)
			return
		}
		b.json(w, fmt.Sprintf(
			`{"errno":0,"list":[{"fs_id":0,"path":%q,"server_filename":%q,"size":0,"isdir":1,"server_mtime":1700000000}],"request_id":1}`,
			p, baseName(p)))
		return
	}
	b.json(w, fmt.Sprintf(
		`{"errno":0,"list":[{"fs_id":%d,"path":%q,"server_filename":%q,"size":%d,"isdir":0,"md5":"md5-%d","server_mtime":%d,"category":6}],"request_id":1}`,
		f.FSID, f.Path, baseName(f.Path), f.Size, f.FSID, f.Mtime))
}

func (b *Baidu) isDir(p string) bool {
	prefix := strings.TrimSuffix(p, "/") + "/"
	if p == "/" {
		return len(b.Files) > 0
	}
	for _, f := range b.Files {
		if strings.HasPrefix(f.Path, prefix) {
			return true
		}
	}
	return false
}

func (b *Baidu) handleList(w http.ResponseWriter, q map[string][]string) {
	dir := first(q["dir"])
	if dir == "" {
		dir = "/"
	}
	start, _ := strconv.Atoi(first(q["start"]))
	limit, _ := strconv.Atoi(first(q["limit"]))
	if limit <= 0 {
		limit = 1000
	}

	prefix := dir
	if prefix != "/" {
		prefix = strings.TrimSuffix(prefix, "/") + "/"
	}

	var items []string
	seen := map[string]bool{}
	for _, f := range b.Files {
		if !strings.HasPrefix(f.Path, prefix) && dir != "/" {
			continue
		}
		rest := strings.TrimPrefix(f.Path, prefix)
		if dir == "/" {
			rest = strings.TrimPrefix(f.Path, "/")
		}
		if i := strings.Index(rest, "/"); i >= 0 {
			// 子目录：折叠成一个目录条目
			sub := prefix + rest[:i]
			if dir == "/" {
				sub = "/" + rest[:i]
			}
			if !seen[sub] {
				seen[sub] = true
				items = append(items, fmt.Sprintf(
					`{"fs_id":%d,"path":%q,"server_filename":%q,"size":0,"isdir":1,"server_mtime":1700000000}`,
					hashString(sub), sub, baseName(sub)))
			}
			continue
		}
		items = append(items, fmt.Sprintf(
			`{"fs_id":%d,"path":%q,"server_filename":%q,"size":%d,"isdir":0,"md5":"md5-%d","server_mtime":%d,"category":6}`,
			f.FSID, f.Path, baseName(f.Path), f.Size, f.FSID, f.Mtime))
	}

	page := items
	if start > len(items) {
		page = nil
	} else {
		page = items[start:]
		if len(page) > limit {
			page = page[:limit]
		}
	}
	b.json(w, fmt.Sprintf(`{"errno":0,"request_id":1,"list":[%s]}`, strings.Join(page, ",")))
}

func (b *Baidu) handleListAll(w http.ResponseWriter, q map[string][]string) {
	if b.ListAllUnsupported {
		b.json(w, `{"errno":3,"errmsg":"unsupported interface","request_id":1}`)
		return
	}
	dir := first(q["path"])
	start, _ := strconv.Atoi(first(q["start"]))
	limit, _ := strconv.Atoi(first(q["limit"]))
	if limit <= 0 {
		limit = 1000
	}

	prefix := strings.TrimSuffix(dir, "/") + "/"
	if dir == "/" {
		prefix = "/"
	}

	var items []string
	for _, f := range b.Files {
		if dir != "/" && !strings.HasPrefix(f.Path, prefix) {
			continue
		}
		items = append(items, fmt.Sprintf(
			`{"fs_id":%d,"path":%q,"server_filename":%q,"size":%d,"isdir":0,"md5":"md5-%d","server_mtime":%d,"category":6}`,
			f.FSID, f.Path, baseName(f.Path), f.Size, f.FSID, f.Mtime))
	}

	page := items
	if start > len(items) {
		page = nil
	} else {
		page = items[start:]
	}
	hasMore := 0
	cursor := start + len(page)
	if len(page) > limit {
		page = page[:limit]
		cursor = start + limit
		hasMore = 1
	}
	b.json(w, fmt.Sprintf(`{"errno":0,"errmsg":"succ","request_id":"1","cursor":%d,"has_more":%d,"list":[%s]}`,
		cursor, hasMore, strings.Join(page, ",")))
}

func (b *Baidu) handleFileMetas(w http.ResponseWriter, r *http.Request, q map[string][]string) {
	raw := first(q["fsids"])
	raw = strings.Trim(strings.TrimSpace(raw), "[]")
	if raw == "" {
		b.json(w, `{"errno":2,"errmsg":"fsids required","request_id":1}`)
		return
	}
	wantDLink := first(q["dlink"]) == "1"

	var items []string
	for _, idStr := range strings.Split(raw, ",") {
		idStr = strings.TrimSpace(idStr)
		if idStr == "" {
			continue
		}
		fsid, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			continue
		}
		f := b.findByFSID(fsid)
		if f == nil {
			continue
		}
		dlink := ""
		if wantDLink {
			b.mu.Lock()
			b.refreshedLinks++
			b.mu.Unlock()
			dlink = fmt.Sprintf(`,"dlink":%q`, b.URL()+fmt.Sprintf("/dlink?fsid=%d&sign=abc", fsid))
		}
		items = append(items, fmt.Sprintf(
			`{"fs_id":%d,"path":%q,"filename":%q,"size":%d,"isdir":0,"md5":"md5-%d","server_mtime":%d,"category":6%s}`,
			f.FSID, f.Path, baseName(f.Path), f.Size, f.FSID, f.Mtime, dlink))
	}
	b.json(w, fmt.Sprintf(`{"errno":0,"errmsg":"succ","request_id":"1","list":[%s]}`, strings.Join(items, ",")))
}

// expectedUA 返回当前方言下下载请求应当携带的 UA。
func (b *Baidu) expectedUA() string {
	if b.ExpectUA != "" {
		return b.ExpectUA
	}
	if b.WebAPI {
		return "netdisk"
	}
	return "pan.baidu.com"
}

func (b *Baidu) serveDownload(w http.ResponseWriter, r *http.Request, q map[string][]string) {
	b.mu.Lock()
	b.lastCookie = r.Header.Get("Cookie")
	b.lastUA = r.Header.Get("User-Agent")
	b.mu.Unlock()

	if b.RequireUA && r.Header.Get("User-Agent") != b.expectedUA() {
		b.json(w, `{"errno":31326,"show_msg":"hit anti-leech","request_id":1}`)
		return
	}
	if b.WebAPI {
		// 网页版靠 Cookie 鉴权
		if !strings.Contains(r.Header.Get("Cookie"), "BDUSS=") {
			b.json(w, `{"errno":-6,"show_msg":"invalid bduss","request_id":1}`)
			return
		}
	} else if b.RequireToken && first(q["access_token"]) == "" {
		b.json(w, `{"errno":31045,"show_msg":"access_token missing","request_id":1}`)
		return
	}

	b.mu.Lock()
	expire := b.DLinkExpireOnce
	if expire {
		b.DLinkExpireOnce = false
	}
	b.dlinkServed++
	b.mu.Unlock()
	if expire {
		// 文档：dlink 过期时返回 HTTP 200 + JSON 错误体
		b.json(w, `{"errno":31360,"show_msg":"download link expired","request_id":1}`)
		return
	}

	fsid, _ := strconv.ParseInt(first(q["fsid"]), 10, 64)
	f := b.findByFSID(fsid)
	if f == nil {
		b.json(w, `{"errno":-9,"show_msg":"file not found","request_id":1}`)
		return
	}

	size := int64(len(f.Data))
	rng := r.Header.Get("Range")
	if rng != "" && b.SupportRange {
		var start, end int64
		if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err != nil {
			if _, err2 := fmt.Sscanf(rng, "bytes=%d-", &start); err2 != nil {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			end = size - 1
		}
		if start < 0 || start >= size || end >= size || end < start {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		chunk := f.Data[start : end+1]
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(chunk)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(int(size)))
	w.WriteHeader(http.StatusOK)
	w.Write(f.Data)
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

func baseName(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func sumMD5(b []byte) []byte {
	h := md5.Sum(b)
	return h[:]
}

func esc(s string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return s
	}
	return b.String()
}

func hashString(s string) int64 {
	var h int64 = 1469598103934665603
	for _, c := range []byte(s) {
		h ^= int64(c)
		h *= 1099511628211
	}
	if h < 0 {
		h = -h
	}
	return h
}

// ---------------------------------------------------------------------------
// 网页版 /api 方言（BDUSS Cookie 鉴权）
// ---------------------------------------------------------------------------

// serveWebAPI 实现网页版接口。
//
// 与 xpan 的关键差异（这些差异是 BDUSS 模式能否跑通的决定因素）：
//   - /api/list 用 page 分页，参数名 dir
//   - /api/filemetas 用 target（路径 JSON 数组），响应数组字段名是 info
//   - 鉴权看 Cookie 头，不看 access_token
//   - 没有 listall 递归接口
func (b *Baidu) serveWebAPI(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	// 除 dlink 外的接口都要校验 Cookie
	if r.URL.Path != "/dlink" && !strings.Contains(r.Header.Get("Cookie"), "BDUSS=") {
		b.json(w, `{"errno":-6,"errmsg":"identity verify failed","request_id":1}`)
		return
	}

	switch {
	case r.URL.Path == "/dlink":
		b.serveDownload(w, r, q)

	case r.URL.Path == "/api/quota":
		b.json(w, `{"errno":0,"total":2205465706496,"used":686653888910,"free":1518811817586,"expire":false,"request_id":12345}`)

	case r.URL.Path == "/api/gettemplatevariable":
		b.json(w, `{"errno":0,"result":{"username":"测试用户"},"request_id":1}`)

	case r.URL.Path == "/rest/2.0/xpan/nas" && q.Get("method") == "uinfo":
		// 实测发现 xpan 的 uinfo 同样接受 Cookie 鉴权，且结构稳定，
		// 是 Cookie 模式获取账号信息的主路径
		b.json(w, fmt.Sprintf(
			`{"errno":0,"baidu_name":"测试用户","netdisk_name":"测试昵称","uk":722219212,"vip_type":%d,"request_id":"543301033829266133"}`,
			b.VipType))

	case r.URL.Path == "/rest/2.0/membership/user/info":
		// 这个接口在真实环境已失效（返回空 body），保留用于验证回退逻辑
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

	case r.URL.Path == "/api/list":
		b.handleWebList(w, q)

	case r.URL.Path == "/api/filemetas":
		b.handleWebFileMetas(w, q)

	default:
		b.json(w, fmt.Sprintf(`{"errno":3,"errmsg":"unsupported web api %s"}`, r.URL.Path))
	}
}

// handleWebList 实现 /api/list，用 page + limit 分页。
func (b *Baidu) handleWebList(w http.ResponseWriter, q map[string][]string) {
	dir := first(q["dir"])
	if dir == "" {
		dir = "/"
	}
	// 网页版真实行为：按 start 偏移翻页（page 参数会被忽略）
	start, _ := strconv.Atoi(first(q["start"]))
	if start < 0 {
		start = 0
	}
	limit, _ := strconv.Atoi(first(q["limit"]))
	if limit <= 0 {
		limit = 1000
	}

	prefix := dir
	if prefix != "/" {
		prefix = strings.TrimSuffix(prefix, "/") + "/"
	}

	var items []string
	seen := map[string]bool{}
	for _, f := range b.Files {
		if dir != "/" && !strings.HasPrefix(f.Path, prefix) {
			continue
		}
		rest := strings.TrimPrefix(f.Path, prefix)
		if dir == "/" {
			rest = strings.TrimPrefix(f.Path, "/")
		}
		if i := strings.Index(rest, "/"); i >= 0 {
			sub := prefix + rest[:i]
			if dir == "/" {
				sub = "/" + rest[:i]
			}
			if !seen[sub] {
				seen[sub] = true
				items = append(items, fmt.Sprintf(
					`{"fs_id":%d,"path":%q,"server_filename":%q,"size":0,"isdir":1,"server_mtime":%d}`,
					hashString(sub), sub, baseName(sub), f.Mtime))
			}
			continue
		}
		items = append(items, fmt.Sprintf(
			`{"fs_id":%d,"path":%q,"server_filename":%q,"size":%d,"isdir":0,"md5":"md5-%d","server_mtime":%d,"category":6}`,
			f.FSID, f.Path, baseName(f.Path), f.Size, f.FSID, f.Mtime))
	}

	// 模拟"服务端忽略高偏移、重复返回同一批数据"
	if b.RepeatLastPage > 0 {
		if maxStart := (b.RepeatLastPage - 1) * limit; start > maxStart {
			start = maxStart
			if start < 0 {
				start = 0
			}
		}
	}
	if b.ListPageCap > 0 && limit > b.ListPageCap {
		limit = b.ListPageCap
	}

	var pageItems []string
	if start < len(items) {
		end := start + limit
		if end > len(items) {
			end = len(items)
		}
		pageItems = items[start:end]
	}
	b.json(w, fmt.Sprintf(`{"errno":0,"request_id":1,"list":[%s]}`, strings.Join(pageItems, ",")))
}

// handleWebFileMetas 实现 /api/filemetas：用 target 路径数组，响应字段名为 info。
func (b *Baidu) handleWebFileMetas(w http.ResponseWriter, q map[string][]string) {
	raw := first(q["target"])
	if b.MaxTargetLen > 0 && len(raw) > b.MaxTargetLen {
		b.json(w, `{"errno":414,"errmsg":"Request-URI Too Large","request_id":1}`)
		return
	}
	if strings.TrimSpace(raw) == "" {
		b.json(w, `{"errno":2,"errmsg":"target required","request_id":1}`)
		return
	}
	var paths []string
	if err := json.Unmarshal([]byte(raw), &paths); err != nil {
		b.json(w, `{"errno":2,"errmsg":"target must be a JSON array of paths","request_id":1}`)
		return
	}
	wantDLink := first(q["dlink"]) == "1"

	var items []string
	for _, p := range paths {
		f := b.find(p)
		if f == nil {
			continue
		}
		dlink := ""
		if wantDLink {
			b.mu.Lock()
			b.refreshedLinks++
			b.mu.Unlock()
			dlink = fmt.Sprintf(`,"dlink":%q`, b.URL()+fmt.Sprintf("/dlink?fsid=%d&sign=abc", f.FSID))
		}
		items = append(items, fmt.Sprintf(
			`{"errno":0,"fs_id":%d,"path":%q,"server_filename":%q,"size":%d,"isdir":0,"md5":"md5-%d","server_mtime":%d,"category":6%s}`,
			f.FSID, f.Path, baseName(f.Path), f.Size, f.FSID, f.Mtime, dlink))
	}
	// 注意：网页版响应用 info 而不是 list
	b.json(w, fmt.Sprintf(`{"errno":0,"request_id":1,"info":[%s]}`, strings.Join(items, ",")))
}
