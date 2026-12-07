package retry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestBackoff_GrowsAndCaps(t *testing.T) {
	cfg := Config{Base: time.Second, Max: 10 * time.Second, Jitter: 0}

	want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second}
	for i, w := range want {
		if got := cfg.Backoff(i + 1); got != w {
			t.Errorf("Backoff(%d) = %v, 期望 %v", i+1, got, w)
		}
	}
}

// 抖动必须存在，否则并发分片会在同一时刻一起重试形成惊群。
func TestBackoff_JitterProducesVariation(t *testing.T) {
	cfg := Config{Base: 10 * time.Second, Max: time.Minute, Jitter: 0.5}
	seen := map[time.Duration]bool{}
	for i := 0; i < 50; i++ {
		seen[cfg.Backoff(1)] = true
	}
	if len(seen) < 10 {
		t.Errorf("抖动应当产生多样的退避值，实际只有 %d 种", len(seen))
	}
	for d := range seen {
		if d > 10*time.Second || d < 5*time.Second {
			t.Errorf("退避值 %v 超出 [5s,10s] 预期区间", d)
		}
	}
}

func TestDo_StopsOnPermanentError(t *testing.T) {
	cfg := Config{MaxAttempts: 5, Base: time.Millisecond, Max: 2 * time.Millisecond}
	calls := 0
	err := Do(context.Background(), cfg, discardLog(), "test", func(attempt int) error {
		calls++
		return Permanent(errors.New("文件不存在"), "确认路径")
	})
	if err == nil {
		t.Fatal("应当返回错误")
	}
	if calls != 1 {
		t.Errorf("不可重试错误应当立即失败，实际调用了 %d 次", calls)
	}
	if !strings.Contains(err.Error(), "文件不存在") {
		t.Errorf("错误信息应保留原始原因: %v", err)
	}
}

func TestDo_RetriesTransientThenSucceeds(t *testing.T) {
	cfg := Config{MaxAttempts: 4, Base: time.Millisecond, Max: 2 * time.Millisecond}
	calls := 0
	err := Do(context.Background(), cfg, discardLog(), "test", func(attempt int) error {
		calls++
		if attempt < 3 {
			return Transient(io.ErrUnexpectedEOF, "网络抖动")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("第 3 次成功后不应报错: %v", err)
	}
	if calls != 3 {
		t.Errorf("应调用 3 次，实际 %d", calls)
	}
}

func TestDo_GivesUpAfterMaxAttempts(t *testing.T) {
	cfg := Config{MaxAttempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond}
	calls := 0
	err := Do(context.Background(), cfg, discardLog(), "test", func(attempt int) error {
		calls++
		return Transient(errors.New("一直失败"), "")
	})
	if err == nil {
		t.Fatal("耗尽重试次数后应当报错")
	}
	if calls != 3 {
		t.Errorf("应调用 3 次，实际 %d", calls)
	}
	if !strings.Contains(err.Error(), "已重试 3 次") {
		t.Errorf("错误信息应说明重试次数: %v", err)
	}
}

// 未标注的错误默认不可重试：宁可尽早失败让人看到，也不要对着确定性错误空等。
func TestDo_UnknownErrorIsNotRetried(t *testing.T) {
	cfg := Config{MaxAttempts: 5, Base: time.Millisecond}
	calls := 0
	_ = Do(context.Background(), cfg, discardLog(), "test", func(attempt int) error {
		calls++
		return errors.New("没有标注的普通错误")
	})
	if calls != 1 {
		t.Errorf("未标注的错误不应被重试，实际调用 %d 次", calls)
	}
}

func TestDo_RespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cfg := Config{MaxAttempts: 100, Base: time.Second, Max: time.Second}

	calls := 0
	done := make(chan error, 1)
	go func() {
		done <- Do(ctx, cfg, discardLog(), "test", func(attempt int) error {
			calls++
			cancel() // 第一次尝试后就取消
			return Transient(errors.New("失败"), "")
		})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("取消后应当返回错误")
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("应返回 context.Canceled，实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Do 没有及时响应 context 取消（可能卡在退避 sleep 里）")
	}
	if calls > 2 {
		t.Errorf("取消后不应继续尝试，实际调用了 %d 次", calls)
	}
}

func TestDo_AttemptNumberPassedThrough(t *testing.T) {
	cfg := Config{MaxAttempts: 3, Base: time.Millisecond}
	var attempts []int
	_ = Do(context.Background(), cfg, discardLog(), "test", func(attempt int) error {
		attempts = append(attempts, attempt)
		return Transient(errors.New("x"), "")
	})
	for i, a := range attempts {
		if a != i+1 {
			t.Errorf("第 %d 次调用的 attempt 应为 %d，实际 %d", i, i+1, a)
		}
	}
}

func TestError_HintAppearsInMessage(t *testing.T) {
	e := Permanent(fmt.Errorf("errno=20020"), "路径必须在 /apps/<应用名>/ 下")
	if !strings.Contains(e.Error(), "/apps/") {
		t.Errorf("处置建议应出现在错误信息里: %s", e.Error())
	}
	if !errors.Is(e, e.Err) {
		t.Error("应支持 errors.Is/As 解包")
	}
}

func TestIsRetryable(t *testing.T) {
	if !IsRetryable(Transient(errors.New("x"), "")) {
		t.Error("Transient 应可重试")
	}
	if IsRetryable(Permanent(errors.New("x"), "")) {
		t.Error("Permanent 不应可重试")
	}
	if IsRetryable(errors.New("x")) {
		t.Error("未标注错误默认不可重试")
	}
	if IsRetryable(context.Canceled) {
		t.Error("context 取消不应重试")
	}
}

func TestDefault_SaneValues(t *testing.T) {
	cfg := Default(0, 0) // 非法入参也应给出可用默认值
	if cfg.MaxAttempts < 1 {
		t.Errorf("MaxAttempts 应至少为 1，实际 %d", cfg.MaxAttempts)
	}
	if cfg.Base <= 0 {
		t.Errorf("Base 应为正，实际 %v", cfg.Base)
	}
	if cfg.Jitter <= 0 {
		t.Error("默认应带抖动，避免并发重试惊群")
	}
}
