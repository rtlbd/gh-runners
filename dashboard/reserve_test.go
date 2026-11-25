package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func testReserve(t *testing.T, free *uint64) *Reserve {
	t.Helper()
	r := newReserve(t.TempDir())
	r.freeBytes = func() (uint64, error) { return *free, nil }
	return r
}

func TestReserveIsReallyAllocated(t *testing.T) {
	free := uint64(10 << 30)
	r := testReserve(t, &free)
	if err := r.Ensure(); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(r.path, &st); err != nil {
		t.Fatal(err)
	}
	// A sparse file would hold no space at all.
	if st.Size != reserveSize || st.Blocks*512 < reserveSize {
		t.Fatalf("reserve size %d, allocated %d", st.Size, st.Blocks*512)
	}
	if _, err := os.Stat(r.path + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temporary file left behind")
	}
}

func TestReserveFollowsFreeSpace(t *testing.T) {
	free := uint64(reserveHigh - 1)
	r := testReserve(t, &free)
	if r.Check() || r.present() {
		t.Fatal("must not take the reserve without plenty of free space")
	}
	free = reserveHigh
	if r.Check() || !r.present() {
		t.Fatal("reserve not taken with enough free space")
	}
	free = reserveLow // not below the limit yet
	if r.Check() || !r.present() {
		t.Fatal("reserve given back too early")
	}
	free = reserveLow - 1
	if !r.Check() || r.present() {
		t.Fatal("reserve not given back on a nearly full disk")
	}
	if r.Check() {
		t.Fatal("a second release must report nothing")
	}
	if r.Release("again") {
		t.Fatal("Release without a reserve reported true")
	}
	free = reserveHigh
	if r.Check(); !r.present() {
		t.Fatal("reserve not taken back once there is room")
	}
}

func TestReserveKeepsOtherFiles(t *testing.T) {
	free := uint64(10 << 30)
	r := testReserve(t, &free)
	other := filepath.Join(filepath.Dir(r.path), "dashboard.db")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = r.Ensure()
	free = 0
	r.Check()
	if _, err := os.Stat(other); err != nil {
		t.Fatal("releasing the reserve touched another file")
	}
}

func TestCleanupButtonReleasesReserveOnFullDisk(t *testing.T) {
	for _, tc := range []struct {
		free     uint64
		released bool
	}{{reserveHigh - 1, true}, {10 << 30, false}} {
		app := backupApp(t, nil)
		free := uint64(10 << 30)
		app.reserve.freeBytes = func() (uint64, error) { return free, nil }
		if err := app.reserve.Ensure(); err != nil {
			t.Fatal(err)
		}
		free = tc.free
		r := httptest.NewRequest(http.MethodPost, "/api/maintenance/cleanup", nil)
		r.SetPathValue("op", "cleanup")
		r = r.WithContext(context.WithValue(r.Context(), userKey, &User{ID: 1, Name: "admin"}))
		app.handleMaintenance(httptest.NewRecorder(), r) // the task itself fails: no run.sh here
		if got := !app.reserve.present(); got != tc.released {
			t.Fatalf("free %d MB: released=%v, want %v", tc.free>>20, got, tc.released)
		}
	}
}
