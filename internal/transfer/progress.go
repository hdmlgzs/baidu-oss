package transfer

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Progress 汇总并渲染多文件并发传输的进度。
//
// 并发场景下给每个文件单独画进度条会互相打架、终端一片混乱，
// 因此这里只做**聚合进度**：总文件数、已完成数、总字节、实时速率、ETA。
// TTY 下用 \r 原地刷新，非 TTY（重定向到日志、CI、systemd）下改为
// 每隔一段时间输出一行，避免产生大量控制字符。
type Progress struct {
	w       io.Writer
	enabled bool
	isTTY   bool

	total      atomic.Int64
	totalBytes atomic.Int64
	done       atomic.Int64
	skipped    atomic.Int64
	failed     atomic.Int64
	bytes      atomic.Int64

	start   time.Time
	mu      sync.Mutex
	lastLen int
	stopped chan struct{}
	once    sync.Once
}

// NewProgress 创建进度汇报器。
func NewProgress(w io.Writer, enabled bool) *Progress {
	if w == nil {
		w = os.Stderr
	}
	p := &Progress{
		w:       w,
		enabled: enabled,
		isTTY:   isTerminal(w),
		start:   time.Now(),
		stopped: make(chan struct{}),
	}
	return p
}

// SetTotal 设置任务总量（扫描完成后调用）。
func (p *Progress) SetTotal(files int, bytes int64) {
	p.total.Store(int64(files))
	p.totalBytes.Store(bytes)
	p.render(true)
}

// AddBytes 累加已传输字节。
func (p *Progress) AddBytes(n int64) {
	if n <= 0 {
		return
	}
	p.bytes.Add(n)
	p.render(false)
}

// FileDone 记录一个文件传输完成。
func (p *Progress) FileDone(bytesSent int64) {
	p.bytes.Add(bytesSent)
	p.done.Add(1)
	p.render(false)
}

// FileSkipped 记录一个文件被跳过。
func (p *Progress) FileSkipped(size int64) {
	p.skipped.Add(1)
	// 跳过的文件不应计入待传字节，否则进度条永远到不了 100%
	p.totalBytes.Add(-size)
	p.render(false)
}

// FileFailed 记录一个文件失败。
func (p *Progress) FileFailed() {
	p.failed.Add(1)
	p.render(false)
}

// Start 启动周期性刷新（非 TTY 模式下这是唯一的输出来源）。
func (p *Progress) Start(interval time.Duration) {
	if !p.enabled {
		return
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-p.stopped:
				return
			case <-t.C:
				p.render(true)
			}
		}
	}()
}

// Finish 停止刷新并输出最终一行。
func (p *Progress) Finish() {
	p.once.Do(func() { close(p.stopped) })
	p.render(true)
	if p.enabled && p.isTTY {
		fmt.Fprintln(p.w)
	}
}

// Snapshot 返回当前进度快照。
func (p *Progress) Snapshot() (done, skipped, failed, total int64, bytes, totalBytes int64, elapsed time.Duration) {
	return p.done.Load(), p.skipped.Load(), p.failed.Load(), p.total.Load(),
		p.bytes.Load(), p.totalBytes.Load(), time.Since(p.start)
}

func (p *Progress) render(force bool) {
	if !p.enabled {
		return
	}

	done := p.done.Load()
	skipped := p.skipped.Load()
	failed := p.failed.Load()
	total := p.total.Load()
	bytes := p.bytes.Load()
	totalBytes := p.totalBytes.Load()
	elapsed := time.Since(p.start)

	finished := done + skipped + failed
	var pct float64
	if total > 0 {
		pct = float64(finished) / float64(total) * 100
	}
	var speed float64
	if secs := elapsed.Seconds(); secs > 0.5 {
		speed = float64(bytes) / secs
	}
	eta := "-"
	if speed > 1 && totalBytes > bytes {
		remain := time.Duration(float64(totalBytes-bytes)/speed) * time.Second
		eta = remain.Round(time.Second).String()
	}

	line := fmt.Sprintf("[%.0f%%] %d/%d 完成, %d 跳过, %d 失败 | %s/%s | %s/s | ETA %s",
		pct, finished, total, skipped, failed,
		humanBytes(bytes), humanBytes(totalBytes), humanBytes(int64(speed)), eta)

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.isTTY {
		// 用空格覆盖上一行的残留字符
		if pad := p.lastLen - len(line); pad > 0 {
			line += strings.Repeat(" ", pad)
		}
		p.lastLen = len(line)
		fmt.Fprintf(p.w, "\r%s", line)
		return
	}
	// 非 TTY：只在强制刷新时输出，并带上时间戳
	if force {
		fmt.Fprintf(p.w, "%s %s\n", time.Now().Format("15:04:05"), line)
	}
}

// humanBytes 把字节数格式化为易读字符串。
func humanBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// HumanBytes 导出给 CLI 使用。
func HumanBytes(n int64) string { return humanBytes(n) }

// isTerminal 粗略判断输出是否为终端。
//
// 不引入额外依赖：优先用 term 包不可用时退化为检查环境变量与文件类型。
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	if os.Getenv("CI") != "" || os.Getenv("NO_COLOR") != "" {
		return false
	}
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}
