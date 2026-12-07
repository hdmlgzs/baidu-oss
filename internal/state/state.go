// Package state 持久化断点续传所需的元数据。
//
// 两类数据，两种存储形态：
//
//  1. UploadSession —— "某个对象正在进行的分片上传"。一个对象一个 JSON 文件，
//     便于并发写入互不干扰、崩溃后单独恢复。文件名是对象键的 SHA-1，
//     避免对象键里的 `/`、中文、超长字符直接落到文件系统上。
//
//  2. Ledger —— "已经成功传完的文件账本"。JSONL 追加写，天然崩溃安全，
//     `sync` 命令据此判断哪些文件可以跳过，不必每次都去 HeadObject。
//
// 之所以不用 SQLite：CLI 场景下状态量不大，纯 JSON 让二进制保持零 CGO 依赖，
// 在 ECS 上 `scp` 过去就能跑。
package state

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// PartRecord 是一个已成功上传的分片。
type PartRecord struct {
	Number int    `json:"n"`
	ETag   string `json:"etag"`
	Size   int64  `json:"size"`
	// CRC64 以十进制字符串保存 uint64，避免 JS/JSON 精度问题。
	CRC64 string `json:"crc64,omitempty"`
}

// UploadSession 描述一个进行中的分片上传，可用于断点续传。
type UploadSession struct {
	ObjectKey string `json:"object_key"`
	Bucket    string `json:"bucket"`
	UploadID  string `json:"upload_id"`
	TotalSize int64  `json:"total_size"`
	PartSize  int64  `json:"part_size"`
	// Fingerprint 标识数据源版本（百度网盘为 fs_id+size+mtime+md5）。
	// 源文件变化时指纹不同，会话必须作废重传。
	Fingerprint string       `json:"fingerprint"`
	Parts       []PartRecord `json:"parts"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// CompletedParts 返回按分片号排序的已完成分片。
func (s *UploadSession) CompletedParts() []PartRecord {
	out := make([]PartRecord, len(s.Parts))
	copy(out, s.Parts)
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out
}

// HasPart 判断某分片是否已上传。
func (s *UploadSession) HasPart(number int) bool {
	for _, p := range s.Parts {
		if p.Number == number {
			return true
		}
	}
	return false
}

// AddPart 幂等地记录一个分片。
func (s *UploadSession) AddPart(p PartRecord) {
	for i, e := range s.Parts {
		if e.Number == p.Number {
			s.Parts[i] = p
			return
		}
	}
	s.Parts = append(s.Parts, p)
}

// BytesUploaded 返回已上传字节数，用于进度展示。
func (s *UploadSession) BytesUploaded() int64 {
	var n int64
	for _, p := range s.Parts {
		n += p.Size
	}
	return n
}

// Store 管理 UploadSession 文件。
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore 创建（必要时初始化）会话目录。
func NewStore(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("state: 目录为空")
	}
	uploads := filepath.Join(dir, "uploads")
	if err := os.MkdirAll(uploads, 0o755); err != nil {
		return nil, fmt.Errorf("state: 创建目录 %s 失败: %w", uploads, err)
	}
	return &Store{dir: uploads}, nil
}

// Dir 返回会话文件目录。
func (s *Store) Dir() string { return s.dir }

func sessionFileName(objectKey string) string {
	sum := sha1.Sum([]byte(objectKey))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (s *Store) path(objectKey string) string {
	return filepath.Join(s.dir, sessionFileName(objectKey))
}

// Load 读取会话；不存在时返回 (nil, nil)。
func (s *Store) Load(objectKey string) (*UploadSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(objectKey)
}

func (s *Store) loadLocked(objectKey string) (*UploadSession, error) {
	raw, err := os.ReadFile(s.path(objectKey))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("state: 读取会话失败: %w", err)
	}
	var sess UploadSession
	if err := json.Unmarshal(raw, &sess); err != nil {
		// 状态文件损坏不应让整个任务失败，视为无会话、重新开始。
		return nil, nil
	}
	if sess.UploadID == "" {
		return nil, nil
	}
	return &sess, nil
}

// Save 原子写入会话。
func (s *Store) Save(sess *UploadSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess.UpdatedAt = time.Now()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = sess.UpdatedAt
	}
	raw, err := json.MarshalIndent(sess, "", "  ")
	if err != nil {
		return fmt.Errorf("state: 序列化会话失败: %w", err)
	}
	return atomicWrite(s.path(sess.ObjectKey), raw)
}

// Delete 删除会话文件（对象传完后调用）。文件不存在不算错误。
func (s *Store) Delete(objectKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.path(objectKey)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("state: 删除会话失败: %w", err)
	}
	return nil
}

// List 返回所有未完成的会话，按更新时间升序。
func (s *Store) List() ([]*UploadSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []*UploadSession
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue
		}
		var sess UploadSession
		if err := json.Unmarshal(raw, &sess); err != nil {
			continue
		}
		out = append(out, &sess)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.Before(out[j].UpdatedAt) })
	return out, nil
}

// atomicWrite 先写临时文件再 rename，保证读到的永远是完整内容。
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("state: 创建临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		tmp.Close()
		os.Remove(tmpName) // rename 成功后是 no-op
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("state: 写入临时文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("state: 同步临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("state: 关闭临时文件失败: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("state: 设置权限失败: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("state: 原子替换 %s 失败: %w", path, err)
	}
	return nil
}

// LedgerEntry 是一条"已完成"记录。
type LedgerEntry struct {
	// Bucket 是目标 bucket。
	//
	// 账本必须按 bucket 隔离：同一个对象键（比如 baidu/2024年9月/xxx.pdf）
	// 在不同 bucket 里是两份互相独立的数据。只按 object_key 索引会导致
	// 换桶后把"还没传到新桶"的文件误判成"已传过"而直接跳过 ——
	// 数据就静默丢了，而且不会有任何报错。
	Bucket      string    `json:"bucket,omitempty"`
	ObjectKey   string    `json:"object_key"`
	SourcePath  string    `json:"source_path,omitempty"`
	FSID        int64     `json:"fs_id,omitempty"`
	Size        int64     `json:"size"`
	ETag        string    `json:"etag,omitempty"`
	CRC64       string    `json:"crc64,omitempty"`
	Fingerprint string    `json:"fingerprint,omitempty"`
	CompletedAt time.Time `json:"completed_at"`
}

// Ledger 是已完成文件的账本，JSONL 追加写。
type Ledger struct {
	path string
	mu   sync.RWMutex
	m    map[string]LedgerEntry
	file *os.File
}

// OpenLedger 打开账本，加载已有记录。
func OpenLedger(dir string) (*Ledger, error) {
	if dir == "" {
		return nil, errors.New("state: 目录为空")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("state: 创建目录 %s 失败: %w", dir, err)
	}
	path := filepath.Join(dir, "ledger.jsonl")
	l := &Ledger{path: path, m: make(map[string]LedgerEntry)}

	f, err := os.OpenFile(path, os.O_RDONLY, 0o644)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("state: 打开账本失败: %w", err)
		}
	} else {
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) == 0 {
				continue
			}
			var e LedgerEntry
			if err := json.Unmarshal(line, &e); err != nil || e.ObjectKey == "" {
				// 跳过损坏行：追加写模式下最后一行可能被截断
				continue
			}
			l.m[ledgerKey(e.Bucket, e.ObjectKey)] = e
		}
	}
	return l, nil
}

// ledgerKey 组合 bucket 与对象键作为账本索引。
//
// 用 \x00 分隔：对象键里允许出现斜杠等字符，但不会出现 NUL，
// 因此不会产生 "a/b + c" 与 "a + b/c" 这类歧义。
func ledgerKey(bucket, objectKey string) string {
	return bucket + "\x00" + objectKey
}

// Get 查询某 bucket 下某对象键的记录。
func (l *Ledger) Get(bucket, objectKey string) (LedgerEntry, bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	e, ok := l.m[ledgerKey(bucket, objectKey)]
	return e, ok
}

// Record 追加一条完成记录。
func (l *Ledger) Record(e LedgerEntry) error {
	if e.ObjectKey == "" {
		return errors.New("state: object_key 不能为空")
	}
	if e.Bucket == "" {
		return errors.New("state: bucket 不能为空（账本必须按 bucket 隔离）")
	}
	if e.CompletedAt.IsZero() {
		e.CompletedAt = time.Now()
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("state: 序列化账本记录失败: %w", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("state: 打开账本失败: %w", err)
	}
	defer f.Close()
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return fmt.Errorf("state: 写入账本失败: %w", err)
	}
	l.m[ledgerKey(e.Bucket, e.ObjectKey)] = e
	return nil
}

// Len 返回账本条目数。
func (l *Ledger) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.m)
}

// Compact 重写账本，去除同一对象键的历史记录。
func (l *Ledger) Compact() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	entries := make([]LedgerEntry, 0, len(l.m))
	for _, e := range l.m {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Bucket != entries[j].Bucket {
			return entries[i].Bucket < entries[j].Bucket
		}
		return entries[i].ObjectKey < entries[j].ObjectKey
	})

	buf := make([]byte, 0, 64*1024)
	for _, e := range entries {
		raw, err := json.Marshal(e)
		if err != nil {
			continue
		}
		buf = append(buf, raw...)
		buf = append(buf, '\n')
	}
	return atomicWrite(l.path, buf)
}
