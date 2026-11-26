package ormx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

const (
	defaultMaxRetries    = 3
	defaultRetryBaseWait = 5 * time.Millisecond
	defaultRetryMaxWait  = 50 * time.Millisecond
)

// ErrNilTxFunc 表示向 WithTx 传入了 nil 事务函数；可用 errors.Is 判定。
var ErrNilTxFunc = errors.New("ormx: nil transaction function")

// TxRetryEvent 描述一次事务死锁重试事件。
type TxRetryEvent struct {
	ClientName string
	Attempt    int
	MaxRetries int
	Wait       time.Duration
	Err        error
}

// TxRetryObserver 在每次事务重试等待前被调用，用于观测重试事件（如记录日志、上报指标）。
type TxRetryObserver func(ctx context.Context, event TxRetryEvent)

// TxOption 配置事务重试行为。
type TxOption func(*txOptions)

type txOptions struct {
	maxRetries    int
	retryBaseWait time.Duration
	retryMaxWait  time.Duration
}

func defaultTxOptions() txOptions {
	return txOptions{
		maxRetries:    defaultMaxRetries,
		retryBaseWait: defaultRetryBaseWait,
		retryMaxWait:  defaultRetryMaxWait,
	}
}

// WithMaxRetries 设置死锁后的最大重试次数。
// 设为 0 表示禁用重试。默认值：3。
func WithMaxRetries(n int) TxOption {
	return func(o *txOptions) {
		if n >= 0 {
			o.maxRetries = n
		}
	}
}

// WithRetryBaseWait 设置指数退避的基础等待时间。
// 默认值：5ms。
func WithRetryBaseWait(d time.Duration) TxOption {
	return func(o *txOptions) {
		if d > 0 {
			o.retryBaseWait = d
		}
	}
}

// WithRetryMaxWait 设置单次重试退避的最大等待时间。
// 默认值：50ms。
func WithRetryMaxWait(d time.Duration) TxOption {
	return func(o *txOptions) {
		if d > 0 {
			o.retryMaxWait = d
		}
	}
}

// WithTx 在事务中执行 fn：fn 返回 nil 则提交，返回 error 则回滚。
// 遇到 MySQL 死锁（1213）或锁等待超时（1205）时按带抖动的指数退避自动重试，
// 重试行为可通过 TxOption 调整；fn 为 nil 时返回错误。
// 回滚失败时保留回调与回滚两个错误并立即返回，不再重试。
// 由于会重试，fn 可能被多次调用，必须可重入且幂等（不要依赖闭包外的一次性副作用）。
// 若 fn 发生 panic 或调用 runtime.Goexit，事务会先回滚，随后继续传播 panic 或退出 goroutine。
func (c *Client) WithTx(
	ctx context.Context, opts *sql.TxOptions, fn func(tx *gorm.DB) error, txOpts ...TxOption,
) error {
	if fn == nil {
		return ErrNilTxFunc
	}

	// 入口统一标准化，保证重试等待、observer 回调等全部下游路径拿到非 nil ctx。
	ctx = normalizeContext(ctx)

	// 快路径：未传 TxOption 时直接使用编译期默认值，只在死锁时重试，避免额外分配
	// （opt(&retryOpts) 会让 retryOpts 逃逸到堆，基准实测多 1 次分配）。
	if len(txOpts) == 0 {
		return c.withTxRetry(ctx, opts, fn, defaultMaxRetries, defaultRetryBaseWait, defaultRetryMaxWait)
	}

	retryOpts := defaultTxOptions()
	for _, opt := range txOpts {
		if opt != nil {
			opt(&retryOpts)
		}
	}
	return c.withTxRetry(ctx, opts, fn, retryOpts.maxRetries, retryOpts.retryBaseWait, retryOpts.retryMaxWait)
}

func (c *Client) withTxRetry(
	ctx context.Context, opts *sql.TxOptions, fn func(tx *gorm.DB) error,
	maxRetries int, baseWait, maxWait time.Duration,
) error {
	// 先执行、再按 attempt 判断是否重试；用 attempt >= maxRetries 退出，
	// 避免 maxRetries+1 在极大值时整数溢出导致循环零次、静默跳过事务。
	var lastErr error
	for attempt := 0; ; attempt++ {
		var retryable bool
		retryable, lastErr = c.execTx(ctx, opts, fn)
		if lastErr == nil {
			return nil
		}
		if !retryable {
			return lastErr
		}
		if attempt >= maxRetries {
			return lastErr
		}
		// 检测到死锁后进行带抖动的退避重试。
		sleep := retryBackoff(attempt, baseWait, maxWait)
		if observer := c.config.TxRetryObserver; observer != nil {
			observer(ctx, TxRetryEvent{
				ClientName: c.effectiveName(),
				Attempt:    attempt + 1,
				MaxRetries: maxRetries,
				Wait:       sleep,
				Err:        lastErr,
			})
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(lastErr, ctx.Err())
		case <-timer.C:
		}
	}
}

// WithReadTx 在只读事务中执行 fn，重试行为与 WithTx 的默认值一致。
func (c *Client) WithReadTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return c.WithTx(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

// Transaction 在事务中执行 fn，等价于 WithTx(ctx, nil, fn, txOpts...)，
// 是最常见调用（默认事务选项）的便捷入口：提交/回滚、死锁自动重试与
// panic 回滚后原样上抛的语义均见 WithTx。需要指定 *sql.TxOptions
// （隔离级别、只读）时用 WithTx；只读事务另有便捷入口 WithReadTx。
func (c *Client) Transaction(ctx context.Context, fn func(tx *gorm.DB) error, txOpts ...TxOption) error {
	return c.WithTx(ctx, nil, fn, txOpts...)
}

// execTx 执行单次事务尝试。ctx 已在 WithTx 入口标准化，必定非 nil。
func (c *Client) execTx(
	ctx context.Context, opts *sql.TxOptions, fn func(tx *gorm.DB) error,
) (retryable bool, err error) {
	txDB := c.db.WithContext(ctx)
	// GORM 的 Begin 对 nil *sql.TxOptions 与不传参等价，无需分支。
	tx := txDB.Begin(opts)
	if tx.Error != nil {
		return isDeadlock(tx.Error), fmt.Errorf("ormx: begin tx: %w", tx.Error)
	}

	finished := false
	defer func() {
		if !finished {
			_ = tx.Rollback().Error
		}
	}()

	if err = fn(tx); err != nil {
		rbErr := rollbackError(tx)
		finished = true
		if rbErr != nil {
			return false, errors.Join(err, fmt.Errorf("ormx: rollback tx: %w", rbErr))
		}
		return isDeadlock(err), err
	}

	err = tx.Commit().Error
	finished = true
	if err != nil {
		return isDeadlock(err), fmt.Errorf("ormx: commit tx: %w", err)
	}
	return false, nil
}

func rollbackError(tx *gorm.DB) error {
	if tx == nil {
		return nil
	}
	err := tx.Rollback().Error
	if errors.Is(err, gorm.ErrInvalidTransaction) {
		return nil
	}
	return err
}
