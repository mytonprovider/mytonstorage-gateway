// This code is copypasted from the tonutils-proxy package and modified.
// Original package:
// https://github.com/xssnick/Tonutils-Proxy
// According to the license, this code is licensed under the Apache License 2.0
// See the LICENSE file in the original package for more details.
package remotetonstorage

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/adnl/dht"
	"github.com/xssnick/tonutils-go/liteclient"
	tonstorage "github.com/xssnick/tonutils-storage/storage"

	tonapi "mytonstorage-gateway/pkg/clients/ton-storage"
	"mytonstorage-gateway/pkg/constants"
)

var ErrNotFound = errors.New("not found")
var ErrTimeout = errors.New("timeout")

type Client interface {
	StreamFile(ctx context.Context, bagID, path string) (s FileStream, err error)
	ListFiles(ctx context.Context, bagID string) (BagInfo, error)
	Close()
}

type BagInfo struct {
	Description string
	TotalSize   uint64
	PeersCount  int
	Files       []tonapi.File
}

type FileStream struct {
	FileStream io.ReadCloser
	Size       uint64
	PeersCount int
}

type torrentFlight struct {
	done    chan struct{}
	torrent *tonstorage.Torrent
	err     error
}

type torrentFail struct {
	until time.Time
	err   error
}

type client struct {
	netMgr     adnl.NetManager
	dhtGateway *adnl.Gateway
	dhtClient  *dht.Client

	bagsCache *BagsCache

	loadTorrent    func(ctx context.Context, bagID string) (*tonstorage.Torrent, error)
	headerTimeout  time.Duration
	torrentFailTTL time.Duration
	flightMu       sync.Mutex
	flights        map[string]*torrentFlight
	failMu         sync.Mutex
	failUntil      map[string]torrentFail

	metrics *RemoteTONStorageMetrics

	storageKey  ed25519.PrivateKey
	storageGate *adnl.Gateway
	srv         *tonstorage.Server
	conn        *tonstorage.Connector

	store *VirtualStorage

	stopCleaner context.CancelFunc
}

func (c *client) StreamFile(ctx context.Context, bagID, path string) (FileStream, error) {
	start := time.Now()
	torrent, err := c.getTorrent(ctx, bagID)
	if err != nil {
		if errors.Is(err, ErrTimeout) && torrent != nil {
			peers := torrent.GetPeers()
			if c.metrics != nil {
				c.metrics.streamFileReqs.WithLabelValues("timeout").Inc()
			}
			return FileStream{PeersCount: len(peers)}, ErrTimeout
		}
		if c.metrics != nil {
			c.metrics.streamFileReqs.WithLabelValues("error").Inc()
		}
		return FileStream{}, err
	}

	fileInfo, err := torrent.GetFileOffsets(path)
	if err != nil {
		if c.metrics != nil {
			c.metrics.streamFileReqs.WithLabelValues("not_found").Inc()
		}
		return FileStream{}, err
	}

	// The caller cancels ctx when the handler returns, before fasthttp reads the body.
	// Piece download must outlive that cancel and stop when the reader is closed.
	dlCtx, stopDownload := pieceDownloadContext(ctx)

	pr, pw := io.Pipe()

	// metrics wrapping reader
	var firstByteOnce sync.Once
	if c.metrics != nil {
		c.metrics.activeStreams.Inc()
	}

	wrapped := &meteredStream{
		ReadCloser:    pr,
		start:         start,
		metrics:       c.metrics,
		firstByteOnce: &firstByteOnce,
		ttfbObserved:  false,
		onClose:       stopDownload,
		size:          fileInfo.Size,
	}

	go func() {
		// An empty file may point at a piece past the end of the bag that no peer has.
		if fileInfo.Size == 0 {
			_ = pw.Close()
			return
		}

		// The prefetcher walks only this mask; the library sizes it the same way for the header.
		pieces := make([]byte, fileInfo.ToPiece+1)
		for p := fileInfo.FromPiece; p <= fileInfo.ToPiece; p++ {
			pieces[p] = 1
		}
		fetch := tonstorage.NewPreFetcher(dlCtx, torrent, func(event tonstorage.Event) {}, 64, pieces)
		defer fetch.Stop()
		defer pw.Close()

		for p := fileInfo.FromPiece; p <= fileInfo.ToPiece; p++ {
			select {
			case <-dlCtx.Done():
				_ = pw.CloseWithError(dlCtx.Err())
				return
			default:
			}

			c.bagsCache.Touch(bagID)
			data, _, err := fetch.WaitGet(dlCtx, p)
			if err != nil {
				_ = pw.CloseWithError(fmt.Errorf("failed to download piece %d: %w", p, err))
				return
			}
			part := data
			if p == fileInfo.ToPiece {
				part = part[:fileInfo.ToPieceOffset]
			}
			if p == fileInfo.FromPiece {
				part = part[fileInfo.FromPieceOffset:]
			}
			if len(part) > 0 {
				if _, err = pw.Write(part); err != nil {
					_ = pw.CloseWithError(err)
					return
				}
			}
			fetch.Free(p)
		}
	}()

	if c.metrics != nil {
		c.metrics.streamFileReqs.WithLabelValues("success").Inc()
	}

	peers := torrent.GetPeers()
	return FileStream{
		FileStream: wrapped,
		Size:       fileInfo.Size,
		PeersCount: len(peers),
	}, nil
}

// pieceDownloadContext detaches piece fetching from the caller's cancel and
// bounds it by the same deadline the HTTP handler uses for the response body.
func pieceDownloadContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), time.Duration(constants.FileDownloadTimeoutSeconds)*time.Second)
}

// ListFiles returns all files in the bag with sizes by loading the torrent header via ADNL.
func (c *client) ListFiles(ctx context.Context, bagID string) (info BagInfo, err error) {
	start := time.Now()
	defer func() {
		result := "success"
		if err != nil {
			result = "error"
			if errors.Is(err, ErrTimeout) {
				result = "timeout"
			}
		}

		if c.metrics != nil {
			c.metrics.listFilesReqs.WithLabelValues(result).Inc()
			c.metrics.listFilesDuration.WithLabelValues(result).Observe(time.Since(start).Seconds())
		}
	}()

	torrent, err := c.getTorrent(ctx, bagID)
	if err != nil {
		if errors.Is(err, ErrTimeout) && torrent != nil {
			peers := torrent.GetPeers()
			return BagInfo{
				PeersCount: len(peers),
			}, ErrTimeout
		}

		return BagInfo{}, fmt.Errorf("failed to get torrent: %w", err)
	}

	files := make([]tonapi.File, 0, torrent.Header.FilesCount)
	for i := uint32(0); i < torrent.Header.FilesCount; i++ {
		info, err := torrent.GetFileOffsetsByID(i)
		if err != nil {
			return BagInfo{}, fmt.Errorf("failed to read file %d: %w", i, err)
		}
		files = append(files, tonapi.File{
			Index: info.Index,
			Name:  info.Name,
			Size:  info.Size,
		})
	}

	return BagInfo{
		TotalSize:   torrent.Info.FileSize,
		Description: torrent.Info.Description.Value,
		PeersCount:  len(torrent.GetPeers()),
		Files:       files,
	}, nil
}

func (c *client) Close() {
	if c == nil {
		return
	}
	if c.stopCleaner != nil {
		c.stopCleaner()
	}
	if c.srv != nil {
		c.srv.Stop()
	}
	if c.storageGate != nil {
		c.storageGate.Close()
	}
	if c.dhtClient != nil {
		c.dhtClient.Close()
	}
	if c.dhtGateway != nil {
		c.dhtGateway.Close()
	}
	if c.netMgr != nil {
		c.netMgr.Close()
	}
}

func (c *client) getTorrent(ctx context.Context, bagID string) (*tonstorage.Torrent, error) {
	// One lock for the checks and the flight lookup: a flight that finishes in between would be missed.
	c.flightMu.Lock()
	if t, ok := c.bagsCache.Get(bagID); ok {
		c.flightMu.Unlock()
		return t, nil
	}

	if failErr, ok := c.torrentRecentlyFailed(bagID); ok {
		c.flightMu.Unlock()
		return nil, failErr
	}

	flight, running := c.flights[bagID]
	if !running {
		flight = &torrentFlight{done: make(chan struct{})}
		c.flights[bagID] = flight
		go c.runTorrentFlight(flight, bagID)
	}
	c.flightMu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return flight.torrent, flight.err
	}
}

func (c *client) runTorrentFlight(flight *torrentFlight, bagID string) {
	loadCtx, cancel := context.WithTimeout(context.Background(), c.headerTimeout)
	defer cancel()

	load := c.loadTorrent
	if load == nil {
		load = c.doLoadTorrent
	}

	if c.metrics != nil {
		c.metrics.headerLoadsInFlight.Inc()
	}
	t, err := load(loadCtx, bagID)
	if c.metrics != nil {
		c.metrics.headerLoadsInFlight.Dec()
	}
	flight.torrent = t
	flight.err = err
	if err != nil {
		c.rememberTorrentFail(bagID, err)
	}
	close(flight.done)
	c.dropTorrentFlight(bagID, flight)

	// Waiters are released first: forgetting waits for the torrent's goroutines.
	if err != nil && t != nil {
		c.forgetTorrent(t)
	}
}

func (c *client) cleaner(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
		c.releaseTorrents(c.bagsCache.TakeIdle(constants.RemoteTorrentIdleTimeout))
	}
}

func (c *client) releaseTorrents(torrents []*tonstorage.Torrent) {
	for _, t := range torrents {
		c.forgetTorrent(t)
	}
}

// tonutils-storage's start goroutine stores the torrent again after the header; remove only after it exits.
func (c *client) forgetTorrent(t *tonstorage.Torrent) {
	t.Stop()
	t.Wait()
	c.store.RemoveTorrent(t)
}

func (c *client) dropTorrentFlight(bagID string, flight *torrentFlight) {
	c.flightMu.Lock()
	defer c.flightMu.Unlock()
	if c.flights[bagID] == flight {
		delete(c.flights, bagID)
	}
}

func (c *client) torrentRecentlyFailed(bagID string) (error, bool) {
	c.failMu.Lock()
	defer c.failMu.Unlock()

	entry, ok := c.failUntil[bagID]
	if !ok {
		return nil, false
	}
	if time.Now().Before(entry.until) {
		return entry.err, true
	}
	delete(c.failUntil, bagID)
	return nil, false
}

func (c *client) rememberTorrentFail(bagID string, err error) {
	c.failMu.Lock()
	defer c.failMu.Unlock()
	c.failUntil[bagID] = torrentFail{
		until: time.Now().Add(c.torrentFailTTL),
		err:   err,
	}
}

func (c *client) doLoadTorrent(ctx context.Context, bagID string) (torrent *tonstorage.Torrent, err error) {
	id, err := hex.DecodeString(bagID)
	if err != nil {
		err = fmt.Errorf("invalid bag id hex: %w", err)
		return
	}

	torrent = tonstorage.NewTorrent("", c.store, c.conn)
	torrent.BagID = id
	_ = c.store.SetTorrent(torrent)

	if err = torrent.Start(true, false, false); err != nil {
		err = fmt.Errorf("failed to start torrent: %w", err)
		return
	}

	hStart := time.Now()
	if loadHeader(ctx, torrent, constants.RemoteHeaderRestartAfter, constants.RemoteHeaderRestarts) != nil {
		err = ErrTimeout
		if c.metrics != nil {
			c.metrics.downloaderCreations.WithLabelValues("timeout").Inc()
			c.metrics.downloaderCreationDuration.WithLabelValues("timeout").Observe(time.Since(hStart).Seconds())
		}
		return
	}
	if c.metrics != nil {
		c.metrics.downloaderCreations.WithLabelValues("success").Inc()
		c.metrics.downloaderCreationDuration.WithLabelValues("success").Observe(time.Since(hStart).Seconds())
	}

	if evicted := c.bagsCache.Set(bagID, torrent); len(evicted) > 0 {
		go c.releaseTorrents(evicted)
	}

	return
}

// tonutils-storage connects to three nodes at a time and gives a silent one 45 seconds. A restart frees the slots,
// and the nodes already tried are skipped for at least 30 seconds.
func loadHeader(ctx context.Context, t *tonstorage.Torrent, restartAfter time.Duration, restarts int) error {
	for range restarts {
		attemptCtx, cancel := context.WithTimeout(ctx, restartAfter)
		err := waitHeader(attemptCtx, t)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		t.Stop()
		t.Wait()
		if err = t.Start(true, false, false); err != nil {
			return fmt.Errorf("failed to restart torrent: %w", err)
		}
	}
	return waitHeader(ctx, t)
}

// IsActive's second value is activeUpload && Header != nil, so after Start(true, ...) it reports a loaded header.
func waitHeader(ctx context.Context, t *tonstorage.Torrent) error {
	for {
		if _, headerLoaded := t.IsActive(); headerLoaded {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func NewClient(ctx context.Context, configURL string, cache *BagsCache, metrics *RemoteTONStorageMetrics) (Client, error) {
	if configURL == "" {
		configURL = "https://ton-blockchain.github.io/global.config.json"
	}
	cfg, err := liteclient.GetConfigFromUrl(ctx, configURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch TON global config: %w", err)
	}

	dl, err := adnl.DefaultListener(":")
	if err != nil {
		return nil, fmt.Errorf("failed to create adnl listener: %w", err)
	}
	netMgr := adnl.NewMultiNetReader(dl)

	_, dhtKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		netMgr.Close()
		return nil, fmt.Errorf("failed to generate dht key: %w", err)
	}
	dhtGateway := adnl.NewGatewayWithNetManager(dhtKey, netMgr)
	if err = dhtGateway.StartClient(); err != nil {
		netMgr.Close()
		return nil, fmt.Errorf("failed to start dht gateway: %w", err)
	}

	dhtClient, err := dht.NewClientFromConfig(dhtGateway, cfg)
	if err != nil {
		dhtGateway.Close()
		netMgr.Close()
		return nil, fmt.Errorf("failed to init dht client: %w", err)
	}

	_, storageKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		dhtClient.Close()
		dhtGateway.Close()
		netMgr.Close()
		return nil, fmt.Errorf("failed to generate storage key: %w", err)
	}
	storageGate := adnl.NewGatewayWithNetManager(storageKey, netMgr)

	listenThreads := 1
	if err = storageGate.StartClient(listenThreads); err != nil {
		dhtClient.Close()
		dhtGateway.Close()
		netMgr.Close()
		return nil, fmt.Errorf("failed to start storage gateway: %w", err)
	}

	store := NewVirtualStorage()
	// One number sizes three separate pools: DHT searches, peer address lookups and peer sessions. Slow peers hold
	// session slots and new bags wait behind them: with 150 bags held, 20 stalled new header loads and 60 did not.
	srv := tonstorage.NewServer(dhtClient, storageGate, storageKey, false, 60)
	srv.SetStorage(store)
	conn := tonstorage.NewConnector(srv)

	if metrics != nil {
		cache.WithMetrics(metrics)
	}

	cleanerCtx, stopCleaner := context.WithCancel(context.Background())
	c := &client{
		bagsCache:      cache,
		netMgr:         netMgr,
		dhtGateway:     dhtGateway,
		dhtClient:      dhtClient,
		storageKey:     storageKey,
		storageGate:    storageGate,
		srv:            srv,
		conn:           conn,
		store:          store,
		metrics:        metrics,
		headerTimeout:  constants.RemoteHeaderLoadTimeout,
		torrentFailTTL: constants.RemoteTorrentFailCacheTTL,
		flights:        make(map[string]*torrentFlight),
		failUntil:      make(map[string]torrentFail),
		stopCleaner:    stopCleaner,
	}
	go c.cleaner(cleanerCtx)

	return c, nil
}
