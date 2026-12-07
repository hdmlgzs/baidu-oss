package state

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSession_SaveLoadDelete(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	key := "backup/2026/一个很长的中文文件名.zip"

	// 不存在时返回 (nil, nil)，不是错误
	got, err := store.Load(key)
	if err != nil {
		t.Fatalf("读取不存在的会话不应报错: %v", err)
	}
	if got != nil {
		t.Fatal("应当返回 nil")
	}

	sess := &UploadSession{
		ObjectKey: key, Bucket: "bk", UploadID: "up-1",
		TotalSize: 1024, PartSize: 256, Fingerprint: "fp-1",
		Parts: []PartRecord{
			{Number: 1, ETag: `"a"`, Size: 256, CRC64: "111"},
			{Number: 3, ETag: `"c"`, Size: 256, CRC64: "333"},
		},
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	loaded, err := store.Load(key)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if loaded == nil {
		t.Fatal("应能读回刚保存的会话")
	}
	if loaded.UploadID != "up-1" || loaded.TotalSize != 1024 || loaded.Fingerprint != "fp-1" {
		t.Errorf("字段未正确往返: %+v", loaded)
	}
	if len(loaded.Parts) != 2 {
		t.Fatalf("分片数不对: %d", len(loaded.Parts))
	}

	// 对象键里有中文和斜杠，落盘文件名必须是安全的哈希
	files, _ := os.ReadDir(store.Dir())
	if len(files) != 1 {
		t.Fatalf("应有 1 个会话文件，实际 %d", len(files))
	}
	name := files[0].Name()
	if strings.Contains(name, "/") || strings.Contains(name, "zip") {
		t.Errorf("会话文件名应当是哈希，实际 %q", name)
	}
	if filepath.Ext(name) != ".json" {
		t.Errorf("会话文件应为 .json，实际 %q", name)
	}

	// 权限必须是 0600 —— 会话里含 upload_id，不该被同机其它用户读
	st, err := os.Stat(filepath.Join(store.Dir(), name))
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("会话文件权限应为 0600，实际 %04o", perm)
	}

	if err := store.Delete(key); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if after, _ := store.Load(key); after != nil {
		t.Error("删除后不应再读到会话")
	}
	// 重复删除不应报错
	if err := store.Delete(key); err != nil {
		t.Errorf("重复删除不应报错: %v", err)
	}
}

func TestSession_AddPartIdempotent(t *testing.T) {
	s := &UploadSession{}
	s.AddPart(PartRecord{Number: 1, ETag: `"a"`, Size: 100})
	s.AddPart(PartRecord{Number: 1, ETag: `"a2"`, Size: 100}) // 重传同一片
	s.AddPart(PartRecord{Number: 2, ETag: `"b"`, Size: 100})

	if len(s.Parts) != 2 {
		t.Fatalf("同一分片号不应重复记录，实际 %d 条", len(s.Parts))
	}
	if s.Parts[0].ETag != `"a2"` {
		t.Errorf("重传应覆盖旧 ETag，实际 %s", s.Parts[0].ETag)
	}
	if got := s.BytesUploaded(); got != 200 {
		t.Errorf("BytesUploaded = %d, 期望 200", got)
	}
	if !s.HasPart(2) || s.HasPart(99) {
		t.Error("HasPart 判断错误")
	}
}

func TestSession_CompletedPartsSorted(t *testing.T) {
	s := &UploadSession{Parts: []PartRecord{
		{Number: 5}, {Number: 1}, {Number: 3},
	}}
	got := s.CompletedParts()
	want := []int{1, 3, 5}
	for i, w := range want {
		if got[i].Number != w {
			t.Errorf("位置 %d 应为分片 %d，实际 %d", i, w, got[i].Number)
		}
	}
	// 不应改动原切片顺序
	if s.Parts[0].Number != 5 {
		t.Error("CompletedParts 不应修改原始切片")
	}
}

// 状态文件损坏不能让任务失败 —— 视为无会话、重新开始即可。
func TestSession_CorruptFileIsIgnored(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	key := "a/b.bin"
	if err := os.WriteFile(filepath.Join(store.Dir(), sessionFileName(key)),
		[]byte("{ 这不是合法的 JSON "), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load(key)
	if err != nil {
		t.Fatalf("损坏的状态文件不应导致报错: %v", err)
	}
	if got != nil {
		t.Error("损坏的状态文件应被视为不存在")
	}
}

func TestSession_ListSortedByUpdate(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewStore(dir)

	for i, k := range []string{"a.bin", "b.bin", "c.bin"} {
		s := &UploadSession{
			ObjectKey: k, Bucket: "bk", UploadID: "u" + k,
			TotalSize: 100, PartSize: 50,
			CreatedAt: time.Now().Add(time.Duration(i) * time.Hour),
			UpdatedAt: time.Now().Add(time.Duration(i) * time.Hour),
		}
		if err := store.Save(s); err != nil {
			t.Fatal(err)
		}
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("应列出 3 个会话，实际 %d", len(list))
	}
	if list[0].ObjectKey != "a.bin" || list[2].ObjectKey != "c.bin" {
		t.Errorf("应按更新时间升序，实际 %s ... %s", list[0].ObjectKey, list[2].ObjectKey)
	}
}

// 并发写同一个会话文件不能损坏内容，也不能丢分片记录。
func TestSession_ConcurrentSave(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewStore(dir)
	key := "concurrent.bin"

	if err := store.Save(&UploadSession{
		ObjectKey: key, Bucket: "bk", UploadID: "u1",
		TotalSize: 1000, PartSize: 100,
	}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	sess := &UploadSession{ObjectKey: key, Bucket: "bk", UploadID: "u1", TotalSize: 1000, PartSize: 100}
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			mu.Lock()
			sess.AddPart(PartRecord{Number: n, ETag: `"e"`, Size: 100})
			snapshot := *sess
			snapshot.Parts = append([]PartRecord(nil), sess.Parts...)
			mu.Unlock()
			if err := store.Save(&snapshot); err != nil {
				t.Errorf("并发保存失败: %v", err)
			}
		}(i)
	}
	wg.Wait()

	loaded, err := store.Load(key)
	if err != nil {
		t.Fatalf("并发写后读取失败（文件可能损坏）: %v", err)
	}
	if loaded == nil {
		t.Fatal("并发写后会话丢失")
	}
	if len(loaded.Parts) != 20 {
		t.Errorf("应记录 20 个分片，实际 %d", len(loaded.Parts))
	}
}

// ---------------------------------------------------------------------------
// Ledger
// ---------------------------------------------------------------------------

func TestLedger_RecordGetCompact(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l.Len() != 0 {
		t.Fatalf("新账本应为空，实际 %d 条", l.Len())
	}

	if _, ok := l.Get("bk", "nope.bin"); ok {
		t.Error("不存在的键不应命中")
	}

	if err := l.Record(LedgerEntry{
		Bucket:    "bk",
		ObjectKey: "a.bin", Size: 100, Fingerprint: "fp-1", ETag: `"e1"`,
	}); err != nil {
		t.Fatal(err)
	}
	// 同一键再写一次（模拟重传），读取应以最后一条为准
	if err := l.Record(LedgerEntry{
		Bucket:    "bk",
		ObjectKey: "a.bin", Size: 200, Fingerprint: "fp-2", ETag: `"e2"`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.Record(LedgerEntry{Bucket: "bk", ObjectKey: "b.bin", Size: 300}); err != nil {
		t.Fatal(err)
	}

	e, ok := l.Get("bk", "a.bin")
	if !ok {
		t.Fatal("a.bin 应命中")
	}
	if e.Size != 200 || e.Fingerprint != "fp-2" {
		t.Errorf("应以最后一次记录为准，实际 %+v", e)
	}
	if l.Len() != 2 {
		t.Errorf("应有 2 个不同键，实际 %d", l.Len())
	}

	// 重新打开：验证能从磁盘正确恢复，且同键取最后一条
	l2, err := OpenLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Len() != 2 {
		t.Fatalf("重开后应有 2 个键，实际 %d", l2.Len())
	}
	if e2, _ := l2.Get("bk", "a.bin"); e2.Size != 200 {
		t.Errorf("重开后 a.bin 应为最新记录，实际 %+v", e2)
	}

	// 压缩后行数应等于键数
	if err := l2.Compact(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "ledger.jsonl"))
	lines := strings.Count(strings.TrimSpace(string(raw)), "\n") + 1
	if lines != 2 {
		t.Errorf("压缩后应为 2 行，实际 %d 行", lines)
	}
	if l2.Len() != 2 {
		t.Errorf("压缩不应丢数据，实际 %d 条", l2.Len())
	}
}

// 追加写模式下最后一行可能被截断（进程被 kill），读取时必须跳过而不是崩溃。
func TestLedger_ToleratesTruncatedLastLine(t *testing.T) {
	dir := t.TempDir()
	l, _ := OpenLedger(dir)
	if err := l.Record(LedgerEntry{Bucket: "bk", ObjectKey: "good.bin", Size: 1}); err != nil {
		t.Fatal(err)
	}
	// 手工追加一行被截断的 JSON，模拟写入中途被 kill
	f, err := os.OpenFile(filepath.Join(dir, "ledger.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"object_key":"bad.bin","siz`)
	f.Close()

	l2, err := OpenLedger(dir)
	if err != nil {
		t.Fatalf("存在截断行时不应报错: %v", err)
	}
	if l2.Len() != 1 {
		t.Errorf("应只加载 1 条完整记录，实际 %d", l2.Len())
	}
	if _, ok := l2.Get("bk", "good.bin"); !ok {
		t.Error("完整的那条记录应当可用")
	}
}

func TestLedger_RejectsEmptyKey(t *testing.T) {
	dir := t.TempDir()
	l, _ := OpenLedger(dir)
	if err := l.Record(LedgerEntry{Bucket: "bk", ObjectKey: "", Size: 1}); err == nil {
		t.Error("空对象键应当被拒绝")
	}
}

// 账本必须按 bucket 隔离。
//
// 回归背景：早期账本只按 object_key 索引。换 bucket 后同名对象会被判定为
// "已传过"而跳过 —— 新桶里其实一个字节都没有，且不会有任何报错，
// 属于静默丢数据。
func TestLedger_IsolatedByBucket(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenLedger(dir)
	if err != nil {
		t.Fatal(err)
	}

	key := "baidu/2024年9月/方案.pdf"

	// 只在 bucketA 记录完成
	if err := l.Record(LedgerEntry{
		Bucket: "bucketA", ObjectKey: key, Size: 100, Fingerprint: "fp",
	}); err != nil {
		t.Fatal(err)
	}

	// bucketA 命中
	if _, ok := l.Get("bucketA", key); !ok {
		t.Error("bucketA 应当命中")
	}
	// bucketB 必须**不**命中 —— 否则换桶时会静默跳过未传文件
	if _, ok := l.Get("bucketB", key); ok {
		t.Error("bucketB 不应命中 bucketA 的记录（会导致换桶后静默丢数据）")
	}

	// 两个 bucket 各自独立记录同一个对象键
	if err := l.Record(LedgerEntry{
		Bucket: "bucketB", ObjectKey: key, Size: 100, Fingerprint: "fp",
	}); err != nil {
		t.Fatal(err)
	}
	if l.Len() != 2 {
		t.Errorf("同一对象键在两个 bucket 下应是 2 条记录，实际 %d", l.Len())
	}

	// 重开账本后隔离关系仍然成立
	l2, err := OpenLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Len() != 2 {
		t.Errorf("重开后应为 2 条，实际 %d", l2.Len())
	}
	if _, ok := l2.Get("bucketA", key); !ok {
		t.Error("重开后 bucketA 应命中")
	}
	if _, ok := l2.Get("bucketB", key); !ok {
		t.Error("重开后 bucketB 应命中")
	}
}

// 空 bucket 的记录必须被拒绝：它无法确定归属，会污染查询。
func TestLedger_RejectsEmptyBucket(t *testing.T) {
	l, _ := OpenLedger(t.TempDir())
	if err := l.Record(LedgerEntry{ObjectKey: "a.bin", Size: 1}); err == nil {
		t.Error("空 bucket 应被拒绝")
	}
}
