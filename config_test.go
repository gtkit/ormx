package ormx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestDriverConfigAndRedactedDSN(t *testing.T) {
	cfg := NewConfig(
		WithHost("db.internal"),
		WithPort("4406"),
		WithDatabase("app/main"),
		WithUser("alice"),
		WithPassword("secret"),
		WithTimeout(15*time.Second),
		WithReadTimeout(3*time.Second),
		WithWriteTimeout(4*time.Second),
		WithSystemVariable("time_zone", "'+00:00'"),
	)

	driverCfg, err := cfg.MySQL.driverConfig(nil)
	if err != nil {
		t.Fatalf("DriverConfig() error = %v", err)
	}

	if driverCfg.Addr != "db.internal:4406" {
		t.Fatalf("expected addr db.internal:4406, got %q", driverCfg.Addr)
	}
	if driverCfg.DBName != "app/main" {
		t.Fatalf("expected db name app/main, got %q", driverCfg.DBName)
	}
	if driverCfg.Timeout != 15*time.Second {
		t.Fatalf("expected timeout 15s, got %v", driverCfg.Timeout)
	}
	if driverCfg.ReadTimeout != 3*time.Second {
		t.Fatalf("expected read timeout 3s, got %v", driverCfg.ReadTimeout)
	}
	if driverCfg.WriteTimeout != 4*time.Second {
		t.Fatalf("expected write timeout 4s, got %v", driverCfg.WriteTimeout)
	}
	if _, ok := driverCfg.Params["charset"]; ok {
		t.Fatalf("expected charset param to be omitted, got %#v", driverCfg.Params)
	}

	dsn, err := cfg.RedactedDSN()
	if err != nil {
		t.Fatalf("RedactedDSN() error = %v", err)
	}
	if strings.Contains(dsn, "secret") {
		t.Fatalf("expected redacted dsn to hide password, got %q", dsn)
	}
	if !strings.Contains(dsn, "/app%2Fmain") {
		t.Fatalf("expected database name to be escaped, got %q", dsn)
	}
}

func TestConfigCloneIsIsolated(t *testing.T) {
	base := DefaultConfig()
	clone := base.With(WithSystemVariable("sql_mode", "'STRICT_TRANS_TABLES'"))
	clone.MySQL.SystemVariables["sql_mode"] = "'TRADITIONAL'"

	if _, ok := base.MySQL.SystemVariables["sql_mode"]; ok {
		t.Fatalf("expected original system variables to stay isolated")
	}
	if got := clone.MySQL.SystemVariables["sql_mode"]; got != "'TRADITIONAL'" {
		t.Fatalf("expected clone system variable update to stay local, got %q", got)
	}
}

func TestOpenWithDBUsesExternalPool(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()

	cfg := NewConfig(
		WithMaxOpenConns(20),
		WithMaxIdleConns(8),
		WithConnMaxLifetime(time.Minute),
		WithConnMaxIdleTime(30*time.Second),
		WithSkipInitializeWithVersion(true),
	)

	client, err := cfg.OpenWithDB(context.Background(), sqlDB)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}

	if client.DB() == nil {
		t.Fatalf("expected gorm db to be initialized")
	}
	if client.SQLDB() != sqlDB {
		t.Fatalf("expected wrapped sql.DB to be preserved")
	}

	stats := client.SQLDB().Stats()
	if stats.MaxOpenConnections != 20 {
		t.Fatalf("expected max open connections 20, got %d", stats.MaxOpenConnections)
	}

	if got := state.pingCount.Load(); got != 1 {
		t.Fatalf("expected startup ping once, got %d", got)
	}

	if closeErr := client.Close(); closeErr != nil {
		t.Fatalf("Close() error = %v", closeErr)
	}

	if pingErr := sqlDB.PingContext(context.Background()); pingErr != nil {
		t.Fatalf("expected external sql.DB to remain open, got %v", pingErr)
	}
	if got := state.pingCount.Load(); got != 2 {
		t.Fatalf("expected ping count 2 after manual ping, got %d", got)
	}
}

func TestPoolConfigDirectFieldAssignmentApplies(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()

	// 直接对导出字段赋值（不经 Option）应生效；nil 字段表示不设置、保持默认。
	cfg := NewConfig(WithStartupPing(false), WithSkipInitializeWithVersion(true))
	cfg.Pool.MaxOpenConns = new(7)
	cfg.Pool.ConnMaxIdleTime = nil

	client, err := cfg.OpenWithDB(context.Background(), sqlDB)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	defer client.Close()

	if got := client.SQLDB().Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("expected direct-assigned MaxOpenConns 7 to apply, got %d", got)
	}
}

func TestConfigCloneDeepCopiesPointerFields(t *testing.T) {
	base := NewConfig()
	base.Dialect.DefaultDatetimePrecision = new(3)

	clone := base.Clone()

	// 改动副本指针所指的值，不得回写到原配置。
	*clone.Pool.MaxOpenConns = 7
	*clone.Dialect.DefaultDatetimePrecision = 6

	if got := *base.Pool.MaxOpenConns; got != defaultMaxOpenConns {
		t.Fatalf("expected original MaxOpenConns to stay %d, got %d", defaultMaxOpenConns, got)
	}
	if got := *base.Dialect.DefaultDatetimePrecision; got != 3 {
		t.Fatalf("expected original DefaultDatetimePrecision to stay 3, got %d", got)
	}
}

func TestRedactedDSNMasksParamsAndAttributes(t *testing.T) {
	cfg := NewConfig(
		WithUser("u"),
		WithPassword("pw-secret"),
		WithSystemVariable("session_secret", "param-secret"),
		WithConnectionAttributes("attribute-secret"),
	)

	dsn, err := cfg.RedactedDSN()
	if err != nil {
		t.Fatalf("RedactedDSN() error = %v", err)
	}
	for _, secret := range []string{"pw-secret", "param-secret", "attribute-secret"} {
		if strings.Contains(dsn, secret) {
			t.Fatalf("redacted dsn leaked %q: %s", secret, dsn)
		}
	}
	if !strings.Contains(dsn, "******") {
		t.Fatalf("expected masked values in redacted dsn, got %s", dsn)
	}
}

func TestMySQLConfigStringRedactsSecrets(t *testing.T) {
	cfg := NewConfig(
		WithUser("u"),
		WithPassword("pw-secret"),
		WithSystemVariable("session_secret", "param-secret"),
		WithConnectionAttributes("attribute-secret"),
	)
	for _, printed := range []string{
		fmt.Sprintf("%v", cfg.MySQL),
		fmt.Sprintf("%+v", cfg.MySQL),
		fmt.Sprintf("%#v", cfg.MySQL),
	} {
		for _, secret := range []string{"pw-secret", "param-secret", "attribute-secret"} {
			if strings.Contains(printed, secret) {
				t.Fatalf("printing MySQLConfig leaked %q: %s", secret, printed)
			}
		}
	}
	// 脱敏在副本上进行，不得污染原始 Params。
	if cfg.MySQL.SystemVariables["session_secret"] != "param-secret" {
		t.Fatalf("printing mutated original Params: %v", cfg.MySQL.SystemVariables)
	}
}

func TestConfigStringAndGoStringRedact(t *testing.T) {
	cfg := NewConfig(
		WithUser("u"), WithPassword("pw-secret"), WithDatabase("app"),
		WithSystemVariable("session_secret", "param-secret"),
	)
	for _, printed := range []string{cfg.String(), cfg.GoString(), fmt.Sprintf("%v", cfg), fmt.Sprintf("%#v", cfg)} {
		for _, secret := range []string{"pw-secret", "param-secret"} {
			if strings.Contains(printed, secret) {
				t.Fatalf("Config print leaked %q: %s", secret, printed)
			}
		}
	}
}

func TestMustOpenPanicsOnInvalidConfig(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected MustOpen to panic on invalid config")
		}
	}()
	_ = MustOpen(context.Background(), WithHost(""), WithPort(""), WithAddress(""))
}

func TestOpenWithDBKeepsExternalPoolWhenNoPoolOption(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(7) // 调用方对外部连接池的设置

	client, err := OpenWithDB(context.Background(), sqlDB,
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	defer client.Close()

	// 未传池 Option 时不应覆盖外部连接池的既有设置。
	if got := sqlDB.Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("expected external MaxOpenConns to stay 7 without pool option, got %d", got)
	}
}

func TestPrepareStmtTTLValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		ttl     time.Duration
		invalid bool
	}{
		{"smallest", true, time.Nanosecond, true},
		{"below minimum", true, 99 * time.Nanosecond, true},
		{"minimum", true, 100 * time.Nanosecond, false},
		{"default", true, 0, false},
		{"negative uses default", true, -time.Second, false},
		{"disabled", false, time.Nanosecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 在首次 I/O 截断有效配置，避免启动纳秒级的后台清理 ticker。
			stop := errors.New("startup ping reached")
			db, state := newStubDB(withStubPingErrorOnce(stop))
			defer db.Close()
			db.SetMaxOpenConns(2)
			_, err := OpenWithDB(t.Context(), db, WithPrepareStmt(tc.enabled),
				WithPrepareStmtCache(8, tc.ttl), WithMaxOpenConns(1))
			if !tc.invalid {
				if !errors.Is(err, stop) {
					t.Fatalf("expected startup ping, got %v", err)
				}
				return
			}
			if !errors.Is(err, fs.ErrInvalid) || db.Stats().MaxOpenConnections != 2 || state.pingCount.Load() != 0 {
				t.Fatalf("invalid TTL reached borrowed pool: err=%v stats=%+v", err, db.Stats())
			}
			if err = db.PingContext(t.Context()); !errors.Is(err, stop) {
				t.Fatalf("borrowed pool did not reach driver: %v", err)
			}
		})
	}

	cfg := DefaultConfig()
	cfg.GORM.PrepareStmt = true
	cfg.GORM.PrepareStmtTTL = time.Nanosecond
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cfg.Open(ctx); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("direct config validation: %v", err)
	}
}

func TestGormConfigMapping(t *testing.T) {
	gc := NewConfig(
		WithPrepareStmt(true),
		WithSkipDefaultTransaction(true),
		WithCreateBatchSize(100),
		WithQueryFields(true),
		WithTranslateError(true),
	).gormConfig()

	if !gc.PrepareStmt || !gc.SkipDefaultTransaction || !gc.QueryFields || !gc.TranslateError {
		t.Fatalf("bool fields not mapped into gorm.Config: %+v", gc)
	}
	if gc.CreateBatchSize != 100 {
		t.Fatalf("CreateBatchSize not mapped, got %d", gc.CreateBatchSize)
	}
	if gc.Logger == nil {
		t.Fatal("nil Logger should be defaulted to gormlogger.Discard, not passed as nil")
	}
}

func TestDialectorConfigMapping(t *testing.T) {
	precision := 3
	cfg := NewConfig(
		WithServerVersion("8.4.0"),
		WithSkipInitializeWithVersion(true),
		WithDefaultStringSize(191),
		WithDisableWithReturning(true),
	)
	cfg.Dialect.DefaultDatetimePrecision = &precision

	dc := cfg.dialectorConfig(nil, nil)
	if dc.ServerVersion != "8.4.0" {
		t.Fatalf("ServerVersion not mapped, got %q", dc.ServerVersion)
	}
	if !dc.SkipInitializeWithVersion || !dc.DisableWithReturning {
		t.Fatalf("bool dialect fields not mapped: %+v", dc)
	}
	if dc.DefaultStringSize != 191 {
		t.Fatalf("DefaultStringSize not mapped, got %d", dc.DefaultStringSize)
	}
	if dc.DefaultDatetimePrecision == nil || *dc.DefaultDatetimePrecision != 3 {
		t.Fatalf("DefaultDatetimePrecision not mapped, got %v", dc.DefaultDatetimePrecision)
	}
}

func TestEmptySystemVariableNameRejected(t *testing.T) {
	for _, key := range []string{"", "  ", "\t"} {
		if _, err := NewConfig(WithSystemVariable(key, "x")).MySQL.driverConfig(nil); !errors.Is(err, ErrSystemVariableNameRequired) {
			t.Fatalf("key=%q: expected ErrSystemVariableNameRequired, got %v", key, err)
		}
	}
}

func TestWithLocationNilKeepsDefault(t *testing.T) {
	if cfg := NewConfig(WithLocation(nil)); cfg.MySQL.Loc != time.Local {
		t.Fatalf("nil WithLocation should keep default time.Local, got %v", cfg.MySQL.Loc)
	}
	custom := time.FixedZone("x", 3600)
	if cfg := NewConfig(WithLocation(custom)); cfg.MySQL.Loc != custom {
		t.Fatalf("custom location not applied, got %v", cfg.MySQL.Loc)
	}
}

func TestPingRetryExecutesWithHugeMaxRetries(t *testing.T) {
	sqlDB, state := newStubDB()
	defer sqlDB.Close()
	if _, err := OpenWithDB(context.Background(), sqlDB,
		WithStartupPing(true),
		WithStartupPingRetry(math.MaxInt, time.Millisecond, time.Millisecond),
		WithSkipInitializeWithVersion(true)); err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	if got := state.pingCount.Load(); got != 1 {
		t.Fatalf("expected ping executed once despite MaxInt retries, got %d", got)
	}
}

func TestWithTxExecutesWithHugeMaxRetries(t *testing.T) {
	sqlDB, _ := newStubDB()
	defer sqlDB.Close()
	client, err := OpenWithDB(context.Background(), sqlDB,
		WithStartupPing(false), WithSkipInitializeWithVersion(true))
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	ran := false
	if txErr := client.WithTx(context.Background(), nil, func(*gorm.DB) error {
		ran = true
		return nil
	}, WithMaxRetries(math.MaxInt)); txErr != nil {
		t.Fatalf("WithTx() error = %v", txErr)
	}
	if !ran {
		t.Fatal("expected tx fn to execute at least once despite MaxInt retries")
	}
}

func TestOpenWithoutStartupPingDoesNotDialImmediately(t *testing.T) {
	client, err := Open(
		context.Background(),
		WithHost("127.0.0.1"),
		WithPort("1"),
		WithDatabase("app"),
		WithUser("root"),
		WithPassword("secret"),
		WithStartupPing(false),
		WithSkipInitializeWithVersion(true),
	)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer client.Close()

	if client.DB() == nil || client.SQLDB() == nil {
		t.Fatalf("expected client to expose initialized db handles")
	}
}

func TestOpenRetriesStartupPing(t *testing.T) {
	sqlDB, state := newStubDB(withStubPingErrorOnce(context.DeadlineExceeded))
	defer sqlDB.Close()

	cfg := NewConfig(
		WithStartupPingRetry(1, time.Millisecond, 5*time.Millisecond),
		WithSkipInitializeWithVersion(true),
	)

	client, err := cfg.OpenWithDB(context.Background(), sqlDB)
	if err != nil {
		t.Fatalf("OpenWithDB() error = %v", err)
	}
	if client == nil {
		t.Fatal("expected client")
	}
	if got := state.pingCount.Load(); got != 2 {
		t.Fatalf("expected 2 startup pings, got %d", got)
	}
}

func TestOpenClampsNegativeStartupPingRetries(t *testing.T) {
	sqlDB, state := newStubDB(withStubPingError(context.DeadlineExceeded))
	defer sqlDB.Close()

	cfg := DefaultConfig()
	cfg.StartupPingMaxRetries = -1
	cfg.Dialect.SkipInitializeWithVersion = true

	client, err := cfg.OpenWithDB(context.Background(), sqlDB)
	if err == nil {
		t.Fatalf("expected ping error, got client %#v", client)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	if got := state.pingCount.Load(); got != 1 {
		t.Fatalf("expected one startup ping, got %d", got)
	}
}
