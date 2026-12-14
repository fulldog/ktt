package foundation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		NowFunc: func() time.Time { return time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC) },
	})
	must(t, err)
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { must(t, sqlDB.Close()) })
	must(t, db.AutoMigrate(Models()...))
	return db
}

func advance(db *gorm.DB, d time.Duration) *gorm.DB {
	now := db.NowFunc().Add(d)
	return db.Session(&gorm.Session{NowFunc: func() time.Time { return now }})
}

func checkCount(t *testing.T, db *gorm.DB, model any, want int64) {
	t.Helper()
	var got int64
	must(t, db.Model(model).Count(&got).Error)
	if got != want {
		t.Fatalf("%T count = %d, want %d", model, got, want)
	}
}

func TestModelsRemigrate(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	log := AuditLog{Action: "create", ObjectID: 42}
	must(t, db.Create(&log).Error)
	must(t, db.AutoMigrate(Models()...))
	if len(Models()) != 4 {
		t.Fatalf("got %d foundation models", len(Models()))
	}
	for table, index := range map[string]string{
		"t_audit_log":     "idx_audit_object",
		"t_idempotency":   "uk_idempotency_request",
		"t_local_message": "idx_message_due",
		"t_system_config": "uk_config_version",
	} {
		if !db.Migrator().HasIndex(table, index) {
			t.Errorf("missing %s.%s", table, index)
		}
	}
	if !db.Migrator().HasIndex(&LocalMessage{}, "uk_message_event") {
		t.Error("missing unique event index")
	}
	var got AuditLog
	must(t, db.First(&got, log.ID).Error)
	if got.ObjectID != log.ObjectID || got.Action != log.Action {
		t.Fatalf("audit data changed on migration: %+v", got)
	}
}

func TestDoRollbackReplayAndScope(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	req := Request{ActorType: "user", ActorID: 1, Operation: "create", RequestKey: "001", Payload: []byte("a")}
	fail := errors.New("abort business transaction")
	if err := EnqueueDemo(db, "demo:1", req.Payload); !errors.Is(err, gorm.ErrInvalidTransaction) {
		t.Fatalf("non-transactional enqueue: %v", err)
	}
	ref, err := Do(ctx, db, req, func(tx *gorm.DB) (string, error) {
		must(t, tx.Create(&AuditLog{Action: "create"}).Error)
		must(t, EnqueueDemo(tx, "demo:1", req.Payload))
		return "uncommitted", fail
	})
	if !errors.Is(err, fail) || ref != "" {
		t.Fatalf("rollback returned %q, %v", ref, err)
	}
	checkCount(t, db, &AuditLog{}, 0)
	checkCount(t, db, &Idempotency{}, 0)
	checkCount(t, db, &LocalMessage{}, 0)

	calls := 0
	create := func(tx *gorm.DB) (string, error) {
		calls++
		return "order:1", EnqueueDemo(tx, "demo:1", req.Payload)
	}
	for range 2 {
		ref, err := Do(ctx, db, req, create)
		must(t, err)
		if ref != "order:1" {
			t.Fatalf("got reference %q", ref)
		}
	}
	conflict := req
	conflict.Payload = []byte("b")
	if _, err := Do(ctx, db, conflict, create); !errors.Is(err, ErrConflict) || calls != 1 {
		t.Fatalf("same key: calls = %d, err = %v", calls, err)
	}
	other := req
	other.ActorID++
	_, err = Do(ctx, db, other, create)
	must(t, err)
	other = req
	other.Operation = "cancel"
	_, err = Do(ctx, db, other, create)
	must(t, err)
	other = req
	other.ActorType = "admin"
	_, err = Do(ctx, db, other, create)
	must(t, err)
	checkCount(t, db, &Idempotency{}, 4)
	checkCount(t, db, &LocalMessage{}, 1)
}

func enqueue(db *gorm.DB, payload string) error {
	return db.Transaction(func(tx *gorm.DB) error { return EnqueueDemo(tx, "demo:1", []byte(payload)) })
}

func TestRunOnceRetryAndSkipUnknown(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	unknown := LocalMessage{EventType: "DEMO", EventKey: "other", Status: MessagePending, NextRunAt: db.NowFunc()}
	must(t, db.Create(&unknown).Error)
	must(t, enqueue(db, "payload"))
	if err := enqueue(db, "changed"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate key with different payload: %v", err)
	}
	fail := errors.New("temporary")
	calls := 0
	handle := DemoConsumer(db, func(tx *gorm.DB, key string, payload []byte) error {
		if key != "demo:1" || string(payload) != "payload" {
			t.Fatalf("unexpected delivery %q, %q", key, payload)
		}
		must(t, tx.Create(&AuditLog{Action: "consume"}).Error)
		calls++
		if calls == 1 {
			return fail
		}
		return nil
	})
	if ok, err := RunOnce(ctx, db, handle); !ok || !errors.Is(err, fail) {
		t.Fatalf("first attempt: %t, %v", ok, err)
	}
	checkCount(t, db, &AuditLog{}, 0)
	checkCount(t, db, &Idempotency{}, 0)
	var msg LocalMessage
	must(t, db.Where("event_key = ?", "demo:1").Take(&msg).Error)
	if msg.Status != MessagePending || msg.Attempts != 1 || msg.LastError != fail.Error() || !msg.NextRunAt.After(db.NowFunc()) {
		t.Fatalf("failed message: %+v", msg)
	}
	if ok, err := RunOnce(ctx, db, handle); ok || err != nil {
		t.Fatalf("premature retry: %t, %v", ok, err)
	}
	db = advance(db, retryDelay)
	if ok, err := RunOnce(ctx, db, handle); !ok || err != nil {
		t.Fatalf("due retry: %t, %v", ok, err)
	}
	must(t, enqueue(db, "payload"))
	if ok, err := RunOnce(ctx, advance(db, time.Hour), handle); ok || err != nil || calls != 2 {
		t.Fatalf("unexpected delivery: %t, %v, calls = %d", ok, err, calls)
	}
	checkCount(t, db, &AuditLog{}, 1)
	must(t, db.First(&unknown, unknown.ID).Error)
	if unknown.Attempts != 0 || unknown.Status != MessagePending {
		t.Fatalf("unknown event modified: %+v", unknown)
	}
}

func TestConcurrentClaims(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	must(t, enqueue(db, "payload"))
	const workers = 16
	start := make(chan struct{})
	results := make(chan bool, workers)
	for range workers {
		go func() {
			<-start
			ok, err := RunOnce(context.Background(), db, func(context.Context, string, []byte) error { return nil })
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			results <- ok
		}()
	}
	close(start)
	winners := 0
	for range workers {
		if <-results {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("got %d claims, want 1", winners)
	}
}

func TestLeaseReclaimAndConsumerReplay(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	must(t, enqueue(db, "payload"))
	consume := DemoConsumer(db, func(tx *gorm.DB, key string, payload []byte) error {
		return tx.Create(&AuditLog{Action: "applied", TraceID: key}).Error
	})
	ok, err := RunOnce(ctx, db, func(ctx context.Context, key string, payload []byte) error {
		if ok, err := RunOnce(ctx, db, consume); ok || err != nil {
			t.Fatalf("duplicate live claim: %t, %v", ok, err)
		}
		must(t, consume(ctx, key, payload))
		// A second worker takes over after the first effect commits but before ack.
		if ok, err := RunOnce(ctx, advance(db, leaseDuration), consume); !ok || err != nil {
			t.Fatalf("expired lease: %t, %v", ok, err)
		}
		return errors.New("late failure")
	})
	if !ok || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale acknowledgement: %t, %v", ok, err)
	}
	checkCount(t, db, &AuditLog{}, 1)
	var msg LocalMessage
	must(t, db.First(&msg).Error)
	if msg.Status != MessageDone || msg.Attempts != 2 || msg.LastError != "" {
		t.Fatalf("reclaimed message: %+v", msg)
	}
}

func TestRunOnceRetryLimit(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	ctx := context.Background()
	must(t, enqueue(db, "payload"))
	fail := errors.New("permanent")
	handle := func(context.Context, string, []byte) error { return fail }
	for i := 1; i <= maxAttempts; i++ {
		ok, err := RunOnce(ctx, db, handle)
		if !ok || !errors.Is(err, fail) || errors.Is(err, ErrRetryLimit) != (i == maxAttempts) {
			t.Fatalf("attempt %d: %t, %v", i, ok, err)
		}
		db = advance(db, retryDelay)
	}
	if ok, err := RunOnce(ctx, db, handle); ok || err != nil {
		t.Fatalf("manual review retried: %t, %v", ok, err)
	}
}
