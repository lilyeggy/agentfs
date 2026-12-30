package storage

import (
	"errors"
	"testing"
)

func TestLeaseTableAndInterfaceAssertions(t *testing.T) {
	s, _ := openTestStore(t)
	var _ Backend = (*Store)(nil)
	var _ TxOps = (*Tx)(nil)

	var name string
	if err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='branch_leases'`).Scan(&name); err != nil || name != "branch_leases" {
		t.Fatalf("branch_leases table missing: name=%q err=%v", name, err)
	}
	if err := s.RunTx("w1", func(tx TxOps) error {
		rec, ok, err := tx.GetLease("main")
		if err != nil || ok {
			return errors.New("unexpected initial lease row")
		}
		if rec.Branch != "" || rec.Epoch != 0 {
			return errors.New("unexpected initial lease record")
		}
		return nil
	}); err != nil {
		t.Fatalf("RunTx: %v", err)
	}
}

func TestAcquireLeaseLifecycleAndMonotonicEpoch(t *testing.T) {
	s, _ := openTestStore(t)
	run := func(fn func(TxOps) error) {
		t.Helper()
		if err := s.RunTx("w1", fn); err != nil {
			t.Fatalf("RunTx: %v", err)
		}
	}

	var res AcquireLeaseResult
	run(func(tx TxOps) error {
		var err error
		res, err = AcquireLease(tx, "main", "owner1", 500, 1000)
		return err
	})
	if !res.Granted || !res.EpochChanged || res.Lease.Epoch != 1 || res.Lease.Owner != "owner1" ||
		res.Lease.ExpiresAt != 1500 || res.Lease.Branch != "main" || res.Lease.NS != "w1" {
		t.Fatalf("initial acquire = %+v", res)
	}

	// Same owner, unexpired: renew without changing epoch.
	run(func(tx TxOps) error {
		var err error
		res, err = AcquireLease(tx, "main", "owner1", 500, 1200)
		return err
	})
	if !res.Granted || res.EpochChanged || res.Lease.Epoch != 1 || res.Lease.Owner != "owner1" || res.Lease.ExpiresAt != 1700 {
		t.Fatalf("renew = %+v", res)
	}

	// Another owner while unexpired: denied, row untouched.
	run(func(tx TxOps) error {
		var err error
		res, err = AcquireLease(tx, "main", "owner2", 500, 1300)
		return err
	})
	if res.Granted || res.EpochChanged || res.Lease.Owner != "owner1" || res.Lease.Epoch != 1 || res.Lease.ExpiresAt != 1700 {
		t.Fatalf("contended acquire = %+v", res)
	}
	run(func(tx TxOps) error {
		rec, ok, err := tx.GetLease("main")
		if err != nil {
			return err
		}
		if !ok || rec.Owner != "owner1" || rec.Epoch != 1 || rec.ExpiresAt != 1700 {
			return errors.New("contended acquire modified lease row")
		}
		return nil
	})

	// Release retains the row and epoch, clearing owner and expiry.
	run(func(tx TxOps) error {
		ok, err := ReleaseLease(tx, "main", "owner1", 1)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("release did not match owner+epoch")
		}
		rec, found, err := tx.GetLease("main")
		if err != nil {
			return err
		}
		if !found || rec.Owner != "" || rec.ExpiresAt != 0 || rec.Epoch != 1 {
			return errors.New("released row has wrong fields")
		}
		return nil
	})

	// Reacquire after release strictly increments epoch.
	run(func(tx TxOps) error {
		var err error
		res, err = AcquireLease(tx, "main", "owner2", 500, 1400)
		return err
	})
	if !res.Granted || !res.EpochChanged || res.Lease.Epoch != 2 || res.Lease.Owner != "owner2" || res.Lease.ExpiresAt != 1900 {
		t.Fatalf("acquire after release = %+v", res)
	}

	// Expired lease is taken over with epoch+1 (old epoch never reused).
	run(func(tx TxOps) error {
		var err error
		res, err = AcquireLease(tx, "main", "owner1", 500, 1900)
		return err
	})
	if !res.Granted || !res.EpochChanged || res.Lease.Epoch != 3 || res.Lease.Owner != "owner1" || res.Lease.ExpiresAt != 2400 {
		t.Fatalf("expired takeover = %+v", res)
	}
}

func TestCheckLeaseRejectsWrongOwnerEpochAndExpiry(t *testing.T) {
	s, _ := openTestStore(t)
	run := func(fn func(TxOps) error) {
		t.Helper()
		if err := s.RunTx("w1", fn); err != nil {
			t.Fatalf("RunTx: %v", err)
		}
	}
	run(func(tx TxOps) error {
		res, err := AcquireLease(tx, "main", "owner1", 500, 1000)
		if err != nil {
			return err
		}
		if !res.Granted || res.Lease.Epoch != 1 {
			return errors.New("acquire failed")
		}
		return nil
	})

	check := func(name, owner string, epoch, now int64, wantFenced bool) {
		t.Helper()
		run(func(tx TxOps) error {
			err := CheckLease(tx, "main", owner, epoch, now)
			if wantFenced {
				if !errors.Is(err, ErrLeaseFenced) {
					t.Fatalf("%s: err=%v, want ErrLeaseFenced", name, err)
				}
			} else if err != nil {
				t.Fatalf("%s: unexpected err=%v", name, err)
			}
			return nil
		})
	}
	check("valid", "owner1", 1, 1000, false)
	check("wrong owner", "owner2", 1, 1000, true)
	check("wrong epoch", "owner1", 2, 1000, true)
	check("expired", "owner1", 1, 1500, true)
	run(func(tx TxOps) error {
		if err := CheckLease(tx, "missing", "owner1", 1, 1000); !errors.Is(err, ErrLeaseFenced) {
			t.Fatalf("missing lease err=%v, want ErrLeaseFenced", err)
		}
		return nil
	})
}
