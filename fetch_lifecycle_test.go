package shapebundle

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/djylb/lifecycle/backoff"
	"github.com/djylb/lifecycle/rt"
)

type retrySample func(int64) int64

func (s retrySample) Int64N(n int64) int64 { return s(n) }

// legacyDelay is the former retry calculation with a reproducible draw.
func legacyDelay(c FetcherConfig, failures int, src backoff.Source) time.Duration {
	d := c.RetryMin
	for i := 1; i < failures && d < c.RetryMax; i++ {
		d *= 2
	}
	d = min(d, c.RetryMax)
	return d/2 + time.Duration(src.Int64N(int64(d-d/2)))
}

func TestRetryDelayDifferential(t *testing.T) {
	// Unjittered waits are 5, 10, 17, 17 ns. Below includes the top
	// endpoint and rounds the lower endpoint up for odd waits.
	for _, tc := range []struct {
		name string
		src  retrySample
		diff [4]time.Duration
	}{
		{"lowest", func(int64) int64 { return 0 }, [4]time.Duration{1, 0, 1, 1}},
		{"highest", func(n int64) int64 { return n - 1 }, [4]time.Duration{1, 1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := FetcherConfig{URL: "http://x", RetryMin: 5, RetryMax: 17, Jitter: 31, Rand: tc.src}
			f, err := NewFetcher(c)
			if err != nil {
				t.Fatal(err)
			}
			wantRefresh := time.Duration(tc.src.Int64N(int64(c.Jitter)))
			if got, ok := f.delay(0); !ok || got != wantRefresh {
				t.Fatalf("scheduled fetch: delay = %v, scheduled = %t, want %v", got, ok, wantRefresh)
			}
			for i, diff := range tc.diff {
				old := legacyDelay(c, i+1, tc.src)
				got, ok := f.delay(i + 1)
				if !ok || got != old+diff {
					t.Fatalf("failure %d: delay = %v, scheduled = %t, old = %v, want difference %v", i+1, got, ok, old, diff)
				}
			}
		})
	}
}

// legacyWriteAtomic is the pre-migration writer with directory sync supplied
// by the test, so both writers can see the same failure after the rename.
func legacyWriteAtomic(dir, name string, raw []byte, syncDir func(string) error) (err error) {
	file, err := os.CreateTemp(dir, ".bundle-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}
	}()
	if err = file.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		return err
	}
	if _, err = file.Write(raw); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	_ = syncDir(".")
	return nil
}

type cacheSyncFS struct {
	rt.FS
	syncDir func(string) error
}

func (f cacheSyncFS) SyncDir(name string) error { return f.syncDir(name) }

func TestCachePublishDifferential(t *testing.T) {
	for _, writer := range []string{"legacy", "publish"} {
		for _, scenario := range []string{"replace", "sync fails", "replace fails"} {
			t.Run(writer+"/"+scenario, func(t *testing.T) {
				dir := t.TempDir()
				const name = "custom.json"
				path := filepath.Join(dir, name)
				var err error
				if scenario == "replace fails" {
					err = os.Mkdir(path, 0o700)
				} else {
					err = os.WriteFile(path, []byte("old"), 0o644)
				}
				if err != nil {
					t.Fatal(err)
				}
				// Stat the open handle to capture the file ID before replacement,
				// including on Windows where os.Stat can look up the ID lazily.
				target, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				before, err := target.Stat()
				if err := errors.Join(err, target.Close()); err != nil {
					t.Fatal(err)
				}
				root, err := rt.OpenOSFS(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = root.Close() }()
				synced := false
				syncDir := func(name string) error {
					synced = true
					if name != "." {
						t.Fatalf("sync directory = %q", name)
					}
					if scenario == "sync fails" {
						return fs.ErrPermission
					}
					return root.SyncDir(name)
				}

				raw := []byte("new contents")
				if writer == "legacy" {
					err = legacyWriteAtomic(dir, name, raw, syncDir)
				} else {
					err = publishCache(cacheSyncFS{root, syncDir}, name, raw)
				}
				entries, listErr := os.ReadDir(dir)
				if listErr != nil || len(entries) != 1 || entries[0].Name() != name {
					t.Fatalf("entries after write = %v, %v", entries, listErr)
				}
				after, statErr := os.Stat(path)
				if statErr != nil {
					t.Fatal(statErr)
				}
				if scenario == "replace fails" {
					if err == nil || errors.Is(err, rt.ErrNotDurable) || synced || !os.SameFile(before, after) {
						t.Fatalf("failed replacement: err = %v, directory synced = %t, target = %v", err, synced, after)
					}
					return
				}
				if err != nil || !synced || os.SameFile(before, after) {
					t.Fatalf("replacement: err = %v, directory synced = %t, target = %v", err, synced, after)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != string(raw) {
					t.Fatalf("cached contents = %q, %v", got, err)
				}
				if runtime.GOOS != "windows" && after.Mode().Perm() != 0o600 {
					t.Errorf("cache permissions = %v", after.Mode().Perm())
				}
			})
		}
	}
}
