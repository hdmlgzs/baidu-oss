// Package retry 提供带指数退避和抖动的重试原语。
//
// 网盘下载和 OSS 上传都属于"长时间、多分片、随时可能断"的操作，
// 重试必须满足三点：
//   - 只重试真正可恢复的错误（网络抖动、5xx、429、限流），
//     对 404 / 403 / 文件不存在这类确定性错误立即失败，避免白等；
//   - 退避必须带抖动，否则并发分片会在同一时刻一起重试，形成惊群；
//   - 必须响应 context 取消，任务中止时不能卡在 sleep 里。
package retry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"time"
)

// Error 包装一个错误并标注它是否值得重试。
type Error struct {
	Err       error
	Retryable bool
	// Hint 是给用户的处置建议，会出现在最终报错里。
	Hint string
}

func (e *Error) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%v（%s）", e.Err, e.Hint)
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// Transient 标记为可重试错误。
func Transient(err error, format string, args ...any) *Error {
	return &Error{Err: err, Retryable: true, Hint: fmt.Sprintf(format, args...)}
}

// Permanent 标记为不可重试错误。
func Permanent(err error, format string, args ...any) *Error {
	return &Error{Err: err, Retryable: false, Hint: fmt.Sprintf(format, args...)}
}

// IsRetryable 判断错误是否可重试。未标注的错误默认视为不可重试 —— 这是
// 保守选择：宁可尽早失败让人看到，也不要对着一个确定性错误重试十分钟。
func IsRetryable(err error) bool {
	var e *Error
	if errors.As(err, &e) {
		return e.Retryable
	}
	// context 取消/超时永远不重试
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return false
}

// IsCanceled 判断错误链里是否有 context 取消。
func IsCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Config 是重试策略。
type Config struct {
	// MaxAttempts 是包含首次尝试在内的总次数；<=1 表示不重试。
	MaxAttempts int
	// Base 是首次退避间隔。
	Base time.Duration
	// Max 是单次退避上限。
	Max time.Duration
	// Jitter 是抖动比例 [0,1)，实际间隔 = backoff * (1 - Jitter*rand)。
	Jitter float64
	// SlowThreshold 超过该间隔时打印 warn 而非 debug，便于发现持续劣化。
	SlowThreshold time.Duration
}

// Default 返回适合网盘/OSS 场景的默认策略。
func Default(maxAttempts int, base time.Duration) Config {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	if base <= 0 {
		base = 2 * time.Second
	}
	return Config{
		MaxAttempts:   maxAttempts,
		Base:          base,
		Max:           90 * time.Second,
		Jitter:        0.3,
		SlowThreshold: 20 * time.Second,
	}
}

// Backoff 计算第 attempt 次失败后的等待时长（attempt 从 1 开始）。
func (c Config) Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	// 指数增长，封顶
	f := math.Pow(2, float64(attempt-1))
	d := time.Duration(float64(c.Base) * f)
	if c.Max > 0 && d > c.Max {
		d = c.Max
	}
	if d <= 0 {
		return 0
	}
	if c.Jitter > 0 {
		d = time.Duration(float64(d) * (1 - c.Jitter*rand.Float64()))
	}
	if d < 0 {
		d = 0
	}
	return d
}

// Do 执行 fn，按策略重试。what 用于日志标识（例如对象键或分片号）。
// fn 的入参是第几次尝试（从 1 开始）。
func Do(ctx context.Context, cfg Config, log *slog.Logger, what string, fn func(attempt int) error) error {
	if log == nil {
		log = slog.Default()
	}
	if cfg.MaxAttempts < 1 {
		cfg.MaxAttempts = 1
	}

	var lastErr error
	for attempt := 1; attempt <= cfg.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return fmt.Errorf("%w（重试被中断，最后一次错误: %v）", err, lastErr)
			}
			return err
		}

		err := fn(attempt)
		if err == nil {
			if attempt > 1 {
				log.Info("重试后成功", "target", what, "attempt", attempt)
			}
			return nil
		}
		lastErr = err

		if IsCanceled(err) {
			return err
		}
		if !IsRetryable(err) {
			return err
		}
		if attempt == cfg.MaxAttempts {
			break
		}

		wait := cfg.Backoff(attempt)
		lvl := slog.LevelDebug
		if cfg.SlowThreshold > 0 && wait >= cfg.SlowThreshold {
			lvl = slog.LevelWarn
		}
		log.Log(ctx, lvl, "操作失败，准备重试",
			"target", what,
			"attempt", attempt,
			"max_attempts", cfg.MaxAttempts,
			"wait", wait.Round(time.Millisecond).String(),
			"err", err.Error(),
		)

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w（重试等待中被取消，最后一次错误: %v）", ctx.Err(), lastErr)
		case <-timer.C:
		}
	}

	return fmt.Errorf("已重试 %d 次仍失败: %w", cfg.MaxAttempts, lastErr)
}
