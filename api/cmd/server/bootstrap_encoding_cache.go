package main

import (
	"bufio"
	"container/list"
	"context"
	"io"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"

	"flow/api/internal/domain"
	"flow/api/internal/store"
)

type bootstrapEncodingKey struct {
	generation store.IssueBootstrapGeneration
	principal  string
	credential string
	projection uint8
	field      int
	signed     bool
}

type bootstrapEncodingEntry struct {
	key bootstrapEncodingKey
	// The field can depend on live SQL rows as well as the generation.
	// value is the immutable projection that produced these pages.
	value   any
	pages   [][]byte
	bytes   int64
	readers int
}

type memoryBootstrapEncodings struct {
	mu           sync.Mutex
	entries      map[bootstrapEncodingKey]*list.Element
	lru          list.List
	used, pinned int64
	limit        int64
}

func (c *memoryBootstrapEncodings) get(key bootstrapEncodingKey) *bootstrapEncodingEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	element := c.entries[key]
	if element == nil {
		return nil
	}
	entry := element.Value.(*bootstrapEncodingEntry)
	if entry.readers == 0 {
		c.pinned += entry.bytes
	}
	entry.readers++
	c.lru.MoveToFront(element)
	return entry
}

func (c *memoryBootstrapEncodings) release(entry *bootstrapEncodingEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.readers--
	if entry.readers == 0 {
		c.pinned -= entry.bytes
	}
}

func (c *memoryBootstrapEncodings) put(key bootstrapEncodingKey, pages [][]byte, value reflect.Value) bool {
	// The cache owns a slice sized to the projected row count.
	length := value.Len()
	bytes := store.BootstrapEncodingWitnessBytes(value.Slice3(0, length, length).Interface())
	bytes += int64(len(key.principal)+len(key.credential)+512) + int64(cap(pages))*int64(reflect.TypeFor[[]byte]().Size())
	for _, page := range pages {
		bytes += int64(cap(page))
	}
	if bytes > c.limit {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// A slow response still owns the pages it is sending. Keep them charged
	// and leave the new result uncached if the available entries cannot fit it.
	if bytes > c.limit-c.pinned {
		return false
	}
	remove := func(element *list.Element) {
		entry := element.Value.(*bootstrapEncodingEntry)
		c.used -= entry.bytes
		delete(c.entries, entry.key)
		c.lru.Remove(element)
	}
	if old := c.entries[key]; old != nil {
		if old.Value.(*bootstrapEncodingEntry).readers != 0 {
			return false
		}
		remove(old)
	}
	for element := c.lru.Back(); bytes > c.limit-c.used; {
		previous := element.Prev()
		if element.Value.(*bootstrapEncodingEntry).readers == 0 {
			remove(element)
		}
		element = previous
	}
	// A download may recycle the top-level slice after encoding. Own it
	// after making room, while sharing its immutable nested values.
	witness := reflect.MakeSlice(value.Type(), length, length)
	reflect.Copy(witness, value)
	c.entries[key] = c.lru.PushFront(&bootstrapEncodingEntry{key: key, pages: pages, value: witness.Interface(), bytes: bytes})
	c.used += bytes
	return true
}

const (
	bootstrapEncodingPageSize = 64 << 10
	maxBootstrapEncodingField = 2 << 20
)

type bootstrapEncodingRenderer struct {
	cache      *memoryBootstrapEncodings
	build      sync.Mutex
	buildLimit int
}

func newBootstrapEncodingRenderer(budget int64) *bootstrapEncodingRenderer {
	// Keep the cache's headroom for a producer and its copy of the witness.
	// Large fields stream directly, avoiding a new copy per principal.
	return &bootstrapEncodingRenderer{
		cache:      &memoryBootstrapEncodings{entries: make(map[bootstrapEncodingKey]*list.Element), limit: budget / 2},
		buildLimit: int(min(budget/4, maxBootstrapEncodingField)),
	}
}

var bootstrapEncodingHits, bootstrapEncodingStores atomic.Int64

func (c *bootstrapEncodingRenderer) write(w http.ResponseWriter, r *http.Request, read *store.IssueBootstrapRead) {
	if c == nil {
		writeStreamedJSON(r.Context(), w, http.StatusOK, read.Data)
		return
	}
	key := bootstrapEncodingKey{principal: authUser(r).ID}
	if credential, ok := r.Context().Value(apiKeyContextKey{}).(domain.APIKey); ok {
		key.credential = credential.ID
	}
	if projectListBootstrapRequested(r) {
		key.projection = 1
	} else if r.Header.Get("X-Flow-Projection") == "issue-detail" {
		key.projection = 2
	}
	writeStreamedJSONFields(r.Context(), w, http.StatusOK, read.Data, func(ctx context.Context, dst *bufio.Writer, field streamField, value reflect.Value, depth int) error {
		var name string
		switch value.Type() {
		case reflect.TypeFor[[]domain.Project]():
			name = "projects"
		case reflect.TypeFor[[]domain.Document]():
			name = "documents"
		case reflect.TypeFor[[]domain.Initiative]():
			name = "initiatives"
		default:
			return encodeHydratedJSON(ctx, dst, value, depth)
		}
		generation, ok := read.EncodingGeneration(name)
		if !ok {
			return encodeHydratedJSON(ctx, dst, value, depth)
		}
		key.generation = generation
		key.field = field.index
		return c.encode(ctx, dst, key, value, depth)
	})
}

func (c *bootstrapEncodingRenderer) encode(ctx context.Context, dst *bufio.Writer, key bootstrapEncodingKey, value reflect.Value, depth int) error {
	if value.Len() == 0 {
		return encodeHydratedJSON(ctx, dst, value, depth)
	}
	signing, _ := ctx.Value(hydratedURLSigningKey{}).(*hydratedURLSigning)
	key.signed = signing != nil && signing.key != nil
	projected := value.Interface()
	if cached := c.cache.get(key); cached != nil {
		if reflect.DeepEqual(cached.value, projected) {
			defer c.cache.release(cached)
			bootstrapEncodingHits.Add(1)
			for _, page := range cached.pages {
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, err := dst.Write(page); err != nil {
					return err
				}
			}
			return nil
		}
		c.cache.release(cached)
	}
	if c.buildLimit == 0 || !bootstrapEncodingMayFit(projected, c.buildLimit) || !c.build.TryLock() {
		return encodeHydratedJSON(ctx, dst, value, depth)
	}
	defer c.build.Unlock()
	var permits uint64
	if key.signed {
		permits = signing.permits.Load()
	}
	capture := bootstrapEncodingCapture{limit: c.buildLimit}
	tee := bufio.NewWriterSize(io.MultiWriter(dst, &capture), min(c.buildLimit, bootstrapEncodingPageSize))
	if err := encodeHydratedJSON(ctx, tee, value, depth); err != nil {
		return err
	}
	// The final payload size is known, so a small field needs no full page.
	capture.limit = min(capture.limit, capture.size+tee.Buffered())
	if err := tee.Flush(); err != nil {
		return err
	}
	// Signed requests have a separate key. Any field that checked a file's
	// authority must run the signer again even if that check denied access.
	if capture.pages != nil && ctx.Err() == nil && (!key.signed || permits == signing.permits.Load()) {
		if c.cache.put(key, capture.pages, value) {
			bootstrapEncodingStores.Add(1)
		}
	}
	return nil
}

func bootstrapEncodingMayFit(projected any, remaining int) bool {
	// The main bodies alone can rule out a cache entry. Escaping and other
	// fields can still exceed the limit, in which case the capture drops it.
	switch rows := projected.(type) {
	case []domain.Project:
		for i := range rows {
			remaining -= len(rows[i].Description)
			if remaining <= 0 {
				return false
			}
		}
	case []domain.Document:
		for i := range rows {
			remaining -= len(rows[i].Content)
			if remaining <= 0 {
				return false
			}
		}
	case []domain.Initiative:
		for i := range rows {
			remaining -= len(rows[i].Description)
			if remaining <= 0 {
				return false
			}
		}
	}
	return true
}

type bootstrapEncodingCapture struct {
	pages       [][]byte
	size, limit int
}

func (c *bootstrapEncodingCapture) Write(p []byte) (int, error) {
	n := len(p)
	if n > c.limit-c.size {
		c.pages, c.size, c.limit = nil, 0, 0
		return n, nil
	}
	for len(p) > 0 {
		if last := len(c.pages) - 1; last < 0 || len(c.pages[last]) == cap(c.pages[last]) {
			c.pages = append(c.pages, make([]byte, 0, min(bootstrapEncodingPageSize, c.limit-c.size)))
		}
		last := len(c.pages) - 1
		page := c.pages[last]
		count := min(len(p), cap(page)-len(page))
		c.pages[last] = append(page, p[:count]...)
		c.size += count
		p = p[count:]
	}
	return n, nil
}
