package remotetonstorage

import (
	"strings"
	"sync"
	"time"

	tonstorage "github.com/xssnick/tonutils-storage/storage"
)

type BagsCacheConfig struct {
	MaxCacheEntries int
}

type torrentCacheEntry struct {
	torrent  *tonstorage.Torrent
	lastUsed time.Time
}

type BagsCache struct {
	cache   map[string]*torrentCacheEntry
	mutex   sync.RWMutex
	config  BagsCacheConfig
	metrics *RemoteTONStorageMetrics
}

func (bc *BagsCache) Get(bagID string) (*tonstorage.Torrent, bool) {
	bc.mutex.Lock()
	defer bc.mutex.Unlock()

	entry, exists := bc.cache[strings.ToLower(bagID)]
	if !exists {
		if bc.metrics != nil {
			bc.metrics.cacheMisses.Inc()
		}
		return nil, false
	}

	if bc.metrics != nil {
		bc.metrics.cacheHits.Inc()
	}

	entry.lastUsed = time.Now()
	return entry.torrent, true
}

func (bc *BagsCache) Touch(bagID string) {
	bc.mutex.Lock()
	defer bc.mutex.Unlock()

	if entry, ok := bc.cache[strings.ToLower(bagID)]; ok {
		entry.lastUsed = time.Now()
	}
}

func (bc *BagsCache) Set(bagID string, torrent *tonstorage.Torrent) (evicted []*tonstorage.Torrent) {
	bc.mutex.Lock()
	defer bc.mutex.Unlock()

	entry := &torrentCacheEntry{
		torrent:  torrent,
		lastUsed: time.Now(),
	}
	if bc.metrics != nil {
		bc.metrics.cacheHits.Inc()
	}

	bc.cache[strings.ToLower(bagID)] = entry

	for t := bc.freeUnsafe(); t != nil; t = bc.freeUnsafe() {
		evicted = append(evicted, t)
	}

	if bc.metrics != nil {
		bc.metrics.activeTorrents.Set(float64(len(bc.cache)))
	}
	return
}

func (bc *BagsCache) TakeIdle(maxIdle time.Duration) (idle []*tonstorage.Torrent) {
	bc.mutex.Lock()
	defer bc.mutex.Unlock()

	for bagID, entry := range bc.cache {
		if time.Since(entry.lastUsed) > maxIdle {
			idle = append(idle, entry.torrent)
			delete(bc.cache, bagID)
		}
	}

	if bc.metrics != nil && len(idle) > 0 {
		bc.metrics.activeTorrents.Set(float64(len(bc.cache)))
	}
	return
}

func (bc *BagsCache) freeUnsafe() (evicted *tonstorage.Torrent) {
	if len(bc.cache) > bc.config.MaxCacheEntries {
		var oldestBagID string
		oldestTime := time.Now()

		for bagID, entry := range bc.cache {
			if entry.lastUsed.Before(oldestTime) {
				oldestBagID = bagID
				oldestTime = entry.lastUsed
			}
		}

		if oldestBagID != "" {
			evicted = bc.cache[oldestBagID].torrent
			delete(bc.cache, oldestBagID)
			if bc.metrics != nil {
				bc.metrics.cacheEvicts.Inc()
			}
		}
	}

	return
}

func NewBagsCache(maxCacheEntries int) *BagsCache {
	if maxCacheEntries <= 0 {
		maxCacheEntries = 100
	}

	return &BagsCache{
		cache: make(map[string]*torrentCacheEntry, maxCacheEntries),
		config: BagsCacheConfig{
			MaxCacheEntries: maxCacheEntries,
		},
	}
}

func (bc *BagsCache) WithMetrics(m *RemoteTONStorageMetrics) *BagsCache {
	bc.metrics = m
	return bc
}
