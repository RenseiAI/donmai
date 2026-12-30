package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// watchedFile is a config file under a running watcher. The tests that use it
// run in a synctest bubble, so its waits take no real time.
type watchedFile struct {
	t      *testing.T
	path   string
	stop   func()
	log    *lockedBuffer
	mu     sync.Mutex
	loads  [][]string
	during func()
	// loading is set while a load runs, overlapped if another one began meanwhile.
	loading, overlapped bool
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) count(text string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), text)
}

func watchedYAML(projects ...string) []byte {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nkind: DaemonConfig\nmachine: {id: m1}\norchestrator: {url: https://example.test, authToken: stub}\nprojects:\n")
	for _, id := range projects {
		fmt.Fprintf(&b, "  - {id: %s, repository: github.com/x/%s}\n", id, id)
	}
	return []byte(b.String())
}

// watchFile starts a watcher on path, which the caller has set up. The default
// logger is replaced until the test ends, so its tests are not parallel.
func watchFile(t *testing.T, path string) *watchedFile {
	t.Helper()
	return watchFileWithin(t.Context(), t, path)
}

func watchFileWithin(ctx context.Context, t *testing.T, path string) *watchedFile {
	t.Helper()
	f := &watchedFile{t: t, path: path, log: &lockedBuffer{}}
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f.log, nil)))
	t.Cleanup(func() { slog.SetDefault(prior) })
	stop, err := startYamlWatcher(ctx, path, func(cfg *Config) {
		var ids []string
		for _, p := range cfg.Projects {
			ids = append(ids, p.ID)
		}
		f.mu.Lock()
		f.loads = append(f.loads, ids)
		f.overlapped = f.overlapped || f.loading
		f.loading = true
		during := f.during
		f.during = nil
		f.mu.Unlock()
		if during != nil {
			during()
		}
		f.mu.Lock()
		f.loading = false
		f.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("start watcher: %v", err)
	}
	t.Cleanup(stop)
	f.stop = stop
	return f
}

func (f *watchedFile) write(path string, content []byte) {
	f.t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		f.t.Fatalf("write %s: %v", filepath.Base(path), err)
	}
}

// settle lets the watcher look often enough to load whatever has changed.
func (f *watchedFile) settle() {
	time.Sleep(4 * yamlWatchInterval)
	synctest.Wait()
}

func (f *watchedFile) requireLoads(when string, want ...[]string) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.EqualFunc(f.loads, want, slices.Equal[[]string]) {
		f.t.Fatalf("%s: loaded %v, want %v", when, f.loads, want)
	}
}

func TestYamlWatcher(t *testing.T) {
	alpha, beta := []string{"alpha"}, []string{"alpha", "beta"}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, path string)
	}{
		{"an edit is loaded once", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.settle()
			f.requireLoads("before an edit")
			f.write(path, watchedYAML(beta...))
			f.settle()
			f.requireLoads("after the edit", beta)
		}},
		{"an edit takes effect within two looks", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.write(path, watchedYAML(beta...))
			time.Sleep(2 * yamlWatchInterval)
			synctest.Wait()
			f.requireLoads("after two looks", beta)
		}},
		{"a replaced file with the same size and time", func(t *testing.T, path string) {
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			f := watchFile(t, path)
			next := path + ".tmp"
			f.write(next, watchedYAML("gamma"))
			if err := os.Chtimes(next, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, path); err != nil {
				t.Fatal(err)
			}
			f.settle()
			f.requireLoads("after the replacement", []string{"gamma"})
		}},
		{"an edit in place with the same size", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.write(path, watchedYAML("gamma"))
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
			f.settle()
			f.requireLoads("after the edit", []string{"gamma"})
		}},
		{"an edit in place with the same time", func(t *testing.T, path string) {
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			f := watchFile(t, path)
			f.write(path, watchedYAML(beta...))
			if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
				t.Fatal(err)
			}
			f.settle()
			f.requireLoads("after the edit", beta)
		}},
		{"a file that is still being written", func(t *testing.T, path string) {
			f := watchFile(t, path)
			// The last look before a step sees a different file than the one after it.
			time.Sleep(yamlWatchInterval / 2)
			for step := range 5 {
				f.write(path, append([]byte("projects: [\n"), bytes.Repeat([]byte("#\n"), step)...))
				time.Sleep(yamlWatchInterval)
			}
			f.write(path, watchedYAML(beta...))
			f.settle()
			f.requireLoads("after the last step", beta)
			if n := f.log.count("reload failed"); n != 0 {
				t.Fatalf("an unfinished file was loaded %d times", n)
			}
		}},
		{"an edit during a load", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.during = func() {
				f.write(path, watchedYAML("alpha", "beta", "gamma"))
				time.Sleep(10 * yamlWatchInterval)
			}
			f.write(path, watchedYAML(beta...))
			time.Sleep(20 * yamlWatchInterval)
			synctest.Wait()
			f.requireLoads("after both edits", beta, []string{"alpha", "beta", "gamma"})
			// An older load that ended late would undo the newer one.
			if f.overlapped {
				t.Fatal("the second load began before the first one had ended")
			}
		}},
		{"an invalid file", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.write(path, []byte("projects: [\n"))
			f.settle()
			f.requireLoads("after the invalid edit")
			if n := f.log.count("[yaml-watcher] reload failed"); n != 1 {
				t.Fatalf("the invalid file was reported %d times, want once", n)
			}
			f.write(path, watchedYAML(beta...))
			f.settle()
			f.requireLoads("after the correction", beta)
		}},
		{"a file that is deleted and comes back", func(t *testing.T, path string) {
			f := watchFile(t, path)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			f.settle()
			f.requireLoads("after the deletion")
			if n := f.log.count("[yaml-watcher] config missing"); n != 1 {
				t.Fatalf("the missing file was reported %d times, want once", n)
			}
			f.write(path, watchedYAML(alpha...))
			f.settle()
			f.requireLoads("after its return", alpha)
		}},
		{"a file that is missing at the start", func(t *testing.T, path string) {
			f := watchFile(t, filepath.Join(filepath.Dir(path), "later", "daemon.yaml"))
			if n := f.log.count("config path missing at startup"); n != 1 {
				t.Fatalf("the missing file was reported %d times, want once", n)
			}
			if err := os.Mkdir(filepath.Dir(f.path), 0o700); err != nil {
				t.Fatal(err)
			}
			f.write(f.path, watchedYAML(alpha...))
			f.settle()
			f.requireLoads("after its creation", alpha)
		}},
		{"the target of a symbolic link", func(t *testing.T, path string) {
			link := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.Symlink(path, link); err != nil {
				t.Fatal(err)
			}
			f := watchFile(t, link)
			f.settle()
			f.requireLoads("before an edit")
			f.write(path, watchedYAML(beta...))
			f.settle()
			f.requireLoads("after an edit of the target", beta)
		}},
		{"another file in the directory", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.write(filepath.Join(filepath.Dir(path), "other.yaml"), watchedYAML(beta...))
			f.settle()
			f.requireLoads("after an edit of another file")
		}},
		{"a stopped watcher", func(t *testing.T, path string) {
			f := watchFile(t, path)
			f.write(path, watchedYAML(beta...))
			time.Sleep(yamlWatchInterval + yamlWatchInterval/2)
			f.stop()
			f.settle()
			f.requireLoads("after the stop")
		}},
		{"a watcher whose context has ended", func(t *testing.T, path string) {
			ctx, cancel := context.WithCancel(t.Context())
			f := watchFileWithin(ctx, t, path)
			f.write(path, watchedYAML(beta...))
			time.Sleep(yamlWatchInterval + yamlWatchInterval/2)
			cancel()
			f.settle()
			f.requireLoads("after the end of the context")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.WriteFile(path, watchedYAML(alpha...), 0o600); err != nil {
				t.Fatalf("seed yaml: %v", err)
			}
			synctest.Test(t, func(t *testing.T) { tc.run(t, path) })
		})
	}
}

// TestDaemonFollowsItsConfigFileUntilItStops drives the watcher that Start sets up.
func TestDaemonFollowsItsConfigFileUntilItStops(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	write := func(projects ...string) {
		t.Helper()
		if err := os.WriteFile(path, watchedYAML(projects...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("alpha")
	d := New(Options{ConfigPath: path, SkipRegistration: true, SkipWizard: true})
	if err := d.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	stop := sync.OnceFunc(func() { _ = d.Stop(context.Background()) })
	t.Cleanup(stop)
	projects := func() int { return len(d.Config().Projects) }
	write("alpha", "beta")
	waitFor(t, time.Minute, "the edit to take effect", func() bool { return projects() == 2 })
	stop()
	write("alpha", "beta", "gamma")
	time.Sleep(4 * yamlWatchInterval)
	if got := projects(); got != 2 {
		t.Fatalf("projects after the stop = %d, want the 2 from before", got)
	}
}

func TestStartYamlWatcher_EmptyPathRejected(t *testing.T) {
	t.Parallel()
	_, err := startYamlWatcher(context.Background(), "", func(*Config) {})
	if err == nil {
		t.Fatal("want error for empty path")
	}
}
