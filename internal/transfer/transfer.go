// Package transfer 编排"百度网盘 → 阿里云 OSS"的转存流程。
//
// 核心思路：文件**不落盘**。从百度 dlink 按分片拉取的字节，直接在内存里
// 交给 OSS 的 UploadPart。这样 ECS 只需要少量内存（分片大小 × 并发数），
// 不需要为大文件预留磁盘，也不产生"下载完再上传"的额外时延。
//
//	百度网盘 ──公网下行──▶ ECS 内存分片 ──OSS 内网上行──▶ OSS Bucket
package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hdmlgzs/baidu-oss/internal/baidu"
	"github.com/hdmlgzs/baidu-oss/internal/config"
	"github.com/hdmlgzs/baidu-oss/internal/ossx"
	"github.com/hdmlgzs/baidu-oss/internal/state"
	"golang.org/x/sync/errgroup"
)

// Manager 是一次转存任务的执行器。
type Manager struct {
	cfg      *config.Config
	bd       *baidu.Client
	dl       *baidu.Downloader
	oss      *ossx.Client
	up       *ossx.Uploader
	sessions *state.Store
	ledger   *state.Ledger
	log      *slog.Logger
	// Out 是 dry-run 等需要给人看的输出的目的地，默认 os.Stdout。
	// 抽出来是为了让测试可以丢弃，不污染测试日志。
	Out io.Writer

	Progress *Progress
}

// NewManager 构造执行器。
func NewManager(cfg *config.Config, bd *baidu.Client, dl *baidu.Downloader,
	oc *ossx.Client, up *ossx.Uploader, sessions *state.Store, ledger *state.Ledger,
	log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{
		cfg: cfg, bd: bd, dl: dl, oss: oc, up: up,
		sessions: sessions, ledger: ledger, log: log,
		Out:      os.Stdout,
		Progress: NewProgress(nil, cfg.Log.Progress),
	}
}

// OSSDecision 返回本次任务实际使用的 endpoint 决策，供 CLI 向用户解释。
func (m *Manager) OSSDecision() ossx.EndpointDecision { return m.oss.Decision }

// BucketName 返回目标 bucket 名。
func (m *Manager) BucketName() string { return m.oss.BucketName }

// Request 描述一次转存任务。
type Request struct {
	// SrcPath 网盘源路径（文件或目录）。
	SrcPath string
	// Recursive 是否递归处理目录。
	Recursive bool

	// DestBucket / DestPrefix 来自 oss://bucket/prefix 解析结果。
	DestBucket string
	DestPrefix string

	// DryRun 只列出将要做什么，不实际传输。
	DryRun bool
	// SkipExisting 若 OSS 已存在同名同大小对象则跳过（sync 语义）。
	SkipExisting bool
	// Overwrite 与 SkipExisting 互斥：强制重传。
	Overwrite bool

	// UseListAll 递归遍历时是否优先用 listall 接口。
	UseListAll bool
	// MinMtime 只处理修改时间晚于该 Unix 秒的文件（0 表示不过滤）。
	MinMtime int64

	Include []string
	Exclude []string
	MinSize int64
	MaxSize int64

	// BudgetBytes 是本次任务的传输字节预算；达到后停止接受新文件。
	//
	// 用于"先搬 1TB 看看"这类场景：不设预算就只能按目录为单位下手，
	// 单个目录可能远大于剩余额度，容易超额。
	//
	// ⚠️ 并发下可能略微超额（最多 concurrency 个文件），这是刻意的取舍 ——
	// 要求绝对精确就得把并发降到 1，吞吐会掉一个数量级。
	BudgetBytes int64

	AbortOnError bool
}

// Failure 记录一个失败的文件。
type Failure struct {
	SrcPath   string
	ObjectKey string
	Size      int64
	Err       error
}

func (f Failure) Error() string {
	return fmt.Sprintf("%s → %s: %v", f.SrcPath, f.ObjectKey, f.Err)
}

// Summary 是任务汇总。
type Summary struct {
	Planned          int
	Succeeded        int
	Skipped          int
	Failed           int
	BytesPlanned     int64
	BytesTransferred int64
	Elapsed          time.Duration
	Failures         []Failure
	// BudgetReached 表示因达到字节预算而提前停止（不是错误）。
	BudgetReached bool
	// BudgetBytes 是本次设定的预算（0 表示不限）。
	BudgetBytes int64
}

// AverageSpeed 返回平均速率（字节/秒）。
func (s *Summary) AverageSpeed() float64 {
	if secs := s.Elapsed.Seconds(); secs > 0 {
		return float64(s.BytesTransferred) / secs
	}
	return 0
}

// maxPlannedFiles 是内存中保存待传清单的上限提示阈值。
const maxPlannedFiles = 200000

// Run 执行转存任务。
func (m *Manager) Run(ctx context.Context, req Request) (*Summary, error) {
	start := time.Now()

	if req.SkipExisting && req.Overwrite {
		return nil, errors.New("skip-existing 与 overwrite 不能同时开启")
	}
	if req.DestBucket != "" && req.DestBucket != m.oss.BucketName {
		return nil, fmt.Errorf(
			"目标 bucket %q 与配置的 oss.bucket %q 不一致；"+
				"请在配置或 --bucket 中统一，本工具一次任务只写一个 bucket",
			req.DestBucket, m.oss.BucketName)
	}

	// 1. 解析源
	srcEntry, err := m.bd.Stat(ctx, req.SrcPath)
	if err != nil {
		return nil, fmt.Errorf("无法访问网盘路径 %s: %w", req.SrcPath, err)
	}
	if srcEntry.IsDirectory() && !req.Recursive {
		return nil, fmt.Errorf("%s 是目录，请加 -r/--recursive 递归转存", reqEntryPath(srcEntry, req.SrcPath))
	}

	// 2. 收集待传清单
	mode := ClassifyDest(req.DestPrefix, req.Recursive)
	srcRoot := srcEntry.Path
	if srcRoot == "" {
		srcRoot = NormalizeNetdiskPath(req.SrcPath)
	}

	files, err := m.collect(ctx, *srcEntry, req)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		m.log.Warn("没有符合条件的文件需要传输", "src", req.SrcPath)
		return &Summary{Elapsed: time.Since(start)}, nil
	}
	if len(files) > maxPlannedFiles {
		m.log.Warn("待传文件数非常多，已加载到内存", "count", len(files))
	}

	var totalBytes int64
	for _, f := range files {
		totalBytes += f.entry.Size
	}
	sort.Slice(files, func(i, j int) bool { return files[i].entry.Path < files[j].entry.Path })

	m.log.Info("开始转存",
		"src", req.SrcPath,
		"dest", fmt.Sprintf("oss://%s/%s", m.oss.BucketName, req.DestPrefix),
		"files", len(files),
		"total_size", humanBytes(totalBytes),
		"endpoint", m.oss.Decision.Resolved,
		"internal", m.oss.Decision.Internal,
		"concurrency", m.cfg.Transfer.Concurrency,
		"part_size", humanBytes(m.cfg.PartSize()),
		"dry_run", req.DryRun)

	if req.DryRun {
		return m.dryRun(files, mode, srcRoot, req, start)
	}

	// 预过滤：先用账本剔除已完成的文件，再预取 dlink。
	//
	// ⚠️ 顺序很重要。原实现先对**全部**文件预取，之后才在传输时逐个判断跳过。
	// 于是重跑一个已完成的目录，会白白预取几万个必然被跳过的 dlink ——
	// 实测 81,906 个文件的目录预取要 1h40m，而该目录早已传完，纯属空等。
	// 账本查询是纯本地的，先过滤能把重跑的开销降到接近零。
	plannedTotal := len(files)
	files, preSkipped, _ := m.filterCompleted(files, req, mode, srcRoot)

	// 批量预取 dlink：把小文件场景下最贵的"每文件一次 API"摊薄到 1/100。
	// 放在 dry-run 之后 —— 只预览时没必要打扰百度接口。
	m.prefetchDLinks(ctx, files)

	// 3. 并发传输
	// 进度分母用**过滤前**的总数，否则重跑时进度条会从 100% 起跳。
	m.Progress.SetTotal(plannedTotal, totalBytes)
	for i := 0; i < preSkipped; i++ {
		m.Progress.FileSkipped(0)
	}
	m.Progress.Start(5 * time.Second)
	defer m.Progress.Finish()

	var (
		mu      sync.Mutex
		summary = &Summary{
			Planned: plannedTotal, BytesPlanned: totalBytes,
			Skipped:     preSkipped,
			BudgetBytes: req.BudgetBytes,
		}
		firstErr error
		// reserved 是"已预占"的字节数（含正在进行中的文件）。
		// 预占而不是事后统计，是为了让并发场景下也能尽早停止，
		// 否则所有 goroutine 会一起冲过预算线。
		reserved int64
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(m.cfg.Transfer.Concurrency)

	for i := range files {
		item := files[i]
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}

			// --- 预算预占 ---
			mu.Lock()
			overBudget := false
			if req.BudgetBytes > 0 {
				if reserved >= req.BudgetBytes {
					overBudget = true
				} else {
					reserved += item.entry.Size
				}
			}
			if overBudget {
				summary.BudgetReached = true
			}
			mu.Unlock()
			if overBudget {
				// 预算已用尽：跳过剩余文件，不算失败也不算跳过（不进统计分母干扰进度）
				return nil
			}

			res, err := m.transferOne(gctx, req, item, mode, srcRoot)

			mu.Lock()
			switch {
			case err == nil && res != nil && res.skipped:
				summary.Skipped++
				m.Progress.FileSkipped(item.entry.Size)
			case err == nil:
				summary.Succeeded++
				summary.BytesTransferred += res.result.Uploaded
			default:
				summary.Failed++
				f := Failure{SrcPath: item.entry.Path, Size: item.entry.Size, Err: err}
				if res != nil {
					f.ObjectKey = res.key
				}
				summary.Failures = append(summary.Failures, f)
				m.Progress.FileFailed()
				m.log.Error("文件转存失败",
					"src", item.entry.Path, "key", f.ObjectKey, "err", err)
				if firstErr == nil {
					firstErr = err
				}
			}
			mu.Unlock()

			if err != nil && req.AbortOnError {
				return err
			}
			return nil
		})
	}

	waitErr := g.Wait()
	summary.Elapsed = time.Since(start)

	if waitErr != nil && req.AbortOnError {
		return summary, fmt.Errorf("任务因错误中止（abort-on-error）: %w", waitErr)
	}
	if summary.Failed > 0 {
		return summary, fmt.Errorf("%d 个文件转存失败（详见日志与下方汇总）", summary.Failed)
	}
	return summary, nil
}

// transferResult 是单文件结果。
type transferResult struct {
	key     string
	skipped bool
	result  *ossx.Result
}

// fileItem 是待传清单里的一项。
type fileItem struct {
	entry baidu.FileEntry
	// meta 是**批量预取**到的 dlink 元信息。
	//
	// 为什么必须预取：filemetas 接口支持一次传 100 个 fs_id，
	// 而逐个文件单独取 dlink 在"小文件多"的目录上会成为主要瓶颈 ——
	// 实测某个 7 万文件的批次里，逐个取 dlink 按 qps=3 要 6.6 小时，
	// 批量预取后只需几分钟。同时这也大幅降低触发百度风控的概率。
	meta *baidu.FileEntry
}

// collect 收集待传文件清单并应用过滤规则。
func (m *Manager) collect(ctx context.Context, src baidu.FileEntry, req Request) ([]fileItem, error) {
	var (
		mu    sync.Mutex
		items []fileItem
	)

	add := func(e baidu.FileEntry) bool {
		if e.IsDirectory() {
			return true
		}
		if !m.accept(e, req, src.Path) {
			return true
		}
		mu.Lock()
		items = append(items, fileItem{entry: e})
		n := len(items)
		mu.Unlock()
		if n%500 == 0 {
			m.log.Debug("扫描进度", "found", n)
		}
		return true
	}

	if !src.IsDirectory() {
		add(src)
		return items, nil
	}

	opt := baidu.WalkOptions{
		UseListAll:  req.UseListAll,
		IncludeDirs: false,
		MinMtime:    req.MinMtime,
		Order:       baidu.OrderName,
	}
	m.log.Info("正在扫描网盘目录", "dir", src.Path, "use_listall", req.UseListAll)
	if err := m.bd.Walk(ctx, src.Path, opt, func(e baidu.FileEntry) error {
		if !add(e) {
			return errors.New("stop")
		}
		return nil
	}); err != nil {
		// 只有在"一个文件都没扫到"时才真正失败；部分子目录失败时
		// 保留已找到的清单继续传，避免因为一个偶发错误丢掉整棵目录树。
		if len(items) == 0 {
			return nil, fmt.Errorf("扫描目录 %s 失败: %w", src.Path, err)
		}
		m.log.Warn("目录扫描不完整，将先传输已发现的部分",
			"dir", src.Path, "found", len(items), "err", err.Error())
	}

	m.log.Info("扫描完成", "dir", src.Path, "matched", len(items))
	return items, nil
}

// accept 应用 include/exclude/size 过滤。
func (m *Manager) accept(e baidu.FileEntry, req Request, srcRoot string) bool {
	name := e.FileName()
	if name == "" {
		name = path.Base(e.Path)
	}
	rel, err := RelativePath(srcRoot, e.Path)
	if err != nil {
		rel = name
	}

	if len(req.Include) > 0 && !MatchAny(req.Include, rel, name) {
		return false
	}
	if MatchAny(req.Exclude, rel, name) {
		return false
	}
	if req.MinSize > 0 && e.Size < req.MinSize {
		return false
	}
	if req.MaxSize > 0 && e.Size > req.MaxSize {
		return false
	}
	return true
}

// filterCompleted 用账本剔除已完成的条目，并把它们直接计入"跳过"。
//
// 只做本地账本判断，不发任何网络请求：远端 HEAD 校验仍留在 transferOne 里，
// 因为那需要逐对象的网络往返，放在这里会把预过滤本身变成瓶颈。
func (m *Manager) filterCompleted(files []fileItem, req Request, mode DestMode, srcRoot string) (kept []fileItem, skipped int, skippedBytes int64) {
	if !req.SkipExisting || req.Overwrite || m.ledger == nil {
		return files, 0, 0
	}

	kept = make([]fileItem, 0, len(files))
	for _, it := range files {
		key, err := m.objectKeyFor(req, it.entry, mode, srcRoot)
		if err != nil {
			kept = append(kept, it) // 键算不出来就交给传输阶段报错
			continue
		}
		if le, ok := m.ledger.Get(m.oss.BucketName, key); ok &&
			le.Fingerprint == it.entry.Fingerprint() && le.Size == it.entry.Size {
			skipped++
			skippedBytes += it.entry.Size
			continue
		}
		kept = append(kept, it)
	}

	if skipped > 0 {
		m.log.Info("账本预过滤：已完成的文件无需再取下载链接",
			"skipped", skipped, "remaining", len(kept),
			"skipped_size", humanBytes(skippedBytes))
	}
	return kept, skipped, skippedBytes
}

// prefetchDLinks 批量预取 dlink，每批 100 个（接口上限）。
//
// 预取失败不致命：对应的文件会退回"逐个实时取"的老路径，
// 只是慢一些，不会中断任务。
func (m *Manager) prefetchDLinks(ctx context.Context, items []fileItem) {
	const batch = 100
	total := len(items)
	if total == 0 {
		return
	}

	start := time.Now()
	okCount := 0
	for i := 0; i < total; i += batch {
		end := i + batch
		if end > total {
			end = total
		}

		targets := make([]baidu.DLinkTarget, 0, end-i)
		for _, it := range items[i:end] {
			if it.entry.Size <= 0 {
				continue // 空文件不需要 dlink
			}
			targets = append(targets, baidu.DLinkTarget{FSID: it.entry.FSID, Path: it.entry.Path})
		}
		if len(targets) == 0 {
			continue
		}

		metas, err := m.bd.DLinks(ctx, targets)
		if err != nil {
			m.log.Warn("批量预取 dlink 失败，该批将退回逐个获取",
				"batch_start", i, "batch_size", len(targets), "err", err)
			continue
		}

		// 按路径建立索引：BDUSS 模式下网页接口以 path 为准，
		// 而不同接口返回的 fs_id 偶有改写，用 path 更稳。
		byPath := make(map[string]*baidu.FileEntry, len(metas))
		byFSID := make(map[int64]*baidu.FileEntry, len(metas))
		for k := range metas {
			mm := &metas[k]
			if mm.Path != "" {
				byPath[mm.Path] = mm
			}
			if mm.FSID != 0 {
				byFSID[mm.FSID] = mm
			}
		}
		for j := i; j < end; j++ {
			if items[j].entry.Size <= 0 {
				continue
			}
			if mm, found := byPath[items[j].entry.Path]; found {
				items[j].meta = mm
				okCount++
			} else if mm, found := byFSID[items[j].entry.FSID]; found {
				items[j].meta = mm
				okCount++
			}
		}
	}

	m.log.Info("dlink 预取完成",
		"files", total, "prefetched", okCount,
		"batches", (total+batch-1)/batch,
		"elapsed", time.Since(start).Round(time.Second).String())
}

// transferOne 处理单个文件。
// objectKeyFor 计算某条目对应的对象键。
// 抽出来是为了让"预过滤"和"实际传输"用完全一致的键推导逻辑。
func (m *Manager) objectKeyFor(req Request, e baidu.FileEntry, mode DestMode, srcRoot string) (string, error) {
	name := e.FileName()
	if name == "" {
		name = path.Base(e.Path)
	}
	rel, err := RelativePath(srcRoot, e.Path)
	if err != nil {
		// 单文件模式下 rel 就是文件名
		rel = name
	}
	return BuildObjectKey(m.cfg.OSS.Prefix, req.DestPrefix, rel, mode, name)
}

func (m *Manager) transferOne(ctx context.Context, req Request, item fileItem,
	mode DestMode, srcRoot string) (*transferResult, error) {
	e := item.entry

	key, err := m.objectKeyFor(req, e, mode, srcRoot)
	if err != nil {
		return &transferResult{key: key}, err
	}

	fingerprint := e.Fingerprint()

	// --- 跳过判断 ---
	if req.SkipExisting && !req.Overwrite {
		if le, ok := m.ledger.Get(m.oss.BucketName, key); ok && le.Fingerprint == fingerprint && le.Size == e.Size {
			m.log.Debug("账本命中，跳过", "key", key)
			return &transferResult{key: key, skipped: true}, nil
		}
		info, herr := m.oss.Head(ctx, key)
		if herr != nil {
			m.log.Debug("检查远端对象失败，将继续传输", "key", key, "err", herr)
		} else if info != nil && info.Size == e.Size {
			m.log.Info("OSS 已存在同名同大小对象，跳过",
				"key", key, "size", humanBytes(info.Size))
			_ = m.ledger.Record(state.LedgerEntry{
				Bucket:      m.oss.BucketName,
				ObjectKey:   key,
				SourcePath:  e.Path,
				FSID:        e.FSID,
				Size:        e.Size,
				ETag:        info.ETag,
				CRC64:       info.CRC64,
				Fingerprint: fingerprint,
			})
			return &transferResult{key: key, skipped: true}, nil
		}
	}

	// --- 准备数据源 ---
	var src ossx.PartSource
	size := e.Size

	if size > 0 {
		// 优先用批量预取的结果；没有则退回实时获取（例如预取失败的那几批）
		var meta *baidu.FileEntry
		if item.meta != nil && item.meta.DLink != "" {
			meta = item.meta
		} else {
			// path 一并传入：BDUSS 模式走网页版接口，只认路径不认 fs_id
			fresh, derr := m.bd.DLink(ctx, e.FSID, e.Path)
			if derr != nil {
				return &transferResult{key: key}, fmt.Errorf("获取下载链接失败: %w", derr)
			}
			meta = fresh
		}
		if meta.Size > 0 && meta.Size != size {
			m.log.Warn("文件大小与列表信息不一致，以 filemetas 为准",
				"path", e.Path, "list_size", size, "meta_size", meta.Size)
			size = meta.Size
			e.Size = meta.Size
			fingerprint = e.Fingerprint()
		}
		if meta.MD5 != "" {
			e.MD5 = meta.MD5
		}

		fs := baidu.NewFileSource(m.dl, *meta)
		// 只有会走**分片上传**的文件才值得探测 Range 能力。
		//
		// 小文件走单次 PutObject + 顺序流，根本不需要 Range；而探测是一次
		// 真实的 1KB 下载请求。在 7 万个小文件的批次上，这就是 7 万次
		// 多余请求 —— 既拖慢速度，又显著增加触发百度风控的概率。
		if size > m.cfg.PartSize() {
			if perr := fs.Probe(ctx); perr != nil {
				return &transferResult{key: key}, fmt.Errorf("下载链路探测失败: %w", perr)
			}
			if !fs.CanRandomRead() {
				m.log.Info("该文件不支持 Range 分段，将以单流顺序传输（速度受限于单连接）",
					"path", e.Path)
			}
		}
		src = fs
	}

	// --- 上传 ---
	// reported 记录"已经上报给进度条的字节数"。
	//
	// ⚠️ 必须用原子操作 + CAS：并发分片上传时，多个 goroutine 会同时回调
	// OnProgress。而且回调到达顺序与 uploaded 的累加顺序不一定一致
	// （A 先 Add 但 B 先回调），所以这里用 CAS 循环保证只单调递增地上报，
	// 既不会漏计也不会重复计。
	var reported atomic.Int64
	params := ossx.Params{
		ObjectKey:   key,
		Size:        size,
		Fingerprint: fingerprint,
		Source:      src,
		Meta: ossx.ObjectMeta{
			StorageClass:         m.cfg.OSS.StorageClass,
			ServerSideEncryption: m.cfg.OSS.ServerSideEncryption,
			Extra: map[string]string{
				"source":         "baidu-netdisk",
				"source-path":    e.Path,
				"source-fs-id":   strconv.FormatInt(e.FSID, 10),
				"source-mtime":   strconv.FormatInt(e.MTime(), 10),
				"transferred-by": "baidu-oss",
				"transferred-at": time.Now().UTC().Format(time.RFC3339),
			},
		},
		OnProgress: func(done, _ int64) {
			for {
				prev := reported.Load()
				if done <= prev {
					return // 已经上报过更大的值（回调乱序到达），跳过
				}
				if reported.CompareAndSwap(prev, done) {
					m.Progress.AddBytes(done - prev)
					return
				}
			}
		},
	}

	res, err := m.up.Upload(ctx, params)
	if err != nil {
		return &transferResult{key: key}, err
	}

	if remaining := size - reported.Load(); remaining > 0 {
		m.Progress.AddBytes(remaining)
	}

	// --- 记账 ---
	if lerr := m.ledger.Record(state.LedgerEntry{
		Bucket:      m.oss.BucketName,
		ObjectKey:   key,
		SourcePath:  e.Path,
		FSID:        e.FSID,
		Size:        size,
		ETag:        res.ETag,
		CRC64:       strconv.FormatUint(res.CRC64, 10),
		Fingerprint: fingerprint,
	}); lerr != nil {
		m.log.Warn("写入完成账本失败", "key", key, "err", lerr)
	}

	m.log.Info("文件转存完成",
		"src", e.Path, "key", key, "size", humanBytes(size),
		"method", res.Method, "parts", res.Parts,
		"resumed_parts", res.Resumed,
		"uploaded", humanBytes(res.Uploaded),
		"elapsed", res.Elapsed.Round(time.Millisecond).String())

	return &transferResult{key: key, result: res}, nil
}

// dryRun 只打印计划，不实际传输。
func (m *Manager) dryRun(files []fileItem, mode DestMode, srcRoot string,
	req Request, start time.Time) (*Summary, error) {

	s := &Summary{Planned: len(files)}
	out := m.Out
	if out == nil {
		out = os.Stdout
	}
	fmt.Fprintf(out, "%-6s %-12s %s\n", "序号", "大小", "源 → 目标")
	for i, f := range files {
		name := f.entry.FileName()
		if name == "" {
			name = path.Base(f.entry.Path)
		}
		rel, err := RelativePath(srcRoot, f.entry.Path)
		if err != nil {
			rel = name
		}
		key, kerr := BuildObjectKey(m.cfg.OSS.Prefix, req.DestPrefix, rel, mode, name)
		if kerr != nil {
			fmt.Fprintf(out, "%-6d %-12s %s → <键生成失败: %v>\n", i+1, humanBytes(f.entry.Size), f.entry.Path, kerr)
			s.Failed++
			continue
		}
		s.BytesPlanned += f.entry.Size
		s.Succeeded++
		fmt.Fprintf(out, "%-6d %-12s %s\n", i+1, humanBytes(f.entry.Size),
			fmt.Sprintf("%s  →  oss://%s/%s", f.entry.Path, m.oss.BucketName, key))
	}
	s.Elapsed = time.Since(start)
	fmt.Fprintf(out, "\n[dry-run] 共 %d 个文件，合计 %s，未执行任何传输。\n",
		s.Planned, humanBytes(s.BytesPlanned))
	return s, nil
}

func reqEntryPath(e *baidu.FileEntry, fallback string) string {
	if e != nil && e.Path != "" {
		return e.Path
	}
	return fallback
}
