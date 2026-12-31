package syncer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zekihan/external-secrets-sops/internal/decrypt"
	"github.com/zekihan/external-secrets-sops/internal/snapshot"
	"github.com/zekihan/external-secrets-sops/internal/source"
	"github.com/zekihan/external-secrets-sops/internal/testutil"
)

type fakeSource struct {
	revision string
	docs     []source.Document
	err      error
	marker   source.Marker
	fetches  atomic.Int32
}

func (f *fakeSource) Fetch(context.Context) (string, error) {
	f.fetches.Add(1)
	return f.revision, f.err
}
func (f *fakeSource) Cached() (source.Marker, error) {
	if f.marker.Revision == "" {
		return source.Marker{}, errors.New("no cache")
	}
	return f.marker, nil
}
func (f *fakeSource) Documents(context.Context, string) ([]source.Document, error) {
	return f.docs, nil
}
func (f *fakeSource) Save(ctx context.Context, r string, at time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.marker = source.Marker{Revision: r, ValidatedAt: at}
	return nil
}
func TestRefreshAndRestore(t *testing.T) {
	cfg := testutil.Config(t)
	store := new(snapshot.Store)
	src := &fakeSource{
		revision: "one",
		docs: []source.Document{
			{Project: "project", Config: "app", Environment: "dev", Encrypted: []byte("a: one")},
		},
	}
	var logs bytes.Buffer
	w := New(
		cfg.Refresh,
		src,
		snapshot.NewBuilder(cfg, testutil.Plain{}),
		store,
		slog.New(slog.NewJSONHandler(&logs, nil)),
	)
	if err := w.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := store.Load()
	src.revision = "two"
	src.docs[0].Encrypted = []byte("a: [SECRET_CANARY]")
	if err := w.refresh(t.Context()); err == nil {
		t.Fatal("bad revision accepted")
	}
	if store.Load() != first {
		t.Fatal("failed revision replaced snapshot")
	}
	for _, plain := range []string{
		"a: {$ref: missing}",
		"a: {$template: '${a}'}",
		"a: {$template: 'SECRET_CANARY${missing}'}",
	} {
		src.docs[0].Encrypted = []byte(plain)
		if err := w.refresh(t.Context()); err == nil {
			t.Fatal("invalid template revision accepted")
		}
		if store.Load() != first || src.marker.Revision != "one" {
			t.Fatal("failed template changed active snapshot or cache marker")
		}
	}
	src.err = errors.New("SECRET_CANARY")
	if err := w.refresh(t.Context()); err == nil {
		t.Fatal("fetch failure ignored")
	}
	if bytes.Contains(logs.Bytes(), []byte("SECRET_CANARY")) {
		t.Fatal("diagnostics leak")
	}
	src.err = nil
	src.revision = "one"
	src.docs[0].Encrypted = []byte("a: [invalid]")
	if err := w.refresh(t.Context()); err != nil {
		t.Fatal("unchanged revision rebuilt")
	}
	if !store.Load().ValidatedAt().After(first.ValidatedAt()) {
		t.Fatal("freshness not renewed")
	}
	src.docs[0].Encrypted = []byte("a: one")
	restored := new(snapshot.Store)
	New(
		cfg.Refresh,
		src,
		snapshot.NewBuilder(cfg, testutil.Plain{}),
		restored,
		testutil.Logger(),
	).restore(t.Context())
	if restored.Load() == nil || restored.Load().Revision() != "one" {
		t.Fatal("cached restore failed")
	}
	src.revision = "three"
	src.docs = []source.Document{
		{Project: "project", Config: "different", Environment: "dev", Encrypted: []byte("{}")},
	}
	if err := w.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.Load().
		Values(snapshot.Key{Project: "project", Config: "app", Environment: "dev"}); ok {
		t.Fatal("deleted document retained")
	}
}

type saveHookSource struct {
	*source.Repository
	save func(context.Context, string, time.Time) error
}

func (s saveHookSource) Save(ctx context.Context, revision string, at time.Time) error {
	return s.save(ctx, revision, at)
}

func TestRefreshCancellationAtCacheCommit(t *testing.T) {
	for _, afterCommit := range []bool{false, true} {
		name := "before commit"
		if afterCommit {
			name = "after commit"
		}
		t.Run(name, func(t *testing.T) {
			cfg := testutil.Config(t)
			remote := testutil.InitRepo(t, cfg.Git.URL, cfg.Git.Branch)
			file := "generated/project/app/dev/values.yaml"
			first := testutil.Commit(
				t, remote, map[string][]byte{file: testutil.Encrypt(t, "a: first")},
			)
			repo, err := source.New(cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			src := &saveHookSource{Repository: repo, save: repo.Save}
			store := new(snapshot.Store)
			builder := snapshot.NewBuilder(cfg, decrypt.SOPS{})
			worker := New(cfg.Refresh, src, builder, store, testutil.Logger())
			if err = worker.refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			previous := store.Load()
			second := testutil.Commit(
				t, remote, map[string][]byte{file: testutil.Encrypt(t, "a: second")},
			)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			src.save = func(attempt context.Context, revision string, at time.Time) error {
				if !afterCommit {
					cancel()
				}
				err := repo.Save(attempt, revision, at)
				if afterCommit {
					cancel()
				}
				return err
			}
			err = worker.refresh(ctx)
			reopened, openErr := source.New(cfg, "")
			if openErr != nil {
				t.Fatal(openErr)
			}
			restored := new(snapshot.Store)
			New(cfg.Refresh, reopened, builder, restored, testutil.Logger()).restore(t.Context())
			current, cached := store.Load(), restored.Load()
			if cached == nil {
				t.Fatal("restart did not restore a snapshot")
			}
			want := first
			if afterCommit {
				want = second
			}
			if current.Revision() != want || cached.Revision() != want ||
				!cached.ValidatedAt().Equal(current.ValidatedAt()) {
				t.Fatalf(
					"active=%s restored=%s want=%s",
					current.Revision(),
					cached.Revision(),
					want,
				)
			}
			if afterCommit {
				if err != nil {
					t.Fatalf("committed refresh returned %v", err)
				}
			} else if !errors.Is(err, context.Canceled) || current != previous {
				t.Fatalf(
					"canceled refresh returned %v, replaced snapshot=%v",
					err,
					current != previous,
				)
			}
		})
	}
}

type blockingDecrypt struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (d *blockingDecrypt) Decrypt(context.Context, []byte) ([]byte, error) {
	if d.calls.Add(1) == 1 {
		close(d.started)
		<-d.release
	}
	return []byte("a: b"), nil
}
func TestCoalescingAndBlockedDeadline(t *testing.T) {
	cfg := testutil.Config(t)
	cfg.Refresh.Timeout = 20 * time.Millisecond
	cfg.Refresh.Interval = time.Hour
	d := &blockingDecrypt{started: make(chan struct{}), release: make(chan struct{})}
	src := &fakeSource{
		revision: "one",
		docs: []source.Document{
			{Project: "project", Config: "app", Environment: "dev", Encrypted: []byte("a: b")},
		},
	}
	store := new(snapshot.Store)
	w := New(cfg.Refresh, src, snapshot.NewBuilder(cfg, d), store, testutil.Logger())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	<-d.started
	for range 1000 {
		w.Trigger()
	}
	<-time.After(40 * time.Millisecond)
	if src.fetches.Load() != 1 || !w.Status().Updating {
		t.Fatal("overlapping refresh while backend blocked")
	}
	close(d.release)
	testutil.Eventually(t, func() bool { return store.Load() != nil && w.Status().Successes == 1 })
	cancel()
	<-done
	if src.fetches.Load() != 2 || w.Status().Failures != 1 {
		t.Fatalf("triggers not coalesced: %d, %+v", src.fetches.Load(), w.Status())
	}
}
func TestRetry(t *testing.T) {
	cfg := testutil.Config(t)
	cfg.Refresh.Interval = time.Hour
	cfg.Refresh.RetryMin = 5 * time.Millisecond
	cfg.Refresh.RetryMax = 10 * time.Millisecond
	src := &fakeSource{err: errors.New("offline")}
	w := New(
		cfg.Refresh,
		src,
		snapshot.NewBuilder(cfg, testutil.Plain{}),
		new(snapshot.Store),
		testutil.Logger(),
	)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	testutil.Eventually(t, func() bool { return w.Status().Failures >= 3 })
	cancel()
	<-done
}

type delayedCache struct {
	*source.Repository
	reads int
}

func (s *delayedCache) Cached() (source.Marker, error) {
	s.reads++
	if s.reads == 1 {
		return source.Marker{}, errors.New("cache temporarily unavailable")
	}
	return s.Repository.Cached()
}

func TestRetryCacheRestore(t *testing.T) {
	for _, mode := range []string{"offline", "rejected candidate"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testutil.Config(t)
			cfg.Limits.DecryptWorkers = 1
			cfg.Refresh.RetryMin = 5 * time.Millisecond
			cfg.Refresh.RetryMax = 10 * time.Millisecond
			remote := testutil.InitRepo(t, cfg.Git.URL, cfg.Git.Branch)
			file := "generated/project/app/dev/values.yaml"
			good := testutil.Commit(t, remote, map[string][]byte{file: []byte("a: one")})
			repo, err := source.New(cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := repo.Fetch(t.Context()); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-time.Hour)
			if err := repo.Save(t.Context(), good, at); err != nil {
				t.Fatal(err)
			}
			if mode == "offline" {
				if err := os.Rename(cfg.Git.URL, cfg.Git.URL+"-offline"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Rename(cfg.Git.URL+"-offline", cfg.Git.URL) })
			} else {
				testutil.Commit(t, remote, map[string][]byte{file: []byte("a: [invalid]")})
			}

			restarted, err := source.New(cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			src := &delayedCache{Repository: restarted}
			store := new(snapshot.Store)
			builder := snapshot.NewBuilder(cfg, testutil.Plain{})
			w := New(cfg.Refresh, src, builder, store, testutil.Logger())
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { w.Run(ctx); close(done) }()
			testutil.Eventually(t, func() bool { return w.Status().Failures >= 3 })
			cancel()
			<-done

			current := store.Load()
			if current == nil || current.Revision() != good {
				t.Fatal("failed refreshes did not recover the validated cache")
			}
			if !current.ValidatedAt().Equal(at) || current.Ready(time.Now(), time.Minute) {
				t.Fatal("offline restoration renewed freshness")
			}
			if successes := w.Status().Successes; src.reads != 2 || successes != 0 {
				t.Fatalf("cache reads = %d, refresh successes = %d", src.reads, successes)
			}
		})
	}
}

func TestCompositionRollbackAndRestart(t *testing.T) {
	cfg := testutil.Config(t)
	store := new(snapshot.Store)
	src := &fakeSource{}
	worker := New(
		cfg.Refresh,
		src,
		snapshot.NewBuilder(cfg, testutil.Plain{}),
		store,
		testutil.Logger(),
	)
	old := []byte("PASSWORD: old-synthetic\nACL: {$template: '${PASSWORD | sha256}'}\n")
	newer := []byte("PASSWORD: new-synthetic\nACL: {$template: '${PASSWORD | sha256}'}\n")
	for _, revision := range []string{"legacy", "candidate", "invalid", "legacy"} {
		src.revision = revision
		body := old
		if revision == "candidate" {
			body = newer
		}
		if revision == "invalid" {
			body = []byte("ACL: {$ref: missing}\n")
		}
		src.docs = []source.Document{
			{Project: "project", Config: "app", Environment: "dev", Encrypted: body},
		}
		previous := store.Load()
		err := worker.refresh(t.Context())
		if revision == "invalid" {
			if err == nil || store.Load() != previous || src.marker.Revision != "candidate" {
				t.Fatal("rejected candidate changed recovery state")
			}
			// A replacement process restores the last accepted encrypted revision.
			src.docs[0].Encrypted = newer
		} else if err != nil {
			t.Fatal(err)
		}
		restored := new(snapshot.Store)
		New(
			cfg.Refresh,
			src,
			snapshot.NewBuilder(cfg, testutil.Plain{}),
			restored,
			testutil.Logger(),
		).restore(t.Context())
		if restored.Load() == nil || restored.Load().Revision() != src.marker.Revision {
			t.Fatal("replacement did not restore accepted revision")
		}
		key := snapshot.Key{Project: "project", Config: "app", Environment: "dev"}
		want, _ := store.Load().Values(key)
		got, _ := restored.Load().Values(key)
		if got["ACL"] != want["ACL"] || len(got["ACL"]) != 64 {
			t.Fatal("replacement changed sha256 output")
		}
	}
}
