package main

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"flow/api/internal/domain"
)

func TestBootstrapEncodingCacheVisibilityAndFreshValues(t *testing.T) {
	renderer := newBootstrapEncodingRenderer(1 << 20)
	key := bootstrapEncodingKey{generation: 7, principal: "admin"}
	encode := func(ctx context.Context, key bootstrapEncodingKey, description string) string {
		t.Helper()
		return encodeBootstrapProjectForTest(t, ctx, renderer, key, description)
	}
	first := encode(t.Context(), key, "original")
	hits := bootstrapEncodingHits.Load()
	if got := encode(t.Context(), key, "original"); got != first || bootstrapEncodingHits.Load() != hits+1 {
		t.Fatal("same finalized field was not reused byte-for-byte")
	}
	for _, other := range []bootstrapEncodingKey{
		{generation: key.generation, principal: "member"},
		{generation: key.generation, principal: "admin", credential: "scoped"},
		{generation: key.generation, principal: "admin", projection: 1},
		{generation: 8, principal: "admin"},
	} {
		hits = bootstrapEncodingHits.Load()
		if got := encode(t.Context(), other, "original"); got != first || bootstrapEncodingHits.Load() != hits {
			t.Fatal("another generation or visibility scope reused the encoding")
		}
	}
	hits = bootstrapEncodingHits.Load()
	if got := encode(t.Context(), key, "current"); !strings.Contains(got, "current") || bootstrapEncodingHits.Load() != hits {
		t.Fatal("a changed projection reused the cached bytes")
	}
}

func TestBootstrapEncodingCacheSignsPerRequest(t *testing.T) {
	renderer := newBootstrapEncodingRenderer(1 << 20)
	key := bootstrapEncodingKey{principal: "admin"}
	const uploaded = "/uploads/test.png"
	encode := func(signing *hydratedURLSigning) string {
		return encodeBootstrapProjectForTest(t, context.WithValue(t.Context(), hydratedURLSigningKey{}, signing), renderer, key, uploaded)
	}
	unsigned := encode(nil)
	signed := &hydratedURLSigning{key: []byte("unit-test-signing-key"), base: "https://example.test", expires: time.Unix(100000, 0)}
	first := encode(signed)
	signed.expires = time.Unix(200000, 0)
	second := encode(signed)
	if unsigned == first || first == second || signed.permits.Load() != 2 || !strings.Contains(unsigned, uploaded) {
		t.Fatal("a file URL did not go through the active signer on each request")
	}
	if cached := renderer.cache.get(key); cached == nil {
		t.Fatal("unsigned fields with file URLs can be reused for unsigned requests")
	} else {
		renderer.cache.release(cached)
	}
	key.signed = true
	if renderer.cache.get(key) != nil {
		t.Fatal("cached a field that checked URL signing authority")
	}
	signed.allow = func(string) bool { return false }
	if denied := encode(signed); denied != unsigned {
		t.Fatal("a denied file URL was rewritten")
	}
	if renderer.cache.get(key) != nil {
		t.Fatal("cached the outcome of a denied file check")
	}
}

func TestBootstrapEncodingCacheOwnsRecycledSlice(t *testing.T) {
	renderer := newBootstrapEncodingRenderer(4 << 20)
	ctx := context.WithValue(t.Context(), hydratedLegacyDownloadKey{}, true)
	key := bootstrapEncodingKey{generation: 1, principal: "admin"}
	projects := make([]domain.Project, 128)
	projects[0] = domain.Project{ID: "original", Description: "/uploads/example.png"}
	encode := func(projects []domain.Project) string {
		var body bytes.Buffer
		writer := bufio.NewWriter(&body)
		if err := renderer.encode(ctx, writer, key, reflect.ValueOf(projects), 1); err != nil {
			t.Fatal(err)
		}
		if err := writer.Flush(); err != nil {
			t.Fatal(err)
		}
		return body.String()
	}
	first := encode(projects)
	replacement := append([]domain.Project(nil), projects...)
	clear(projects)
	hits := bootstrapEncodingHits.Load()
	if got := encode(replacement); got != first || bootstrapEncodingHits.Load() != hits+1 {
		t.Fatal("the admitted download did not reuse its encoding after the original slice was recycled")
	}
}

func TestBootstrapEncodingCacheLRUAndConcurrentReaders(t *testing.T) {
	cache := &memoryBootstrapEncodings{entries: make(map[bootstrapEncodingKey]*list.Element), limit: 1400}
	pages := [][]byte{[]byte(`["test"]`)}
	value := reflect.ValueOf([]string{"test"})
	put := func(key bootstrapEncodingKey) bool { return cache.put(key, pages, value) }
	a, b, c := bootstrapEncodingKey{field: 1}, bootstrapEncodingKey{field: 2}, bootstrapEncodingKey{field: 3}
	if !put(a) || !put(b) {
		t.Fatal("two small entries should fit")
	}
	cache.release(cache.get(a))
	if !put(c) {
		t.Fatal("new entry did not evict the least recently used entry")
	}
	if cache.get(b) != nil {
		t.Fatal("least recently used entry survived")
	}
	var readers sync.WaitGroup
	for range 8 {
		readers.Go(func() {
			for range 32 {
				put(c)
				out := cache.get(a)
				if out == nil {
					t.Error("concurrent access lost the current entry")
					continue
				}
				if !bytes.Equal(out.pages[0], pages[0]) {
					t.Error("concurrent access lost or changed the current entry")
				}
				cache.release(out)
			}
		})
	}
	readers.Wait()
	if cache.used > cache.limit || cache.pinned != 0 || len(cache.entries) != 2 {
		t.Fatalf("cache retained %d entries and %d bytes under the %d byte limit", len(cache.entries), cache.used, cache.limit)
	}
	pinnedA, pinnedC := cache.get(a), cache.get(c)
	if put(b) || put(a) {
		t.Fatal("store reused the allowance of an active response")
	}
	cache.release(pinnedA)
	if !put(b) || cache.get(a) != nil || cache.entries[c] == nil {
		t.Fatal("store did not evict the released entry beside a pinned one")
	}
	cache.release(pinnedC)
}

func TestBootstrapEncodingCapturePagesAndOverflow(t *testing.T) {
	limit := 2*bootstrapEncodingPageSize + 17
	capture := bootstrapEncodingCapture{limit: limit}
	body := bytes.Repeat([]byte("test"), limit/4+1)[:limit]
	if n, err := capture.Write(body[:3]); err != nil || n != 3 {
		t.Fatalf("first write = %d, %v", n, err)
	}
	first := &capture.pages[0][0]
	if n, err := capture.Write(body[3:]); err != nil || n != limit-3 {
		t.Fatalf("second write = %d, %v", n, err)
	}
	if len(capture.pages) != 3 || &capture.pages[0][0] != first || cap(capture.pages[2]) != 17 || !bytes.Equal(bytes.Join(capture.pages, nil), body) {
		t.Fatal("capture moved a page, exceeded its limit, or changed the bytes")
	}
	for range 2 {
		if n, err := capture.Write(body[:1]); err != nil || n != 1 || capture.pages != nil {
			t.Fatalf("capture after overflow = %d, %v, %d retained pages", n, err, len(capture.pages))
		}
	}
}

func TestBootstrapEncodingOversizedFieldsStreamExactly(t *testing.T) {
	renderer := newBootstrapEncodingRenderer(1 << 20)
	for _, description := range []string{
		strings.Repeat("a", renderer.buildLimit+1),
		strings.Repeat("<", renderer.buildLimit/4), // Escaping expands past the limit.
	} {
		projects := []domain.Project{{ID: "project", Description: description}}
		want, err := json.Marshal(projects)
		if err != nil {
			t.Fatal(err)
		}
		key := bootstrapEncodingKey{generation: 1}
		if got := encodeBootstrapProjectForTest(t, t.Context(), renderer, key, description); got != string(want) || renderer.cache.get(key) != nil {
			t.Fatal("oversized field changed on the wire or entered the cache")
		}
	}
}

func encodeBootstrapProjectForTest(t *testing.T, ctx context.Context, renderer *bootstrapEncodingRenderer, key bootstrapEncodingKey, description string) string {
	t.Helper()
	var body bytes.Buffer
	writer := bufio.NewWriter(&body)
	projects := []domain.Project{{ID: "project", Description: description}}
	if err := renderer.encode(ctx, writer, key, reflect.ValueOf(projects), 1); err != nil {
		t.Fatal(err)
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	return body.String()
}

func BenchmarkBootstrapEncoding(b *testing.B) {
	for _, test := range []struct {
		name      string
		bodyBytes int
	}{
		{"cacheable", 18 << 10},
		{"oversized", 320 << 10},
	} {
		b.Run(test.name, func(b *testing.B) {
			projects := make([]domain.Project, 64)
			for i := range projects {
				projects[i] = domain.Project{Description: strings.Repeat("x", test.bodyBytes)}
			}
			renderer := newBootstrapEncodingRenderer(64 << 20)
			writer := bufio.NewWriterSize(io.Discard, 64<<10)
			value := reflect.ValueOf(projects)
			var key bootstrapEncodingKey
			b.ReportAllocs()
			for b.Loop() {
				key.generation++
				if err := renderer.encode(b.Context(), writer, key, value, 1); err != nil {
					b.Fatal(err)
				}
				if err := writer.Flush(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
