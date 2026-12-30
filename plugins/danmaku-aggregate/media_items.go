package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

const (
	itemReadTimeout   = 3 * time.Second
	itemReuseWindow   = 15 * time.Second
	parentReuseWindow = 10 * time.Minute
	maxMediaItems     = 512
)

// Only unscoped host.item data is shared. Each caller checks playback access
// first and applies its own event hints after lookup. Keep paths and provider
// identifiers out of the shared data.
type mediaItems struct {
	mu      sync.Mutex
	read    itemLookup
	entries map[string]*itemRead
}

type itemRead struct {
	ready   chan struct{}
	item    *sdk.Item
	err     error
	expires time.Time
}

func (items *mediaItems) lookup(ctx context.Context, id string) (*sdk.Item, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	items.mu.Lock()
	now := time.Now()
	entry := items.entries[id]
	if entry == nil || !entry.expires.IsZero() && !now.Before(entry.expires) {
		if items.entries == nil {
			items.entries = make(map[string]*itemRead)
		}
		if len(items.entries) >= maxMediaItems {
			items.evict(now)
		}
		entry = &itemRead{ready: make(chan struct{})}
		if len(items.entries) < maxMediaItems {
			items.entries[id] = entry
		}
		// One disconnected player must not cancel another player's lookup.
		go items.load(id, entry)
	}
	items.mu.Unlock()
	select {
	case <-entry.ready:
		return entry.item, entry.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (items *mediaItems) load(id string, entry *itemRead) {
	ctx, cancel := context.WithTimeout(context.Background(), itemReadTimeout)
	defer cancel()
	item, err := items.read(ctx, id)
	if err == nil && (item == nil || item.ID != "" && item.ID != id) {
		err = sdk.ErrNotFound
	}
	var ttl time.Duration
	if err == nil {
		safe := *item
		safe.ID = id
		safe.Path = strings.Clone(mediaBase(item.Path, false))
		safe.ProviderIDs = nil
		safe.Name = libraryLabel(item.Name)
		safe.OriginalTitle = libraryLabel(item.OriginalTitle)
		safe.SeriesName = libraryLabel(item.SeriesName)
		ttl = itemReuseWindow
		if strings.EqualFold(item.Type, "Series") || strings.EqualFold(item.Type, "Season") {
			ttl = parentReuseWindow
		}
		entry.item = &safe
	}
	entry.err = err
	items.mu.Lock()
	if err != nil && items.entries[id] == entry {
		delete(items.entries, id)
	}
	entry.expires = time.Now().Add(ttl)
	close(entry.ready)
	items.mu.Unlock()
}

// Called with mu held. Active host reads remain shareable until completion.
func (items *mediaItems) evict(now time.Time) {
	var oldest string
	var expires time.Time
	for id, entry := range items.entries {
		if entry.expires.IsZero() {
			continue
		}
		if !entry.expires.After(now) {
			delete(items.entries, id)
		} else if expires.IsZero() || entry.expires.Before(expires) {
			oldest, expires = id, entry.expires
		}
	}
	if len(items.entries) >= maxMediaItems && oldest != "" {
		delete(items.entries, oldest)
	}
}
