package lease_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/palermostest25/DriveRelay/packages/lease"
	"github.com/palermostest25/DriveRelay/packages/store"
)

func setup(t *testing.T) (*store.DB, *lease.Manager, *time.Time, string) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	for _, u := range []string{"alice", "bob"} {
		if _, err := db.CreateUser(ctx, u, "x", "user"); err != nil {
			t.Fatal(err)
		}
	}
	d := &store.Drive{ID: "d1", Name: "d1", CapacityBytes: 1 << 26, Filesystem: "fat32", Label: "X", Profile: "generic", USBSerial: "S1", ImagePath: "/x"}
	if err := db.CreateDrive(ctx, d); err != nil {
		t.Fatal(err)
	}
	m := lease.New(db, 30*time.Second)
	now := time.Unix(1_700_000_000, 0)
	m.Now = func() time.Time { return now }
	return db, m, &now, "d1"
}

func TestExclusiveAndEpochs(t *testing.T) {
	_, m, _, d := setup(t)
	ctx := context.Background()
	g1, err := m.Acquire(ctx, d, "alice", "mac-a")
	if err != nil || g1.Epoch != 1 {
		t.Fatalf("first acquire: %+v %v", g1, err)
	}
	if _, err := m.Acquire(ctx, d, "bob", "mac-b"); !errors.Is(err, lease.ErrHeld) {
		t.Fatalf("second client must be refused, got %v", err)
	}
	if err := m.Release(ctx, d, g1.Epoch, true); err != nil {
		t.Fatal(err)
	}
	g2, err := m.Acquire(ctx, d, "bob", "mac-b")
	if err != nil || g2.Epoch != 2 {
		t.Fatalf("epoch must increase monotonically: %+v %v", g2, err)
	}
	if m.Valid(ctx, d, g1.Epoch) {
		t.Fatal("old epoch must be invalid")
	}
}

func TestExpiryFencesInsteadOfGranting(t *testing.T) {
	db, m, now, d := setup(t)
	ctx := context.Background()
	g, _ := m.Acquire(ctx, d, "alice", "mac-a")
	*now = now.Add(31 * time.Second)
	if _, err := m.Acquire(ctx, d, "bob", "mac-b"); !errors.Is(err, lease.ErrFenced) {
		t.Fatalf("expired lease must fence, not transfer: %v", err)
	}
	// Even after more time, still fenced.
	*now = now.Add(time.Hour)
	if _, err := m.Acquire(ctx, d, "bob", "mac-b"); !errors.Is(err, lease.ErrFenced) {
		t.Fatalf("fenced must persist: %v", err)
	}
	if _, err := m.Heartbeat(ctx, d, g.Epoch); !errors.Is(err, lease.ErrStale) {
		t.Fatalf("stale holder heartbeat must fail: %v", err)
	}
	dr, _ := db.Drive(ctx, d)
	if !dr.NeedsCheck {
		t.Fatal("fenced drive must be flagged needs_check")
	}
	if _, err := m.Recover(ctx, d); err != nil {
		t.Fatal(err)
	}
	g2, err := m.Acquire(ctx, d, "bob", "mac-b")
	if err != nil || g2.Epoch <= g.Epoch {
		t.Fatalf("after recover: %+v %v", g2, err)
	}
}

func TestHeartbeatExtends(t *testing.T) {
	_, m, now, d := setup(t)
	ctx := context.Background()
	g, _ := m.Acquire(ctx, d, "alice", "mac-a")
	for i := 0; i < 5; i++ {
		*now = now.Add(20 * time.Second)
		if _, err := m.Heartbeat(ctx, d, g.Epoch); err != nil {
			t.Fatalf("heartbeat %d: %v", i, err)
		}
	}
	if !m.Valid(ctx, d, g.Epoch) {
		t.Fatal("lease should still be valid")
	}
}

func TestResumeBumpsEpochAndFlagsCheck(t *testing.T) {
	db, m, _, d := setup(t)
	ctx := context.Background()
	g1, _ := m.Acquire(ctx, d, "alice", "mac-a")
	g2, err := m.Acquire(ctx, d, "alice", "mac-a")
	if err != nil || !g2.Resumed || g2.Epoch != g1.Epoch+1 {
		t.Fatalf("resume: %+v %v", g2, err)
	}
	if m.Valid(ctx, d, g1.Epoch) {
		t.Fatal("superseded session must be fenced off")
	}
	if dr, _ := db.Drive(ctx, d); !dr.NeedsCheck {
		t.Fatal("unclean resume must flag needs_check")
	}
}

func TestUncleanReleaseFences(t *testing.T) {
	_, m, _, d := setup(t)
	ctx := context.Background()
	g, _ := m.Acquire(ctx, d, "alice", "mac-a")
	if err := m.Release(ctx, d, g.Epoch, false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Acquire(ctx, d, "alice", "mac-a"); !errors.Is(err, lease.ErrFenced) {
		t.Fatalf("got %v", err)
	}
}

func TestSweepReturnsExpired(t *testing.T) {
	_, m, now, d := setup(t)
	ctx := context.Background()
	g, _ := m.Acquire(ctx, d, "alice", "mac-a")
	if f, _ := m.Sweep(ctx); len(f) != 0 {
		t.Fatal("nothing expired yet")
	}
	*now = now.Add(time.Minute)
	f, err := m.Sweep(ctx)
	if err != nil || len(f) != 1 || f[0].Epoch != g.Epoch {
		t.Fatalf("sweep: %+v %v", f, err)
	}
	if l, _ := m.Current(ctx, d); l.State != lease.Fenced {
		t.Fatalf("state=%s", l.State)
	}
}

func TestConcurrentAcquireSingleWinner(t *testing.T) {
	_, m, _, d := setup(t)
	ctx := context.Background()
	var wins, held atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			user := "alice"
			if i%2 == 1 {
				user = "bob"
			}
			_, err := m.Acquire(ctx, d, user, "client-"+string(rune('a'+i)))
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, lease.ErrHeld):
				held.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 || held.Load() != 31 {
		t.Fatalf("wins=%d held=%d", wins.Load(), held.Load())
	}
}

func TestEpochSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.db")
	db, _ := store.Open(path)
	ctx := context.Background()
	db.CreateUser(ctx, "alice", "x", "user")
	db.CreateDrive(ctx, &store.Drive{ID: "d", Name: "d", CapacityBytes: 1, Filesystem: "fat32", Label: "X", Profile: "g", USBSerial: "S", ImagePath: "/x"})
	m := lease.New(db, time.Minute)
	g, _ := m.Acquire(ctx, "d", "alice", "c")
	m.Release(ctx, "d", g.Epoch, true)
	db.Close()

	db2, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	g2, err := lease.New(db2, time.Minute).Acquire(ctx, "d", "alice", "c")
	if err != nil || g2.Epoch != g.Epoch+1 {
		t.Fatalf("epoch must continue after restart: %+v %v", g2, err)
	}
}
