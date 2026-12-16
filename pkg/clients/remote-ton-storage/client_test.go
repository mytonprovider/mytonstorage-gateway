package remotetonstorage

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tonstorage "github.com/xssnick/tonutils-storage/storage"
)

func newTestClient(load func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error)) *client {
	return &client{
		bagsCache:         NewBagsCache(8),
		loadTorrent:       load,
		downloaderTimeout: time.Second,
		torrentFailTTL:    time.Hour,
		flights:           make(map[string]*torrentFlight),
		failUntil:         make(map[string]torrentFail),
		store:             NewVirtualStorage(),
	}
}

func TestGetTorrentParallelLoadOnce(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	c := newTestClient(func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return nil, nil, ErrTimeout
	})

	const n = 8
	errCh := make(chan error, n)
	for range n {
		go func() {
			_, _, err := c.getTorrent(context.Background(), "bag")
			errCh <- err
		}()
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("loadTorrent was not called")
	}
	close(release)

	for i := 0; i < n; i++ {
		if err := <-errCh; err != ErrTimeout {
			t.Fatalf("getTorrent: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("loadTorrent calls = %d, want 1", got)
	}
}

func TestGetTorrentParallelLoadOnceAfterSuccess(t *testing.T) {
	const (
		rounds = 3000
		n      = 8
		repeat = 20
	)

	for range rounds {
		var calls atomic.Int32
		var c *client
		c = newTestClient(func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error) {
			calls.Add(1)
			torrent := &tonstorage.Torrent{}
			c.bagsCache.Set("bag", torrent, nil)
			return torrent, nil, nil
		})

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for range repeat {
					if _, _, err := c.getTorrent(context.Background(), "bag"); err != nil {
						t.Errorf("getTorrent: %v", err)
						return
					}
				}
			}()
		}
		close(start)
		wg.Wait()

		if got := calls.Load(); got != 1 {
			t.Fatalf("loadTorrent calls = %d, want 1", got)
		}
	}
}

func TestGetTorrentFailCacheSkipsLoad(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error) {
		calls.Add(1)
		return nil, nil, ErrTimeout
	})

	if _, _, err := c.getTorrent(context.Background(), "bag"); err != ErrTimeout {
		t.Fatalf("first getTorrent: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls after first = %d, want 1", got)
	}

	if _, _, err := c.getTorrent(context.Background(), "bag"); err != ErrTimeout {
		t.Fatalf("second getTorrent: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls after cached fail = %d, want 1", got)
	}
}

func TestGetTorrentCanceledWaiterDoesNotAbortFlight(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	c := newTestClient(func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return nil, nil, ErrTimeout
	})

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, _, err := c.getTorrent(waiterCtx, "bag")
		waiterDone <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("loadTorrent was not called")
	}

	followerDone := make(chan error, 1)
	go func() {
		_, _, err := c.getTorrent(context.Background(), "bag")
		followerDone <- err
	}()

	time.Sleep(20 * time.Millisecond)
	cancelWaiter()
	select {
	case err := <-waiterDone:
		if err == nil {
			t.Fatal("canceled waiter returned nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return")
	}

	close(release)

	select {
	case err := <-followerDone:
		if err != ErrTimeout {
			t.Fatalf("follower: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not return")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("loadTorrent calls = %d, want 1", got)
	}
}

func TestFailedTorrentLeavesStore(t *testing.T) {
	var c *client
	c = newTestClient(func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error) {
		torrent := tonstorage.NewTorrent("", c.store, nil)
		torrent.BagID = make([]byte, 32)
		_ = c.store.SetTorrent(torrent)
		return torrent, nil, ErrTimeout
	})

	if _, _, err := c.getTorrent(context.Background(), "bag"); err != ErrTimeout {
		t.Fatalf("getTorrent: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(c.store.GetAll()) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("failed torrent is still in the store")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTakeIdleKeepsTouched(t *testing.T) {
	bc := NewBagsCache(8)
	bc.Set("idle", &tonstorage.Torrent{}, nil)
	bc.Set("used", &tonstorage.Torrent{}, nil)
	bc.cache["idle"].lastUsed = time.Now().Add(-time.Hour)
	bc.cache["used"].lastUsed = time.Now().Add(-time.Hour)
	bc.Touch("used")

	if idle := bc.TakeIdle(time.Minute); len(idle) != 1 {
		t.Fatalf("idle entries = %d, want 1", len(idle))
	}
	if _, _, ok := bc.Get("idle"); ok {
		t.Fatal("idle entry is still cached")
	}
	if _, _, ok := bc.Get("used"); !ok {
		t.Fatal("touched entry was taken")
	}
}

type closeCountingDownloader struct {
	tonstorage.TorrentDownloader
	closed atomic.Int32
}

func (d *closeCountingDownloader) Close() {
	d.closed.Add(1)
}

func TestReleaseStopsAndForgetsTorrent(t *testing.T) {
	c := newTestClient(nil)
	torrent := tonstorage.NewTorrent("", c.store, nil)
	torrent.BagID = make([]byte, 32)
	_ = c.store.SetTorrent(torrent)
	if err := torrent.Start(true, false, false); err != nil {
		t.Fatalf("start: %v", err)
	}
	downloader := &closeCountingDownloader{}
	c.bagsCache.Set("bag", torrent, downloader)

	c.releaseTorrents(c.bagsCache.TakeIdle(0))

	if downloader.closed.Load() != 1 {
		t.Fatal("downloader was not closed")
	}
	if active, _ := torrent.IsActive(); active {
		t.Fatal("torrent is still active")
	}
	if got := c.store.GetAll(); len(got) != 0 {
		t.Fatalf("torrents left in the store = %d, want 0", len(got))
	}
}

func TestStreamEmptyFileAtBagEnd(t *testing.T) {
	// The only file is empty and starts right after the header, at a piece the bag does not have.
	torrent := tonstorage.NewTorrent("", NewVirtualStorage(), nil)
	torrent.Info = &tonstorage.TorrentInfo{PieceSize: 128, FileSize: 128, HeaderSize: 128}
	torrent.Header = &tonstorage.TorrentHeader{
		FilesCount:    1,
		TotalNameSize: 1,
		NameIndex:     []uint64{1},
		DataIndex:     []uint64{0},
		Names:         []byte("a"),
	}
	c := newTestClient(func(context.Context, string) (*tonstorage.Torrent, tonstorage.TorrentDownloader, error) {
		return torrent, nil, nil
	})

	fs, err := c.StreamFile(context.Background(), "bag", "a")
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer fs.FileStream.Close()

	done := make(chan error, 1)
	go func() {
		data, err := io.ReadAll(fs.FileStream)
		if err == nil && len(data) != 0 {
			err = errors.New("empty file returned data")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("empty file stream did not end")
	}
}

func TestRemoveTorrentKeepsNewerLoad(t *testing.T) {
	v := NewVirtualStorage()
	older := &tonstorage.Torrent{BagID: make([]byte, 32)}
	newer := &tonstorage.Torrent{BagID: make([]byte, 32)}
	_ = v.SetTorrent(older)
	_ = v.SetTorrent(newer)

	v.RemoveTorrent(older)
	if got := v.GetAll(); len(got) != 1 || got[0] != newer {
		t.Fatal("removing the older torrent dropped the newer one")
	}
	v.RemoveTorrent(newer)
	if got := v.GetAll(); len(got) != 0 {
		t.Fatalf("torrents left = %d, want 0", len(got))
	}
}

func TestPieceDownloadContextSurvivesParentCancel(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, stop := pieceDownloadContext(parent)

	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("piece download context canceled with parent")
	default:
	}

	stop()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("piece download context was not canceled")
	}
}

func TestMeteredStreamCloseStopsPieceDownload(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()

	ctx, stop := pieceDownloadContext(parent)
	stream := &meteredStream{
		ReadCloser: io.NopCloser(strings.NewReader("payload")),
		onClose:    stop,
	}

	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("piece download context canceled with parent")
	default:
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("close did not stop piece download")
	}
}
