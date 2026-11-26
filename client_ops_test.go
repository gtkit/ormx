package ormx

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// Transaction 是最常见事务调用的便捷入口：fn 返回 nil 提交、返回 error 回滚，
// 遇 MySQL 死锁/锁等待超时自动重试（示例用进程内 stub 数据库，可执行验证）。
func ExampleClient_Transaction() {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	defer client.Close()

	txErr := client.Transaction(context.Background(), func(tx *gorm.DB) error {
		// 在事务中执行业务操作；返回 nil 则提交，返回 error 则回滚。
		return tx.Exec("UPDATE widgets SET active = 1").Error
	})
	fmt.Println(txErr == nil)
	// Output: true
}

func TestClientWithTxCommitAndRollback(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()

	client, err := OpenWithDB(
		context.Background(),
		sqlDB,
		WithName("orders"),
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
		WithMaxOpenConns(12),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	if txErr := client.WithTx(context.Background(), nil, func(tx *gorm.DB) error {
		if tx == nil {
			t.Fatalf("expected tx db")
		}
		return nil
	}); txErr != nil {
		t.Fatalf("WithTx() error = %v", txErr)
	}

	if got := state.beginCount.Load(); got != 1 {
		t.Fatalf("expected begin count 1, got %d", got)
	}
	if got := state.commitCount.Load(); got != 1 {
		t.Fatalf("expected commit count 1, got %d", got)
	}
	if got := state.rollbackCount.Load(); got != 0 {
		t.Fatalf("expected rollback count 0, got %d", got)
	}

	wantErr := errors.New("boom")
	err = client.WithReadTx(context.Background(), func(tx *gorm.DB) error {
		if tx == nil {
			t.Fatalf("expected tx db")
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected original error, got %v", err)
	}
	if got := state.readOnlyCount.Load(); got != 1 {
		t.Fatalf("expected read-only begin count 1, got %d", got)
	}
	if got := state.rollbackCount.Load(); got != 1 {
		t.Fatalf("expected rollback count 1, got %d", got)
	}
}

func TestClientHealthCheckAndStats(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()

	client, err := OpenWithDB(
		context.Background(),
		sqlDB,
		WithName("orders-db"),
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
		WithMaxOpenConns(20),
		WithMaxIdleConns(5),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	report := client.HealthCheck(context.Background())
	if report.Name != "orders-db" {
		t.Fatalf("expected report name orders-db, got %q", report.Name)
	}
	if report.Status != HealthStatusUp {
		t.Fatalf("expected health up, got %q", report.Status)
	}
	if report.Duration < 0 {
		t.Fatalf("expected non-negative duration, got %v", report.Duration)
	}
	if got := state.pingCount.Load(); got != 1 {
		t.Fatalf("expected one health-check ping, got %d", got)
	}
	if report.Stats.MaxOpenConnections != 20 {
		t.Fatalf("expected max open connections 20, got %d", report.Stats.MaxOpenConnections)
	}
}

func TestClientHealthCheckDown(t *testing.T) {
	sqlDB, _ := newStubDB(withStubPingError(errors.New("dial timeout")))
	defer sqlDB.Close()

	client, err := OpenWithDB(
		context.Background(),
		sqlDB,
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	report := client.HealthCheck(context.Background())
	if report.Status != HealthStatusDown {
		t.Fatalf("expected health down, got %q", report.Status)
	}
	if report.Error == nil {
		t.Fatalf("expected health error")
	}
}

func TestClientHealthCheckUsesCustomProbe(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()

	probeErr := errors.New("probe failed")
	probeCalled := false

	client, err := OpenWithDB(
		context.Background(),
		sqlDB,
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
		WithHealthProbe(func(context.Context, *Client) error {
			probeCalled = true
			return probeErr
		}),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	report := client.HealthCheck(context.Background())
	if report.Status != HealthStatusDown {
		t.Fatalf("expected health down, got %q", report.Status)
	}
	if !errors.Is(report.Error, probeErr) {
		t.Fatalf("expected probe error, got %v", report.Error)
	}
	if !probeCalled {
		t.Fatal("expected custom probe to be called")
	}
	if got := state.pingCount.Load(); got != 1 {
		t.Fatalf("expected ping before custom probe, got %d", got)
	}
}

func TestClientHealthCheckAcceptsNilContext(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()

	client, err := OpenWithDB(
		context.Background(),
		sqlDB,
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	var nilCtx context.Context

	report := client.HealthCheck(nilCtx)
	if report.Status != HealthStatusUp {
		t.Fatalf("expected health up, got %q", report.Status)
	}
	if got := state.pingCount.Load(); got != 1 {
		t.Fatalf("expected one health-check ping, got %d", got)
	}
}

func TestWithTxRetriesOnDeadlock(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	sqlDB, state := newStubDB()
	state.commitErrOnce = mysqlDeadlock // first commit fails with deadlock
	defer sqlDB.Close()

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("retry-test"), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	callCount := 0
	txErr := client.WithTx(context.Background(), nil, func(_ *gorm.DB) error {
		callCount++
		return nil
	})
	if txErr != nil {
		t.Fatalf("WithTx() expected success after retry, got %v", txErr)
	}
	// fn called twice: first attempt deadlocks on commit, second succeeds.
	if callCount != 2 {
		t.Fatalf("expected fn called 2 times (1 deadlock + 1 success), got %d", callCount)
	}
	// 2 begins, 2 commits (1 failed + 1 success), 1 rollback from deadlock.
	if got := state.beginCount.Load(); got != 2 {
		t.Fatalf("expected begin count 2, got %d", got)
	}
	if got := state.commitCount.Load(); got != 2 {
		t.Fatalf("expected commit count 2, got %d", got)
	}
}

// nil ctx 必须能安全走完死锁重试的退避等待路径（等价于 context.Background()）。
func TestWithTxNilContextSurvivesDeadlockRetry(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	sqlDB, state := newStubDB()
	state.commitErrOnce = mysqlDeadlock
	defer sqlDB.Close()

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("nil-ctx-test"), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	callCount := 0
	txErr := client.WithTx(nil, nil, func(_ *gorm.DB) error { //nolint:staticcheck // 故意传 nil ctx，验证重试路径的兜底
		callCount++
		return nil
	})
	if txErr != nil {
		t.Fatalf("WithTx(nil ctx) expected success after retry, got %v", txErr)
	}
	if callCount != 2 {
		t.Fatalf("expected fn called 2 times, got %d", callCount)
	}
}

// nil ctx + observer：observer 必须收到非 nil 的 ctx。
func TestWithTxNilContextObserverGetsNonNilContext(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	sqlDB, state := newStubDB()
	state.commitErrOnce = mysqlDeadlock
	defer sqlDB.Close()

	var observedCtx context.Context
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("nil-ctx-observer"),
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
		WithTxRetryObserver(func(ctx context.Context, _ TxRetryEvent) {
			observedCtx = ctx
		}),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	txErr := client.WithTx(nil, nil, func(_ *gorm.DB) error { return nil }) //nolint:staticcheck // 故意传 nil ctx
	if txErr != nil {
		t.Fatalf("WithTx(nil ctx) error = %v", txErr)
	}
	if observedCtx == nil {
		t.Fatal("expected observer to receive non-nil ctx")
	}
}

func TestWithTxReportsRetryEvent(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	sqlDB, state := newStubDB()
	state.commitErrOnce = mysqlDeadlock
	defer sqlDB.Close()

	var events []TxRetryEvent
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("retry-test"),
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
		WithTxRetryObserver(func(_ context.Context, event TxRetryEvent) {
			events = append(events, event)
		}),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	txErr := client.WithTx(context.Background(), nil, func(_ *gorm.DB) error { return nil })
	if txErr != nil {
		t.Fatalf("WithTx() error = %v", txErr)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 retry event, got %d", len(events))
	}
	if events[0].ClientName != "retry-test" {
		t.Fatalf("expected client name retry-test, got %q", events[0].ClientName)
	}
	if events[0].Attempt != 1 {
		t.Fatalf("expected attempt 1, got %d", events[0].Attempt)
	}
	if events[0].MaxRetries != defaultMaxRetries {
		t.Fatalf("expected max retries %d, got %d", defaultMaxRetries, events[0].MaxRetries)
	}
	if events[0].Wait <= 0 {
		t.Fatalf("expected positive wait, got %v", events[0].Wait)
	}
	if !errors.Is(events[0].Err, mysqlDeadlock) {
		t.Fatalf("expected deadlock error, got %v", events[0].Err)
	}
}

func TestWithTxRetryMaxWaitOption(t *testing.T) {
	sqlDB, state := newStubDB()
	state.commitErr = &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}
	defer sqlDB.Close()

	var events []TxRetryEvent
	client, err := OpenWithDB(
		context.Background(),
		sqlDB,
		WithName("retry-max-wait"),
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
		WithTxRetryObserver(func(_ context.Context, event TxRetryEvent) {
			events = append(events, event)
		}),
	)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	txErr := client.WithTx(
		context.Background(),
		nil,
		func(_ *gorm.DB) error { return nil },
		WithMaxRetries(1),
		WithRetryBaseWait(20*time.Millisecond),
		WithRetryMaxWait(5*time.Millisecond),
	)
	if txErr == nil {
		t.Fatal("expected deadlock error")
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 retry event, got %d", len(events))
	}
	if events[0].Wait != 5*time.Millisecond {
		t.Fatalf("expected wait capped at 5ms, got %v", events[0].Wait)
	}
	if got := state.beginCount.Load(); got != 2 {
		t.Fatalf("expected two attempts, got %d", got)
	}
}

func TestWithTxNoRetryOnNonDeadlock(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("no-retry"), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	businessErr := errors.New("validation failed")
	callCount := 0
	txErr := client.WithTx(context.Background(), nil, func(_ *gorm.DB) error {
		callCount++
		return businessErr
	})
	if !errors.Is(txErr, businessErr) {
		t.Fatalf("expected business error, got %v", txErr)
	}
	if callCount != 1 {
		t.Fatalf("expected fn called once (no retry for non-deadlock), got %d", callCount)
	}
}

func TestWithTxRetriesExhausted(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	sqlDB, state := newStubDB()
	state.commitErr = mysqlDeadlock // every commit fails
	defer sqlDB.Close()

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("exhaust"), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	callCount := 0
	txErr := client.WithTx(context.Background(), nil, func(_ *gorm.DB) error {
		callCount++
		return nil
	}, WithMaxRetries(2), WithRetryBaseWait(time.Millisecond))

	if txErr == nil {
		t.Fatal("expected error after retries exhausted")
	}
	// 1 initial + 2 retries = 3 calls.
	if callCount != 3 {
		t.Fatalf("expected fn called 3 times, got %d", callCount)
	}
	if got := state.beginCount.Load(); got != 3 {
		t.Fatalf("expected begin count 3, got %d", got)
	}
}

func TestWithTxZeroRetriesDisablesRetry(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	sqlDB, state := newStubDB()
	state.commitErr = mysqlDeadlock
	defer sqlDB.Close()

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("no-retry"), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	callCount := 0
	txErr := client.WithTx(context.Background(), nil, func(_ *gorm.DB) error {
		callCount++
		return nil
	}, WithMaxRetries(0))

	if txErr == nil {
		t.Fatal("expected deadlock error")
	}
	if callCount != 1 {
		t.Fatalf("expected fn called once with retries disabled, got %d", callCount)
	}
	if got := state.beginCount.Load(); got != 1 {
		t.Fatalf("expected begin count 1, got %d", got)
	}
}

func TestDBStatsSnapshotUtilization(t *testing.T) {
	snapshot := DBStatsSnapshot{
		MaxOpenConnections: 10,
		InUse:              4,
	}
	snapshot.Utilization = float64(snapshot.InUse) / float64(snapshot.MaxOpenConnections)

	if snapshot.Utilization != 0.4 {
		t.Fatalf("expected utilization 0.4, got %v", snapshot.Utilization)
	}
}

func TestClientConfigRedactsPasswordAndReturnsCopy(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithName("orders"), WithPassword("pw-secret"),
		WithSystemVariable("session_secret", "param-secret"),
		WithConnectionAttributes("attribute-secret"),
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	got := client.Config()
	if got.MySQL.Password == "pw-secret" {
		t.Fatal("Config() leaked plaintext password")
	}
	if got.MySQL.SystemVariables["session_secret"] == "param-secret" {
		t.Fatal("Config() leaked plaintext param value")
	}
	if got.MySQL.ConnectionAttributes == "attribute-secret" {
		t.Fatal("Config() leaked plaintext connection attribute")
	}
	if got.Name != "orders" {
		t.Fatalf("expected name orders, got %q", got.Name)
	}
	got.MySQL.Host = "mutated"
	if client.Config().MySQL.Host == "mutated" {
		t.Fatal("Config() returned a shared reference, expected independent copy")
	}
}

func TestHealthReportHealthy(t *testing.T) {
	if !(HealthReport{Status: HealthStatusUp}).Healthy() {
		t.Fatal("expected up report to be healthy")
	}
	if (HealthReport{Status: HealthStatusDown}).Healthy() {
		t.Fatal("expected down report to be unhealthy")
	}
}

func TestClientName(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()
	named, err := OpenWithDB(context.Background(), sqlDB,
		WithName("orders"), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	if named.Name() != "orders" {
		t.Fatalf("expected orders, got %q", named.Name())
	}

	sqlDB2, _ := newStubDB()
	defer sqlDB2.Close()
	unnamed, err := OpenWithDB(context.Background(), sqlDB2,
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	if unnamed.Name() != "default" {
		t.Fatalf("expected default, got %q", unnamed.Name())
	}
}

func TestOpenWithDBNilReturnsErrNilSQLDB(t *testing.T) {
	if _, err := OpenWithDB(context.Background(), nil); !errors.Is(err, ErrNilSQLDB) {
		t.Fatalf("expected ErrNilSQLDB, got %v", err)
	}
}

func TestWithTxNilFuncReturnsErrNilTxFunc(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	if txErr := client.WithTx(context.Background(), nil, nil); !errors.Is(txErr, ErrNilTxFunc) {
		t.Fatalf("expected ErrNilTxFunc, got %v", txErr)
	}
}

func newStubClient(t *testing.T, state **stubDBState) *Client {
	t.Helper()
	sqlDB, st := newStubDB()
	if state != nil {
		*state = st
	}
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return client
}

func TestClientTransactionCommitsWithDefaultTxOptions(t *testing.T) {
	var state *stubDBState
	client := newStubClient(t, &state)

	if err := client.Transaction(context.Background(), func(tx *gorm.DB) error {
		if tx == nil {
			t.Fatal("expected tx db")
		}
		return nil
	}); err != nil {
		t.Fatalf("Transaction() error = %v", err)
	}

	if got := state.beginCount.Load(); got != 1 {
		t.Fatalf("expected begin count 1, got %d", got)
	}
	if got := state.commitCount.Load(); got != 1 {
		t.Fatalf("expected commit count 1, got %d", got)
	}
	// 默认事务选项：非只读。
	if got := state.readOnlyCount.Load(); got != 0 {
		t.Fatalf("expected read-only begin count 0, got %d", got)
	}

	if err := client.Transaction(context.Background(), nil); !errors.Is(err, ErrNilTxFunc) {
		t.Fatalf("expected ErrNilTxFunc, got %v", err)
	}
}

func TestClientTransactionRetriesOnDeadlockAndAcceptsTxOptions(t *testing.T) {
	mysqlDeadlock := &mysqldriver.MySQLError{Number: mysqlErrDeadlock, Message: "Deadlock found"}

	var state *stubDBState
	client := newStubClient(t, &state)
	state.commitErrOnce = mysqlDeadlock

	callCount := 0
	err := client.Transaction(context.Background(), func(_ *gorm.DB) error {
		callCount++
		return nil
	}, WithRetryBaseWait(time.Millisecond), WithRetryMaxWait(2*time.Millisecond))
	if err != nil {
		t.Fatalf("Transaction() expected success after retry, got %v", err)
	}
	if callCount != 2 {
		t.Fatalf("expected fn called 2 times (1 deadlock + 1 success), got %d", callCount)
	}

	// TxOption 透传：WithMaxRetries(0) 禁用重试，死锁直接返回。
	state.commitErrOnce = mysqlDeadlock
	err = client.Transaction(context.Background(), func(_ *gorm.DB) error { return nil }, WithMaxRetries(0))
	if !errors.Is(err, mysqlDeadlock) {
		t.Fatalf("expected deadlock error without retry, got %v", err)
	}
}

func TestWithTxBeginFailureWrapped(t *testing.T) {
	var state *stubDBState
	client := newStubClient(t, &state)
	state.beginErr = errors.New("begin boom")

	txErr := client.WithTx(context.Background(), nil, func(*gorm.DB) error { return nil })
	if txErr == nil || !strings.Contains(txErr.Error(), "ormx: begin tx") {
		t.Fatalf("expected wrapped begin error, got %v", txErr)
	}
}

func TestWithTxRollbackErrorJoinedWithBusinessError(t *testing.T) {
	var state *stubDBState
	client := newStubClient(t, &state)
	state.rollbackErr = errors.New("rollback boom")

	bizErr := errors.New("business boom")
	txErr := client.WithTx(context.Background(), nil, func(*gorm.DB) error { return bizErr })
	if !errors.Is(txErr, bizErr) {
		t.Fatalf("expected business error preserved, got %v", txErr)
	}
	if !strings.Contains(txErr.Error(), "ormx: rollback tx") {
		t.Fatalf("expected wrapped rollback error joined, got %v", txErr)
	}
}

func TestWithTxRollbackFailureStopsRetry(t *testing.T) {
	for _, code := range []uint16{mysqlErrDeadlock, mysqlErrLockWait} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var state *stubDBState
			client := newStubClient(t, &state)
			rollbackErr := errors.New("rollback failed")
			state.rollbackErr = rollbackErr
			mysqlErr := &mysqldriver.MySQLError{Number: code}
			calls, events := 0, 0
			client.config.TxRetryObserver = func(context.Context, TxRetryEvent) { events++ }

			err := client.Transaction(t.Context(), func(*gorm.DB) error {
				calls++
				if calls == 1 {
					return mysqlErr
				}
				return nil
			}, WithRetryBaseWait(time.Nanosecond))
			if !errors.Is(err, mysqlErr) || !errors.Is(err, rollbackErr) {
				t.Fatalf("both failure causes must survive: %v", err)
			}
			if calls != 1 || events != 0 || state.beginCount.Load() != 1 || state.rollbackCount.Load() != 1 {
				t.Fatalf("calls=%d events=%d begins=%d rollbacks=%d", calls, events,
					state.beginCount.Load(), state.rollbackCount.Load())
			}
		})
	}
}

func TestWithTxCallbackDeadlockRetriesAfterRollback(t *testing.T) {
	for _, code := range []uint16{mysqlErrDeadlock, mysqlErrLockWait} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var state *stubDBState
			client := newStubClient(t, &state)
			calls := 0
			err := client.Transaction(t.Context(), func(*gorm.DB) error {
				calls++
				if calls == 1 {
					return &mysqldriver.MySQLError{Number: code}
				}
				return nil
			}, WithRetryBaseWait(time.Nanosecond))
			if err != nil {
				t.Fatal(err)
			}
			if calls != 2 || state.rollbackCount.Load() != 1 || state.commitCount.Load() != 1 {
				t.Fatalf("calls=%d rollbacks=%d commits=%d", calls, state.rollbackCount.Load(), state.commitCount.Load())
			}
		})
	}
}

func TestWithTxPanicRollsBackAndRepanics(t *testing.T) {
	var state *stubDBState
	client := newStubClient(t, &state)

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected fn panic to propagate")
		}
		if got := state.rollbackCount.Load(); got != 1 {
			t.Fatalf("expected exactly one rollback before repanic, got %d", got)
		}
	}()
	_ = client.WithTx(context.Background(), nil, func(*gorm.DB) error { panic("boom") })
}

func TestWithTxGoexitReturnsConnection(t *testing.T) {
	var state *stubDBState
	client := newStubClient(t, &state)
	client.SQLDB().SetMaxOpenConns(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = client.Transaction(t.Context(), func(*gorm.DB) error {
			runtime.Goexit()
			return nil
		})
		t.Error("Goexit returned to caller")
	}()
	<-done

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := client.PingContext(ctx); err != nil {
		t.Fatalf("connection unavailable after Goexit: %v", err)
	}
	if state.rollbackCount.Load() != 1 || state.commitCount.Load() != 0 {
		t.Fatal("expected one rollback and no commits")
	}
}

func TestWithTxNonDeadlockCommitErrorNoRetry(t *testing.T) {
	var state *stubDBState
	client := newStubClient(t, &state)
	state.commitErr = errors.New("commit boom") // 非死锁，不应重试

	txErr := client.WithTx(context.Background(), nil, func(*gorm.DB) error { return nil }, WithMaxRetries(3))
	if txErr == nil || !strings.Contains(txErr.Error(), "ormx: commit tx") {
		t.Fatalf("expected wrapped commit error, got %v", txErr)
	}
	if got := state.beginCount.Load(); got != 1 {
		t.Fatalf("expected exactly one attempt for non-deadlock error, got %d", got)
	}
}

func TestClientClosePreparedStmtCache(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithPrepareStmt(true), WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	// 执行一次查询，使 GORM 在 PrepareStmt 下预编译并缓存语句。
	if execErr := client.DB().Exec("SELECT 1").Error; execErr != nil {
		t.Fatalf("Exec() error = %v", execErr)
	}
	if got := state.prepareCount.Load(); got == 0 {
		t.Fatal("expected at least one prepared statement to be created")
	}

	// OpenWithDB 不拥有 sqlDB，但仍应关闭预编译缓存、释放已缓存的语句。
	if closeErr := client.Close(); closeErr != nil {
		t.Fatalf("Close() error = %v", closeErr)
	}
	// GORM 经 LRU 驱逐回调以 `go v.Close()` 异步关闭已缓存语句，轮询等待其完成。
	deadline := time.Now().Add(2 * time.Second)
	for state.stmtCloseCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := state.stmtCloseCount.Load(); got == 0 {
		t.Fatal("expected cached prepared statement(s) to be closed on Close")
	}
}

func TestClientCloseErrorWrapped(t *testing.T) {
	sqlDB, state := newStubDB()
	state.closeErr = errors.New("close boom")
	// 先建立一次连接，使 Close 时真正关闭底层 conn 并触发 closeErr。
	if err := sqlDB.PingContext(context.Background()); err != nil {
		t.Fatalf("PingContext() error = %v", err)
	}

	client := &Client{sqlDB: sqlDB, ownsSQLDB: true}
	if err := client.Close(); err == nil || !strings.Contains(err.Error(), "ormx: close sql db") {
		t.Fatalf("expected wrapped close error, got %v", err)
	}
}
