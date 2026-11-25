package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// A full disk must not lock the operator out: the dashboard is how the disk gets cleaned up.
// SQLite needs a little free space to open its database (WAL files) and to store a login, and
// Docker needs some to prune. So the dashboard keeps a reserve file in its data directory and
// deletes it as soon as the disk is (nearly) full; it puts it back once there is room again.

const (
	reserveName = ".disk-reserve"
	reserveSize = 64 << 20
	reserveLow  = 32 << 20        // free space below this: give the reserve back
	reserveHigh = 4 * reserveSize // and take it again only with this much free
)

// Reserve keeps the reserve file in dir. freeBytes is replaceable in tests.
type Reserve struct {
	path      string
	freeBytes func() (uint64, error)
}

func newReserve(dir string) *Reserve {
	r := &Reserve{path: filepath.Join(dir, reserveName)}
	r.freeBytes = func() (uint64, error) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(dir, &st); err != nil {
			return 0, err
		}
		return st.Bavail * uint64(st.Bsize), nil
	}
	return r
}

func (r *Reserve) present() bool {
	fi, err := os.Stat(r.path)
	return err == nil && fi.Size() >= reserveSize
}

// Release deletes the reserve. It reports whether there was one.
func (r *Reserve) Release(why string) bool {
	if _, err := os.Stat(r.path); err != nil {
		return false
	}
	if err := os.Remove(r.path); err != nil {
		log.Printf("disk reserve: %v", err)
		return false
	}
	log.Printf("disk reserve: released %d MB (%s)", reserveSize>>20, why)
	return true
}

// Ensure creates the reserve when there is plenty of free space. The space is really allocated
// (fallocate, or written out where that is not supported): a sparse file would reserve nothing.
func (r *Reserve) Ensure() error {
	if r.present() {
		return nil
	}
	free, err := r.freeBytes()
	if err != nil || free < reserveHigh {
		return err
	}
	tmp := r.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Fallocate(int(f.Fd()), 0, 0, reserveSize); err != nil {
		if !errors.Is(err, syscall.EOPNOTSUPP) && !errors.Is(err, syscall.ENOSYS) {
			f.Close()
			os.Remove(tmp)
			return fmt.Errorf("allocate reserve: %w", err)
		}
		buf := make([]byte, 1<<20)
		for n := 0; n < reserveSize; n += len(buf) {
			if _, err := f.Write(buf); err != nil {
				f.Close()
				os.Remove(tmp)
				return fmt.Errorf("write reserve: %w", err)
			}
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, r.path)
}

// Check gives the reserve back when free space is low and takes it again when there is room.
// It reports whether it released the reserve.
func (r *Reserve) Check() bool {
	free, err := r.freeBytes()
	if err != nil {
		return false
	}
	if free < reserveLow {
		return r.Release(fmt.Sprintf("only %d MB free", free>>20))
	}
	if err := r.Ensure(); err != nil {
		log.Printf("disk reserve: %v", err)
	}
	return false
}

// Loop checks the free space every 15 seconds until ctx ends.
func (r *Reserve) Loop(ctx context.Context, onRelease func()) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if r.Check() && onRelease != nil {
			onRelease()
		}
	}
}
